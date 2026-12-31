package rubikameow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/mimalef70/goomni/src/domains"
	"github.com/stretchr/testify/require"
)

func TestOverduePeerRunsDuringDiscoveryBackoff(t *testing.T) {
	var calls []string
	var logs []Diagnostic
	discoveryOK := false
	c, server := newRPCFixture(t, func(method string, input object, _ bool) object {
		calls = append(calls, method)
		switch method {
		case "getChatsUpdates":
			require.Equal(t, "100", input.str("state"))
			if discoveryOK {
				return object{"new_state": "101", "chats": []any{}}
			}
			return nil
		case "getMessagesUpdates":
			require.Equal(t, "u0due", input.str("object_guid"))
			return object{"new_state": "201", "updated_messages": []any{}}
		}
		t.Fatalf("unexpected method %s", method)
		return nil
	})
	useLocalRPC(c, server)
	c.cfg.DirectMessagesOnly = true
	c.cfg.OnDiagnostic = func(d Diagnostic) { logs = append(logs, d) }
	peer := checkpoint{Version: 2, Account: "u0self", Peer: "u0due", State: "200", LastMessage: "42"}
	cp := checkpoint{Version: 2, Account: "u0self", State: "100", PollChats: true}
	for _, id := range []string{"u0a", "u0b", "u0c", "u0d"} {
		cp.Pending = append(cp.Pending, pendingChat{GUID: id, RetryAt: time.Now().Add(time.Hour).Unix()})
	}
	cp.Pending = append(cp.Pending, pendingChat{GUID: peer.Peer, LastMessage: "42", RetryAt: time.Now().Add(-32 * time.Hour).Unix()})
	stored := map[string]string{c.accountCheckpointScope(): checkpointJSON(cp), "rubika.messages:u0due": checkpointJSON(peer)}
	c.cfg.LoadCheckpoint = func(_ context.Context, scope string) (string, error) { return stored[scope], nil }
	sink := func(_ context.Context, b domains.EventBatch) error {
		for _, tr := range b.Checkpoints {
			require.Equal(t, stored[tr.Scope], tr.Expected)
			stored[tr.Scope] = tr.Next
		}
		return nil
	}
	r := recoveryLoop{cp: cp, raw: checkpointJSON(cp)}
	start := time.Now().Add(-time.Minute)
	c.lastSync = start
	poll := func() { require.NoError(t, r.poll(t.Context(), c, sink)) }
	c.setRecoveryStatus(cp)
	poll()
	require.Empty(t, c.Status().RecoveryIssue)
	require.Equal(t, checkpointJSON(cp), r.raw)
	deadline := r.chats.after
	require.Equal(t, "retry_scheduled", c.Status().RecoveryAction)
	require.Equal(t, deadline.UTC(), c.Status().NextRetryAt)
	require.Equal(t, 1, c.Status().ConsecutiveFailures)
	require.Zero(t, c.Status().LastSuccessfulSyncAt)
	poll()
	poll()
	require.Equal(t, []string{"getChatsUpdates", "getMessagesUpdates"}, calls)
	require.Equal(t, deadline, r.chats.after)
	require.Equal(t, start, c.lastSync)
	require.Equal(t, "RECOVERY_FAILED", c.Status().LastError)
	require.Equal(t, "100", r.cp.State)
	require.Len(t, r.cp.Pending, 4)
	require.Equal(t, stored[c.accountCheckpointScope()], r.raw)
	require.Len(t, logs, 2)
	require.Equal(t, "PROVIDER_HTTP_ERROR", logs[0].Code)
	require.Equal(t, "getChatsUpdates", logs[0].Stage)
	require.Positive(t, logs[0].RetryAfter)
	require.Equal(t, "resumed", logs[1].Action)
	require.NotContains(t, logs[1].PeerTag, peer.Peer)

	discoveryOK = true
	r.chats.after = time.Time{}
	poll()
	require.True(t, c.lastSync.After(start))
	require.Equal(t, c.lastSync.UTC(), c.Status().LastSuccessfulSyncAt)
	require.Zero(t, c.Status().ConsecutiveFailures)
	require.Equal(t, cp.Pending[0].RetryAt, c.Status().NextRetryAt.Unix())
	require.Equal(t, "101", r.cp.State)
	require.Equal(t, "message_peer_unavailable", c.Status().RecoveryIssue)
	require.Len(t, logs, 3)
	require.Equal(t, "resumed", logs[2].Action)
}

func TestRecoveryFailuresNeverRecordFalseProgress(t *testing.T) {
	c, server := newRPCFixture(t, func(method string, _ object, _ bool) object {
		require.Equal(t, "getChatsUpdates", method)
		return object{"new_state": "200", "chats": []any{}}
	})
	useLocalRPC(c, server)
	cp := checkpoint{Version: 2, Account: "u0self", State: "100"}
	r := recoveryLoop{cp: cp, raw: checkpointJSON(cp)}
	var logs []Diagnostic
	c.cfg.OnDiagnostic = func(d Diagnostic) { logs = append(logs, d) }
	err := r.poll(t.Context(), c, func(context.Context, domains.EventBatch) error {
		return domains.E("PRIVATE_TOKEN", "secret message content", 500)
	})
	require.NoError(t, err)
	require.Equal(t, cp, r.cp)
	require.Zero(t, c.lastSync)
	require.Len(t, logs, 1)
	require.Equal(t, "RECOVERY_ERROR", logs[0].Code)
	require.Equal(t, "accept_batch", logs[0].Stage)
}

