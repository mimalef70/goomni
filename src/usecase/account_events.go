package usecase

import (
	"encoding/json"
	"strconv"
	"time"

	"github.com/mimalef70/goomni/src/domains"
)

const (
	eventDeviceConnected    = "device.connected"
	eventDeviceDisconnected = "device.disconnected"
	eventDeviceLoggedOut    = "device.logged_out"

	accountEventInterval = 5 * time.Second
	// Providers close idle sockets often. Report only an outage that outlives
	// the first reconnect attempts, and a sign-in requirement seen twice.
	disconnectedSettle = time.Minute
	loggedOutSettle    = accountEventInterval
)

// accountState is what receivers were last told about one connection. It is
// kept in memory, so every process start reports the current state once and a
// receiver cannot stay on a state that changed while the gateway was down.
type accountState struct {
	reported, seen string
	since          time.Time
}

func (s *serviceRuntime) accountEventLoop() {
	defer s.wg.Done()
	states := map[string]*accountState{}
	ticker := time.NewTicker(accountEventInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-ticker.C:
			s.reportAccountStates(states, now.UTC())
		}
	}
}

func (s *serviceRuntime) reportAccountStates(states map[string]*accountState, now time.Time) {
	s.mu.RLock()
	entries := make(map[string]*clientEntry, len(s.clients))
	for conn, e := range s.clients {
		entries[conn] = e
	}
	s.mu.RUnlock()
	for conn := range states {
		if entries[conn] == nil {
			delete(states, conn)
		}
	}
	for conn, e := range entries {
		if s.ctx.Err() != nil {
			return
		}
		status := e.adminStatus(now)
		boundAccount(&status, true)
		event := accountEvent(status)
		state := states[conn]
		if state == nil {
			state = &accountState{}
			states[conn] = state
		}
		if event != state.seen {
			state.seen, state.since = event, now
		}
		if event == "" || event == state.reported || now.Sub(state.since) < accountEventSettle(event) {
			continue
		}
		d, err := s.accountStore.DeviceByConnection(s.ctx, conn)
		if err != nil || d.AccountID == "" {
			// Deleted, not paired yet, or a storage failure retried on the next pass.
			continue
		}
		if err = s.sink(conn)(s.ctx, newAccountEvent(conn, event, state.since, status, e.wantsConnection())); err != nil {
			if s.ctx.Err() == nil {
				s.workerError(err)
			}
			continue
		}
		state.reported = event
	}
}

// accountEvent returns "" while a sign-in is in progress: it is neither an
// outage nor a new sign-in requirement.
func accountEvent(status domains.ConnectionStatus) string {
	switch {
	case status.RequiresReauth:
		return eventDeviceLoggedOut
	case status.Auth == "awaiting_code" || status.Auth == "awaiting_password":
		return ""
	case status.Auth == "authenticated" && status.Transport == "connected":
		return eventDeviceConnected
	default:
		return eventDeviceDisconnected
	}
}

func accountEventSettle(event string) time.Duration {
	switch event {
	case eventDeviceDisconnected:
		return disconnectedSettle
	case eventDeviceLoggedOut:
		return loggedOutSettle
	default:
		return 0
	}
}

// The ID uses the start of the state, so a retry after an uncertain commit is
// the same event and not a second notification.
func newAccountEvent(conn, event string, since time.Time, status domains.ConnectionStatus, reconnects bool) domains.Event {
	payload := map[string]any{}
	switch event {
	case eventDeviceDisconnected:
		payload["reason"], payload["auto_reconnect"] = "connection_lost", reconnects
	case eventDeviceLoggedOut:
		payload["reason"], payload["auto_reconnect"] = "login_required", false
	}
	if event != eventDeviceConnected && status.LastError != "" {
		payload["last_error"] = status.LastError
	}
	body, _ := json.Marshal(payload)
	return domains.Event{
		ID:   "account|" + conn + "|" + event + "|" + strconv.FormatInt(since.UnixNano(), 10),
		Type: event, Direction: "unknown", Time: since, Payload: body,
	}
}

func (e *clientEntry) wantsConnection() bool {
	e.clientMu.RLock()
	defer e.clientMu.RUnlock()
	return e.desired
}
