package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mimalef70/goomni/src/domains"
	"github.com/mimalef70/goomni/src/infrastructure/providers"
	"github.com/stretchr/testify/require"
)

const day = 24 * time.Hour

var hook = []domains.WebhookTarget{{URL: "https://synthetic.test/webhook", Secret: "synthetic"}}

// addHistory stores one event of the given age, with one delivery in state
// unless state is empty.
func addHistory(t *testing.T, s *Store, conn, id, peer, kind, state string, age time.Duration) string {
	t.Helper()
	ctx := context.Background()
	e := event(id, "")
	e.Type, e.Peer.ID, e.Time = kind, peer, time.Now().Add(-age)
	var targets []domains.WebhookTarget
	if state != "" {
		targets = hook
	}
	created, err := s.AppendEvent(ctx, conn, e, targets)
	require.NoError(t, err)
	require.True(t, created)
	stored, at := scopedEventID(conn, e), time.Now().Add(-age).UnixMilli()
	_, err = s.db.Exec(`UPDATE events SET created_at=? WHERE id=?`, at, stored)
	require.NoError(t, err)
	if state != "" {
		_, err = s.db.Exec(`UPDATE deliveries SET created_at=?,state=?,next_at=? WHERE event_id=?`, at, state, time.Time{}.UnixMilli(), stored)
		require.NoError(t, err)
	}
	return stored
}

func prune(t *testing.T, s *Store, policy RetentionPolicy) RetentionResult {
	t.Helper()
	result, err := s.pruneHistory(context.Background(), policy, &retentionCursor{}, time.Now(), func(context.Context, time.Duration) error { return nil })
	require.NoError(t, err)
	return result
}