func TestDiscoveryRateLimitBacksOffBothQueues(t *testing.T) {
	calls := 0
	c, server := newRPCFixture(t, func(method string, _ object, _ bool) object {
		calls++
		if calls == 1 {
			require.Equal(t, "getChatsUpdates", method)
		} else {
			require.Equal(t, "getMessagesUpdates", method)
		}
		return object{"_fixture_error": object{"status": "ERROR", "status_det": "TOO_REQUESTS"}}
	})
	useLocalRPC(c, server)
	cp := checkpoint{Version: 2, Account: "u0self", State: "100", PollChats: true, Pending: []pendingChat{{GUID: "u0peer", RetryAt: 1}}}
	c.cfg.LoadCheckpoint = func(context.Context, string) (string, error) {
		return checkpointJSON(checkpoint{Version: 2, Account: "u0self", Peer: "u0peer", State: "10", LastMessage: "42"}), nil
	}
	r := recoveryLoop{cp: cp, raw: checkpointJSON(cp)}
	for range 2 {
		require.NoError(t, r.poll(t.Context(), c, nil))
	}
	require.Equal(t, 1, calls)
	require.Equal(t, r.chats.after, r.peers.after)
	require.Equal(t, cp, r.cp)
	r.chats.after, r.peers.after = time.Time{}, time.Time{}
	require.NoError(t, r.poll(t.Context(), c, nil))
	require.Equal(t, 2, calls)
	require.Equal(t, r.chats.after, r.peers.after)
	require.Equal(t, cp, r.cp)
}

func TestPeerRejectionChecksSelfOnce(t *testing.T) {
	for _, status := range []string{"INVALID_AUTH", "TOO_REQUESTS"} {
		t.Run(status, func(t *testing.T) {
			var calls []string
			c, server := newRPCFixture(t, func(method string, _ object, _ bool) object {
				calls = append(calls, method)
				reason := "INVALID_AUTH"
				if method == "getUserInfo" {
					reason = status
				}
				return object{"_fixture_error": object{"status": "ERROR", "status_det": reason}}
			})
			useLocalRPC(c, server)
			c.cfg.LoadCheckpoint = func(context.Context, string) (string, error) {
				return checkpointJSON(checkpoint{Version: 2, Account: "u0self", Peer: "u0peer", State: "10", LastMessage: "42"}), nil
			}
			cp := checkpoint{Version: 2, Account: "u0self", State: "20", Pending: []pendingChat{{GUID: "u0peer"}}}
			r := recoveryLoop{cp: cp, raw: checkpointJSON(cp)}
			err := r.poll(t.Context(), c, nil)
			require.Equal(t, []string{"getMessagesUpdates", "getUserInfo"}, calls)
			require.Equal(t, cp, r.cp)
			if status == "INVALID_AUTH" {
				require.ErrorIs(t, err, errAuthLost)
			} else {
				require.NoError(t, err)
				require.True(t, r.chats.after.After(time.Now()))
				require.Equal(t, r.chats.after, r.peers.after)
			}
		})
	}
}

// Keep the full RPC fixture, but avoid network I/O in the virtual clock.
func useLocalRPC(c *Client, server *httptest.Server) {
	c.http.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		server.Config.Handler.ServeHTTP(rec, req)
		return rec.Result(), nil
	})
}

func TestStalledAccountChecksSelfBeforeEndingConnection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result object
		cause  error
		action string
	}{
		{"valid", object{"user": object{"user_guid": "u0self"}}, errStalled, "reconnect"},
		{"rejected", object{"_fixture_error": object{"status": "ERROR", "status_det": "INVALID_AUTH"}}, errAuthLost, "login_required"},
		{"other account", object{"user": object{"user_guid": "u0other"}}, errAuthLost, "login_required"},
		{"incomplete", object{}, nil, "retry_probe"},
		{"malformed identity", object{"user": object{"user_guid": "not-a-user"}}, nil, "retry_probe"},
		{"transient", nil, nil, "retry_probe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c, server := newRPCFixture(t, func(method string, input object, anonymous bool) object {
				if anonymous || method != "getUserInfo" || input.str("user_guid") != "u0self" {
					t.Error("unexpected health check")
				}
				if calls.Add(1) > 1 {
					return object{"user": object{"user_guid": "u0self"}}
				}
				return tc.result
			})
			useLocalRPC(c, server)
			synctest.Test(t, func(t *testing.T) {
				logs := make(chan Diagnostic, 4)
				c.cfg.OnDiagnostic = func(d Diagnostic) { logs <- d }
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				c.lastSync = time.Now()
				go c.watchRecovery(ctx, cancel)
				synctest.Wait()
				time.Sleep(4 * time.Minute)
				c.mu.Lock()
				c.lastSync = time.Now()
				c.mu.Unlock()
				synctest.Wait()
				time.Sleep(5*time.Minute - time.Millisecond)
				require.Zero(t, calls.Load())
				time.Sleep(time.Millisecond)
				synctest.Wait()
				require.EqualValues(t, 1, calls.Load())
				require.Equal(t, "RECOVERY_FAILED", c.Status().LastError)
				require.Len(t, logs, 2)
				require.Equal(t, 5*time.Minute, (<-logs).SinceSync)
				require.Equal(t, tc.action, (<-logs).Action)
				require.ErrorIs(t, context.Cause(ctx), tc.cause)
				if tc.cause == nil {
					time.Sleep(time.Minute)
					synctest.Wait()
					require.EqualValues(t, 2, calls.Load())
					require.ErrorIs(t, context.Cause(ctx), errStalled)
				}
			})
		})
	}
}

