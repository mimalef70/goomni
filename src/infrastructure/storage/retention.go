package storage

import (
	"context"
	"database/sql"
	"encoding/hex"
	"time"

	"github.com/mimalef70/goomni/src/domains"
)

// Pruned event identities outlive their bodies: a provider may present an old
// message again after recovery, and that must never look like new work. Event
// IDs are SHA-256 digests, so a tombstone needs only 32 bytes.
const prunedEventSchema = `CREATE TABLE IF NOT EXISTS pruned_events(id BLOB PRIMARY KEY) WITHOUT ROWID`

// Both indexes serve the foreign-key checks made when an event is deleted.
const chatSummaryHeadIndex = `CREATE INDEX IF NOT EXISTS chat_summaries_head ON chat_summaries(connection_id,last_event_id)`

// Fresh databases create this index at once. Upgraded databases build it after
// the first delivery pass, when it no longer covers the discarded backlog; the
// bounded startup migration must not scan a large delivery history.
const deliveryEventIndex = `CREATE INDEX IF NOT EXISTS deliveries_event ON deliveries(connection_id,event_id)`

const (
	retentionBatch    = 200
	retentionInterval = time.Hour
	retentionRescan   = 24 * time.Hour
	retentionMinPause = 50 * time.Millisecond
)

// RetentionPolicy bounds history by age. Zero keeps that history forever.
type RetentionPolicy struct {
	// Deliveries applies only to successfully delivered webhook attempts.
	Deliveries time.Duration
	// Events applies to every event that no remaining record needs.
	Events time.Duration
	// UnsubscribedEvents applies to event types the device webhook never selects.
	UnsubscribedEvents time.Duration
	// GlobalWebhooks reports that global targets also receive device events.
	GlobalWebhooks bool
}

func (p RetentionPolicy) Enabled() bool {
	return p.Deliveries > 0 || p.Events > 0 || p.UnsubscribedEvents > 0
}

type RetentionResult struct{ Deliveries, Events int }

type retentionCursor struct{ events, unsubscribed int64 }

// RunRetention prunes in small transactions until ctx ends. Storage has a single
// connection, so it rests four times longer than each batch took: live
// persistence keeps most of the connection even while a backlog drains.
func (s *Store) RunRetention(ctx context.Context, policy RetentionPolicy, report func(RetentionResult, error)) {
	if !policy.Enabled() {
		return
	}
	var cursor retentionCursor
	rescanned := time.Now()
	for {
		// Cursors skip rows still pinned when they were visited. Revisit them
		// occasionally instead of rescanning the retained journal every hour.
		if time.Since(rescanned) >= retentionRescan {
			cursor, rescanned = retentionCursor{}, time.Now()
		}
		result, err := s.pruneHistory(ctx, policy, &cursor, time.Now(), restRetention)
		if ctx.Err() != nil {
			return
		}
		if report != nil && (err != nil || result != (RetentionResult{})) {
			report(result, err)
		}
		if waitRetention(ctx, retentionInterval) != nil {
			return
		}
	}
}

func restRetention(ctx context.Context, took time.Duration) error {
	return waitRetention(ctx, max(retentionMinPause, 4*took))
}