func has(t *testing.T, s *Store, table, column, id string) bool {
	t.Helper()
	var found bool
	require.NoError(t, s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM `+table+` WHERE `+column+`=?)`, id).Scan(&found))
	return found
}

func TestRetentionKeepsUnfinishedWorkAndRecentHistory(t *testing.T) {
	s, _ := testStore(t)
	d := device(t, s, "retention-states")
	ids := map[string]string{}
	for _, state := range []string{"delivered", "queued", "retry", "delivering", "failed", "paused", "cancelled"} {
		ids[state] = addHistory(t, s, d.ConnectionID, "old-"+state, "42", "message", state, 60*day)
	}
	middle := addHistory(t, s, d.ConnectionID, "middle", "42", "message", "delivered", 10*day)
	recent := addHistory(t, s, d.ConnectionID, "recent", "42", "message", "delivered", day)

	require.Equal(t, RetentionResult{Deliveries: 2, Events: 1}, prune(t, s, RetentionPolicy{Deliveries: 3 * day, Events: 30 * day}))
	for state, id := range ids {
		require.Equal(t, state != "delivered", has(t, s, "deliveries", "event_id", id), state)
		require.Equal(t, state != "delivered", has(t, s, "events", "id", id), state)
	}
	require.False(t, has(t, s, "deliveries", "event_id", middle))
	require.True(t, has(t, s, "events", "id", middle))
	require.True(t, has(t, s, "deliveries", "event_id", recent))

	// A failed delivery releases its event only after it finally succeeds.
	_, err := s.db.Exec(`UPDATE deliveries SET state='delivered' WHERE event_id=?`, ids["failed"])
	require.NoError(t, err)
	require.Equal(t, RetentionResult{Deliveries: 1, Events: 1}, prune(t, s, RetentionPolicy{Deliveries: 3 * day, Events: 30 * day}))
	require.Equal(t, RetentionResult{}, prune(t, s, RetentionPolicy{Deliveries: 3 * day, Events: 30 * day}))
}

func TestRetentionNeverReacceptsPrunedEvents(t *testing.T) {
	s, path := testStore(t)
	ctx := context.Background()
	d := device(t, s, "retention-replay")
	addHistory(t, s, d.ConnectionID, "answered", "42", "message", "delivered", 60*day)
	addHistory(t, s, d.ConnectionID, "newer", "42", "message", "", day)
	require.Equal(t, RetentionResult{Deliveries: 1, Events: 1}, prune(t, s, RetentionPolicy{Deliveries: 3 * day, Events: 30 * day}))
	require.NoError(t, s.Close())
	s, err := Open(path, testKey, providers.Contracts())
	require.NoError(t, err)
	defer s.Close()

	replayed := event("answered", "")
	created, err := s.AppendEvent(ctx, d.ConnectionID, replayed, hook)
	require.NoError(t, err)
	require.False(t, created)

	// The rest of a recovery page, its checkpoint and a proof that names the
	// pruned event must still be accepted, or recovery would never advance.
	fresh := event("fresh", "")
	n, err := s.AppendBatch(ctx, d.ConnectionID, domains.EventBatch{
		Events:      []domains.Event{replayed, fresh},
		Proofs:      []domains.AcceptanceProof{{EventID: "answered", Provider: domains.ProviderBale, Kind: baleProofKind(t, s), RequestID: "1"}},
		Checkpoints: []domains.CheckpointTransition{{Scope: domains.DefaultCheckpointScope, Next: "next"}},
	}, hook)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	deliveries, err := s.ListDeliveries(ctx, d.ConnectionID, 50, 0)
	require.NoError(t, err)
	require.Len(t, deliveries, 1)
	require.Equal(t, scopedEventID(d.ConnectionID, fresh), deliveries[0].EventID)
	checkpoint, err := s.Checkpoint(ctx, d.ConnectionID)
	require.NoError(t, err)
	require.Equal(t, "next", checkpoint)
}

func baleProofKind(t *testing.T, s *Store) string {
	t.Helper()
	policy := s.acceptancePolicy(domains.ProviderBale, "")
	require.NotNil(t, policy)
	return policy.Kind
}

func TestRetentionKeepsConversationSummary(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	d := device(t, s, "retention-chats")
	for i := range 3 {
		addHistory(t, s, d.ConnectionID, fmt.Sprintf("quiet-%d", i), "42", "message", "", time.Duration(90-i)*day)
	}
	head := addHistory(t, s, d.ConnectionID, "quiet-head", "42", "message", "", 80*day)
	require.Equal(t, 3, prune(t, s, RetentionPolicy{Deliveries: day, Events: 30 * day}).Events)
	chats, err := s.ListChats(ctx, d.ConnectionID, 50, 0)
	require.NoError(t, err)
	require.Len(t, chats, 1)
	require.Equal(t, 1, chats[0].Count)
	require.Equal(t, head, chats[0].LastEvent.ID)
}

func TestRetentionOfUnsubscribedEventTypes(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	filtered, unfiltered, global := device(t, s, "filtered"), device(t, s, "unfiltered"), device(t, s, "global")
	_, err := s.PatchWebhook(ctx, filtered.ConnectionID, domains.WebhookPatch{URL: ptr("https://synthetic.test/device"), Events: &[]string{"message"}})
	require.NoError(t, err)
	_, err = s.PatchWebhook(ctx, unfiltered.ConnectionID, domains.WebhookPatch{URL: ptr("https://synthetic.test/device")})
	require.NoError(t, err)
	wanted, noise := map[string]string{}, map[string]string{}
	for _, d := range []domains.Device{filtered, unfiltered, global} {
		noise[d.ID] = addHistory(t, s, d.ConnectionID, "noise", "42", "chat.updated", "", 10*day)
		addHistory(t, s, d.ConnectionID, "recent-noise", "42", "chat.updated", "", 2*day)
		wanted[d.ID] = addHistory(t, s, d.ConnectionID, "wanted", "42", "message", "", 10*day)
	}
	policy := RetentionPolicy{UnsubscribedEvents: 7 * day}
	withGlobal := policy
	withGlobal.GlobalWebhooks = true
	require.Zero(t, prune(t, s, withGlobal).Events, "global webhooks still select every type")
	require.Equal(t, 1, prune(t, s, policy).Events)
	for _, d := range []domains.Device{filtered, unfiltered, global} {
		require.True(t, has(t, s, "events", "id", wanted[d.ID]), d.ID)
		require.Equal(t, d.ID != "filtered", has(t, s, "events", "id", noise[d.ID]), d.ID)
	}
}

func TestRetentionDrainsBacklogInBatchesAndCanStop(t *testing.T) {
	s, _ := testStore(t)
	d := device(t, s, "retention-backlog")
	total := 2*retentionBatch + 50
	for i := range total {
		addHistory(t, s, d.ConnectionID, fmt.Sprintf("backlog-%d", i), "42", "message", "delivered", 60*day)
	}
	policy := RetentionPolicy{Deliveries: 3 * day, Events: 30 * day}
	stop := errors.New("stop")
	first, err := s.pruneHistory(context.Background(), policy, &retentionCursor{}, time.Now(), func(context.Context, time.Duration) error { return stop })
	require.ErrorIs(t, err, stop)
	require.Equal(t, RetentionResult{Deliveries: retentionBatch}, first)
	rest := prune(t, s, policy)
	require.Equal(t, RetentionResult{Deliveries: total - retentionBatch, Events: total - 1}, rest)
	var violations int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&violations))
	require.Zero(t, violations)
}

func TestRunRetentionStopsWithContextAndCanBeDisabled(t *testing.T) {
	s, _ := testStore(t)
	d := device(t, s, "retention-run")
	addHistory(t, s, d.ConnectionID, "old", "42", "message", "delivered", 60*day)
	s.RunRetention(context.Background(), RetentionPolicy{}, nil) // returns at once
	require.Equal(t, 1, count(t, s, "deliveries"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reported, done := make(chan RetentionResult, 1), make(chan struct{})
	go func() {
		defer close(done)
		s.RunRetention(ctx, RetentionPolicy{Deliveries: day}, func(r RetentionResult, err error) {
			if err == nil {
				reported <- r
			}
		})
	}()
	select {
	case r := <-reported:
		require.Equal(t, RetentionResult{Deliveries: 1}, r)
	case <-time.After(10 * time.Second):
		t.Fatal("retention did not run")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("retention did not stop")
	}
}

func count(t *testing.T, s *Store, table string) (n int) {
	t.Helper()
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM `+table).Scan(&n))
	return n
}

