package rubikameow

import (
	"context"
	"errors"
	"time"

	"github.com/mimalef70/goomni/src/domains"
)

const syncTimeout = 5 * time.Minute

var (
	errStalled  = errors.New("Rubika account sync stalled")
	errAuthLost = errors.New("Rubika session rejected")
)

// Read the deadline and mark the outage together so a late timer cannot
// overwrite a more recent successful poll.
func (c *Client) untilStalled() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	remaining := syncTimeout - time.Since(c.lastSync)
	if remaining <= 0 {
		c.setStatusLocked("", "connected", "degraded", "RECOVERY_FAILED")
		c.status.RecoveryAction = "checking_session"
		c.status.NextRetryAt = time.Time{}
	}
	return remaining
}

// Each connection owns this timer. A committed account poll (including an
// empty response) proves sync is working. Peer retries and pongs do not.
func (c *Client) watchRecovery(ctx context.Context, stop context.CancelCauseFunc) {
	c.mu.RLock()
	timer := time.NewTimer(time.Until(c.lastSync.Add(syncTimeout)))
	c.mu.RUnlock()
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if remaining := c.untilStalled(); remaining > 0 {
			timer.Reset(remaining)
			continue
		}
		c.report(Diagnostic{Stage: "getUserInfo", Action: "check_session"}, nil)
		probe, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := c.checkSession(probe)
		if probe.Err() != nil {
			err = probe.Err()
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		// A poll may have recovered while the self lookup was in flight.
		if remaining := c.untilStalled(); remaining > 0 {
			c.report(Diagnostic{Stage: "getUserInfo", Action: "sync_resumed"}, nil)
			timer.Reset(remaining)
			continue
		}
		d := Diagnostic{Stage: "getUserInfo"}
		switch {
		case err == nil:
			// Retire this generation. The service reconnect worker owns the
			// saved session and joins this client before starting another.
			d.Action = "reconnect"
			c.report(d, nil)
			stop(errStalled)
			return
		case sessionRejected(err):
			d.Action = "login_required"
			c.report(d, err)
			stop(errAuthLost)
			return
		default:
			d.Action, d.RetryAfter = "retry_probe", time.Minute
			c.mu.Lock()
			if time.Since(c.lastSync) >= syncTimeout {
				c.status.RecoveryAction = "retry_probe"
				c.status.NextRetryAt = time.Now().UTC().Add(d.RetryAfter)
			}
			c.mu.Unlock()
			c.report(d, err)
			timer.Reset(d.RetryAfter)
		}
	}
}

type pollBackoff struct {
	after    time.Time
	failures int
}

// Only this worker writes the account checkpoint. Discovery and message
// reads have separate deadlines, so neither needs the other to succeed.
type recoveryLoop struct {
	raw          string
	cp           checkpoint
	chats, peers pollBackoff
	lastWasChats bool
}

func (r *recoveryLoop) poll(ctx context.Context, c *Client, sink domains.BatchSink) error {
	now := time.Now()
	chats := len(r.cp.Pending) <= maxPendingBeforeDiscovery && !now.Before(r.chats.after)
	peers := false
	if !now.Before(r.peers.after) {
		for _, p := range r.cp.Pending {
			if p.RetryAt <= now.Unix() {
				peers = true
				break
			}
		}
	}
	if !chats && !peers {
		return nil
	}
	// PollChats breaks ties only. Never change the durable expected value
	// until the entire selected page has been accepted.
	page := r.cp
	page.PollChats = chats && (!peers || page.PollChats)
	if chats && peers && (r.chats.failures > 0 || r.peers.failures > 0) {
		// Alternate even after a shared rate limit, when neither page
		// could commit a new PollChats preference.
		page.PollChats = !r.lastWasChats
	}
	r.lastWasChats = page.PollChats
	backoff, stage := &r.peers, "messages"
	if page.PollChats {
		backoff, stage = &r.chats, "getChatsUpdates"
		if page.Listing || page.RefreshPeers {
			stage = "getChats"
		}
	}
	acceptanceFailed := false
	next, err := c.recoverPage(ctx, r.raw, page, func(ctx context.Context, batch domains.EventBatch) error {
		err := sink(ctx, batch)
		if err != nil {
			acceptanceFailed = true
		}
		return err
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	d := Diagnostic{Stage: stage, Pending: len(r.cp.Pending)}
	if err != nil {
		if acceptanceFailed {
			d.Stage = "accept_batch"
		} else if errors.Is(err, errAuthLost) || c.recoveryAuthRequired(ctx, err) {
			d.Action = "login_required"
			c.report(d, err)
			return errAuthLost
		}
		backoff.failures++
		d.Action, d.Failures = "retry", backoff.failures
		d.RetryAfter = pollJitter(min(10*time.Second*time.Duration(1<<min(backoff.failures, 3)), time.Minute))
		backoff.after = time.Now().Add(d.RetryAfter)
		// A provider-wide quota applies to both queues.
		var de *domains.Error
		if !acceptanceFailed && errors.As(err, &de) && de.Code == "RATE_LIMITED" {
			if r.chats.after.Before(backoff.after) {
				r.chats.after = backoff.after
			}
			if r.peers.after.Before(backoff.after) {
				r.peers.after = backoff.after
			}
		}
		c.setStatus("", "connected", "degraded", "RECOVERY_FAILED")
		c.recordPollFailures(r)
		c.report(d, err)
		return nil
	}
	failures := backoff.failures
	*backoff = pollBackoff{}
	r.cp, r.raw = next, checkpointJSON(next)
	if page.PollChats {
		c.mu.Lock()
		c.lastSync = time.Now()
		c.status.LastSuccessfulSyncAt = c.lastSync.UTC()
		c.status.RecoveryAction = ""
		c.mu.Unlock()
		if !next.Listing && !next.RefreshPeers {
			r.chats.after = time.Now().Add(pollJitter(10 * time.Second))
		}
	}
	// A successful peer batch must not mask a discovery outage.
	if r.chats.failures == 0 && r.peers.failures == 0 {
		c.setRecoveryStatus(next)
	} else {
		c.recordPollFailures(r)
	}
	if failures > 0 {
		d.Action, d.Failures, d.Pending = "resumed", failures, len(next.Pending)
		c.report(d, nil)
	}
	return nil
}

func (c *Client) recordPollFailures(r *recoveryLoop) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status.ConsecutiveFailures = max(r.chats.failures, r.peers.failures)
	if c.status.RecoveryAction == "checking_session" || c.status.RecoveryAction == "retry_probe" {
		return
	}
	c.status.RecoveryAction = "retry_scheduled"
	next := r.chats.after
	if r.chats.failures == 0 || (r.peers.failures > 0 && r.peers.after.Before(next)) {
		next = r.peers.after
	}
	c.status.NextRetryAt = next.UTC()
}