func waitRetention(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// pruneHistory makes one complete pass. Deliveries go first because each one
// pins its event. Queued, retrying, failed, paused and cancelled deliveries are
// never removed, and neither are the events they need for replay.
func (s *Store) pruneHistory(ctx context.Context, policy RetentionPolicy, cursor *retentionCursor, at time.Time, rest func(context.Context, time.Duration) error) (RetentionResult, error) {
	var result RetentionResult
	batches := func(step func() (int, bool, error), total *int) error {
		for {
			start := time.Now()
			n, more, err := step()
			s.observePersistence("prune_history", start, err)
			if err != nil {
				return err
			}
			*total += n
			if !more {
				return nil
			}
			if err = rest(ctx, time.Since(start)); err != nil {
				return err
			}
		}
	}
	if policy.Deliveries > 0 {
		before := at.Add(-policy.Deliveries).UnixMilli()
		if err := batches(func() (int, bool, error) { return s.pruneDeliveries(ctx, before) }, &result.Deliveries); err != nil {
			return result, err
		}
	}
	if policy.Events <= 0 && policy.UnsubscribedEvents <= 0 {
		return result, nil
	}
	if _, err := s.db.ExecContext(ctx, deliveryEventIndex); err != nil {
		s.recordStorageError(err)
		return result, err
	}
	if policy.Events > 0 {
		before := at.Add(-policy.Events).UnixMilli()
		if err := batches(func() (int, bool, error) {
			return s.pruneEvents(ctx, before, &cursor.events, nil)
		}, &result.Events); err != nil {
			return result, err
		}
	}
	if policy.UnsubscribedEvents > 0 {
		before := at.Add(-policy.UnsubscribedEvents).UnixMilli()
		unsubscribed := func(cfg domains.WebhookConfig, eventType string) bool {
			// Without a device URL, global targets decide; treat those as wanted.
			return !policy.GlobalWebhooks && cfg.URL != "" && !domains.EventAllowed(eventType, cfg.Events)
		}
		if err := batches(func() (int, bool, error) {
			return s.pruneEvents(ctx, before, &cursor.unsubscribed, unsubscribed)
		}, &result.Events); err != nil {
			return result, err
		}
	}
	return result, nil
}

// Delivered rows share one next_at value, so deliveries_queue yields them in
// insertion order without visiting any other state.
const deliveredHistoryQuery = `SELECT rowid,created_at FROM deliveries WHERE state='delivered' ORDER BY next_at,rowid LIMIT ?`

func (s *Store) pruneDeliveries(ctx context.Context, before int64) (int, bool, error) {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return 0, false, err
	}
	defer s.rollbackTx(tx)
	rows, err := tx.QueryContext(ctx, deliveredHistoryQuery, retentionBatch)
	if err != nil {
		return 0, false, err
	}
	expired := make([]int64, 0, retentionBatch)
	for rows.Next() {
		var id, created int64
		if err = rows.Scan(&id, &created); err != nil {
			rows.Close()
			return 0, false, err
		}
		if created < before {
			expired = append(expired, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(expired) == 0 {
		return 0, false, err
	}
	for _, id := range expired {
		if _, err = tx.ExecContext(ctx, `DELETE FROM deliveries WHERE rowid=? AND state='delivered'`, id); err != nil {
			return 0, false, err
		}
	}
	if err = s.commitTx(tx); err != nil {
		return 0, false, err
	}
	return len(expired), len(expired) == retentionBatch, nil
}

// pruneEvents visits one batch in insertion order. A conversation's latest event
// stays because the chat list displays it, whatever its age.
func (s *Store) pruneEvents(ctx context.Context, before int64, cursor *int64, unsubscribed func(domains.WebhookConfig, string) bool) (int, bool, error) {
	type candidate struct {
		rowID, created            int64
		id, connection, peer, typ string
	}
	tx, err := s.beginTx(ctx)
	if err != nil {
		return 0, false, err
	}
	defer s.rollbackTx(tx)
	rows, err := tx.QueryContext(ctx, `SELECT rowid,created_at,id,connection_id,peer_key,type FROM events WHERE rowid>? ORDER BY rowid LIMIT ?`, *cursor, retentionBatch)
	if err != nil {
		return 0, false, err
	}
	batch := make([]candidate, 0, retentionBatch)
	reachedRecent := false
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.rowID, &c.created, &c.id, &c.connection, &c.peer, &c.typ); err != nil {
			rows.Close()
			return 0, false, err
		}
		if c.created >= before {
			reachedRecent = true
			break
		}
		batch = append(batch, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(batch) == 0 {
		return 0, false, err
	}
	webhooks := map[string]domains.WebhookConfig{}
	pruned := 0
	for _, c := range batch {
		if unsubscribed != nil {
			cfg, known := webhooks[c.connection]
			if !known {
				d, err := s.scanDevice(tx.QueryRowContext(ctx, `SELECT `+deviceColumns+` FROM devices WHERE connection_id=?`, c.connection))
				if err != nil {
					return 0, false, err
				}
				cfg = d.Webhook
				webhooks[c.connection] = cfg
			}
			if !unsubscribed(cfg, c.typ) {
				continue
			}
		}
		deleted, err := pruneEventTx(ctx, tx, c.rowID, c.connection, c.peer, c.id)
		if err != nil {
			return 0, false, err
		}
		if deleted {
			pruned++
		}
	}
	if err = s.commitTx(tx); err != nil {
		return 0, false, err
	}
	*cursor = batch[len(batch)-1].rowID
	return pruned, !reachedRecent && len(batch) == retentionBatch, nil
}

func pruneEventTx(ctx context.Context, tx *sql.Tx, rowID int64, conn, peer, id string) (bool, error) {
	r, err := tx.ExecContext(ctx, `DELETE FROM events WHERE rowid=?
 AND NOT EXISTS(SELECT 1 FROM deliveries l WHERE l.connection_id=? AND l.event_id=?)
 AND NOT EXISTS(SELECT 1 FROM chat_summaries h WHERE h.connection_id=? AND h.last_event_id=?)`, rowID, conn, id, conn, id)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO pruned_events(id) VALUES(?)`, eventTombstone(id)); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE chat_summaries SET event_count=event_count-1 WHERE connection_id=? AND peer_key=?`, conn, peer)
	return err == nil, err
}

func eventTombstone(id string) []byte {
	if raw, err := hex.DecodeString(id); err == nil {
		return raw
	}
	return []byte(id)
}

func eventPrunedTx(ctx context.Context, tx *sql.Tx, id string) (pruned bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pruned_events WHERE id=?)`, eventTombstone(id)).Scan(&pruned)
	return pruned, err
}