func TestRetentionMigratesSchemaNineWithoutScanningDeliveriesAtStartup(t *testing.T) {
	s, path := testStore(t)
	d := device(t, s, "retention-upgrade")
	addHistory(t, s, d.ConnectionID, "old", "42", "message", "delivered", 60*day)
	addHistory(t, s, d.ConnectionID, "head", "42", "message", "delivered", day)
	for _, ddl := range []string{`DROP TABLE pruned_events`, `DROP INDEX chat_summaries_head`, `DROP INDEX deliveries_event`, `UPDATE gobale_meta SET version=9`} {
		_, err := s.db.Exec(ddl)
		require.NoError(t, err)
	}
	require.NoError(t, s.Close())
	s, err := Open(path, testKey, providers.Contracts())
	require.NoError(t, err)
	defer s.Close()
	index := func(name string) bool { return has(t, s, "sqlite_master", "name", name) }
	require.True(t, index("chat_summaries_head"))
	require.False(t, index("deliveries_event"))
	require.Equal(t, 2, count(t, s, "events"))
	require.Equal(t, RetentionResult{Deliveries: 1, Events: 1}, prune(t, s, RetentionPolicy{Deliveries: 3 * day, Events: 30 * day}))
	require.True(t, index("deliveries_event"))
}

func TestRetentionQueriesUseIndexes(t *testing.T) {
	s, _ := testStore(t)
	for query, index := range map[string]string{
		deliveredHistoryQuery: "deliveries_queue",
		`SELECT 1 FROM deliveries l WHERE l.connection_id='a' AND l.event_id=?`:          "deliveries_event",
		`SELECT 1 FROM chat_summaries h WHERE h.connection_id='a' AND h.last_event_id=?`: "chat_summaries_head",
	} {
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+query, 1)
		require.NoError(t, err)
		plan := queryPlan(t, rows)
		require.Contains(t, plan, index)
		require.NotContains(t, plan, "TEMP B-TREE")
	}
}

func queryPlan(t *testing.T, rows *sql.Rows) string {
	t.Helper()
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(plan, "\n")
}