func TestRecoveryDuringHealthCheckCancelsReconnect(t *testing.T) {
	c, server := newRPCFixture(t, func(string, object, bool) object {
		time.Sleep(time.Second)
		return object{"user": object{"user_guid": "u0self"}}
	})
	useLocalRPC(c, server)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		c.lastSync = time.Now()
		go c.watchRecovery(ctx, cancel)
		synctest.Wait()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		c.mu.Lock()
		c.lastSync = time.Now()
		c.mu.Unlock()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.NoError(t, ctx.Err())
		cancel(nil)
		synctest.Wait()
		require.ErrorIs(t, context.Cause(ctx), context.Canceled)
	})
}

func TestStalledProbeTimeoutRetainsSession(t *testing.T) {
	c, _ := newRPCFixture(t, func(string, object, bool) object { return nil })
	c.http.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	synctest.Test(t, func(t *testing.T) {
		logs := make(chan Diagnostic, 2)
		c.cfg.OnDiagnostic = func(d Diagnostic) { logs <- d }
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		c.lastSync = time.Now()
		c.setStatus("authenticated", "connected", "current", "")
		go c.watchRecovery(ctx, cancel)
		time.Sleep(5*time.Minute + 15*time.Second)
		synctest.Wait()
		require.Len(t, logs, 2)
		require.Equal(t, "check_session", (<-logs).Action)
		retry := <-logs
		require.Equal(t, "TIMEOUT", retry.Code)
		require.Equal(t, time.Minute, retry.RetryAfter)
		require.NoError(t, ctx.Err())
		require.Equal(t, "authenticated", c.Status().Auth)
		require.Equal(t, "degraded", c.Status().Recovery)
	})
}

func TestStalledSocketHandsOffToReconnectWorker(t *testing.T) {
	for _, auth := range []string{"authenticated", "auth_required"} {
		t.Run(auth, func(t *testing.T) {
			var checks atomic.Int32
			c, _ := newRPCFixture(t, func(method string, _ object, _ bool) object {
				if method != "getUserInfo" {
					return nil // No account poll can succeed.
				}
				if checks.Add(1) > 1 && auth == "auth_required" {
					return object{"_fixture_error": object{"status": "ERROR", "status_det": "INVALID_AUTH"}}
				}
				return object{"user": object{"user_guid": "u0self"}}
			})
			socket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				for {
					if _, _, err := conn.Read(r.Context()); err != nil {
						return
					}
				}
			}))
			defer socket.Close()
			c.socket = "ws" + strings.TrimPrefix(socket.URL, "http")
			c.cfg.DirectMessagesOnly = true
			c.cfg.LoadCheckpoint = func(context.Context, string) (string, error) {
				return checkpointJSON(checkpoint{Version: 2, Account: "u0self", State: "10"}), nil
			}
			c.cfg.OnDiagnostic = func(d Diagnostic) {
				if d.Action == "connected" {
					// Simulate elapsed time before the socket workers start.
					c.mu.Lock()
					c.lastSync = time.Now().Add(-syncTimeout)
					c.mu.Unlock()
				}
			}
			raw, err := json.Marshal(c.session)
			require.NoError(t, err)
			session := &domains.Session{Provider: domains.ProviderRubika, Version: 1, UserID: "u0self", Data: raw}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoError(t, c.ConnectBatch(ctx, session, func(context.Context, domains.EventBatch) error { return nil }))
			defer c.Disconnect(ctx)
			select {
			case <-c.done:
			case <-ctx.Done():
				t.Fatal("stalled socket workers did not exit")
			}
			require.EqualValues(t, 2, checks.Load())
			require.Equal(t, "disconnected", c.Status().Transport)
			require.Equal(t, auth, c.Status().Auth)
			if auth == "auth_required" {
				require.Equal(t, "AUTH_REQUIRED", c.Status().LastError)
			} else {
				require.Equal(t, "RECOVERY_FAILED", c.Status().LastError)
			}
		})
	}
}
