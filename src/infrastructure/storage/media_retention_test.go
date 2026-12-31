package storage

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/mimalef70/goomni/src/domains"
	"github.com/stretchr/testify/require"
)

func expiredIDs(t *testing.T, s *Store, before time.Time) []string {
	t.Helper()
	ids := []string{}
	for cursor := int64(0); ; {
		// A page of one proves that pinned rows do not end the listing early.
		page, next, err := s.ExpiredMedia(context.Background(), before.UnixMilli(), cursor, 1)
		require.NoError(t, err)
		for _, v := range page {
			ids = append(ids, v.ID)
		}
		if next == 0 {
			return ids
		}
		cursor = next
	}
}

func TestExpiredMediaKeepsFilesThatUnfinishedWorkNeeds(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	d, gone := device(t, s, "media-expiry"), device(t, s, "media-expiry-deleted")
	old := time.Now().Add(-10 * 24 * time.Hour)
	save := func(conn, id string, created time.Time) {
		require.NoError(t, s.SaveMedia(ctx, domains.Media{ID: id, ConnectionID: conn, Path: conn + "/" + id, Size: 1, CreatedAt: created}))
	}
	for _, id := range []string{"queued", "scheduled", "sent", "unused"} {
		save(d.ConnectionID, id, old)
	}
	save(gone.ConnectionID, "deleted-device", old)
	save(d.ConnectionID, "recent", time.Now())
	image := func(id string) domains.SendRequest {
		return domains.SendRequest{Kind: "image", MediaID: id, Peer: domains.Peer{Type: "user", ID: "42"}}
	}
	limits := domains.AdmissionLimits{Global: 100}
	sent, _, err := s.Enqueue(ctx, d.ConnectionID, image("sent"), "sent", limits)
	require.NoError(t, err)
	_, err = s.ClaimOperations(ctx, 1)
	require.NoError(t, err)
	require.NoError(t, s.FinishOperation(ctx, d.ConnectionID, sent.ID, "succeeded", &domains.SendResult{MessageID: "1"}, "", ""))
	queued, _, err := s.Enqueue(ctx, d.ConnectionID, image("queued"), "queued", limits)
	require.NoError(t, err)
	_, err = s.CreateSchedule(ctx, d.ConnectionID, image("scheduled"), time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.NoError(t, s.DeleteDevice(ctx, gone.ConnectionID))

	before := time.Now().Add(-24 * time.Hour)
	require.Equal(t, []string{"sent", "unused", "deleted-device"}, expiredIDs(t, s, before))
	errorCode(t, s.DeleteExpiredMedia(ctx, d.ConnectionID, "queued"), "MEDIA_IN_USE")
	errorCode(t, s.DeleteExpiredMedia(ctx, d.ConnectionID, "scheduled"), "MEDIA_IN_USE")
	require.NoError(t, s.DeleteExpiredMedia(ctx, d.ConnectionID, "sent"))
	require.NoError(t, s.DeleteExpiredMedia(ctx, gone.ConnectionID, "deleted-device"))

	// A late retry of the finished send still returns it instead of failing.
	again, created, err := s.Enqueue(ctx, d.ConnectionID, image("sent"), "sent", limits)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, sent.ID, again.ID)

	_, err = s.db.Exec(`UPDATE operations SET request='{' WHERE id=?`, queued.ID)
	require.NoError(t, err)
	require.Empty(t, expiredIDs(t, s, before), "an unreadable pending request protects its whole connection")
}

func TestPendingMediaDoesNotVisitFinishedSends(t *testing.T) {
	s, _ := testStore(t)
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+pendingMediaQuery, "a", "a", "a", "a")
	require.NoError(t, err)
	defer rows.Close()
	plan := []string{}
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	joined := strings.Join(plan, "\n")
	require.Contains(t, joined, "operations_queue (state=?")
	require.Contains(t, joined, "schedules_due (state=?")
	require.NotContains(t, joined, "SCAN")
}

func TestStatisticsDoNotWaitForTheWriter(t *testing.T) {
	s, _ := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := device(t, s, "stats")
	_, err := s.AppendEvent(ctx, d.ConnectionID, event("one", ""), nil)
	require.NoError(t, err)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{})
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `UPDATE devices SET checkpoint='busy'`)
	require.NoError(t, err)

	stats, err := s.Stats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats["devices"])
	require.NotContains(t, stats, "events")
	totals, err := s.HistoryTotals(ctx)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"events": 1, "webhook_delivered": 0}, totals)
	_, err = s.statsDB.ExecContext(ctx, `DELETE FROM events`)
	require.Error(t, err, "the statistics connection must stay read-only")
}
