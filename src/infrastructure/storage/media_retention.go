package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/mimalef70/goomni/src/domains"
)

// Limiting by state first uses the queue indexes: a connection's finished sends
// are never pruned, so visiting them for every file would grow without bound.
const pendingMediaQuery = `SELECT connection_id,request FROM operations WHERE state IN ('queued','sending','unknown') AND (?='' OR +connection_id=?)
 UNION ALL SELECT connection_id,request FROM schedules WHERE state IN ('active','paused') AND (?='' OR +connection_id=?)`

type pendingMedia struct {
	ids map[string]bool
	// unreadable reports a stored request whose references cannot be decoded.
	// Nothing of that connection may be deleted while it is pending.
	unreadable bool
}

// pendingMediaTx lists uploads needed by unfinished sends and schedules, for one
// connection or, with an empty conn, for all of them.
func pendingMediaTx(ctx context.Context, tx *sql.Tx, conn string) (map[string]*pendingMedia, error) {
	rows, err := tx.QueryContext(ctx, pendingMediaQuery, conn, conn, conn, conn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]*pendingMedia{}
	for rows.Next() {
		var owner, body string
		if err = rows.Scan(&owner, &body); err != nil {
			return nil, err
		}
		pending := result[owner]
		if pending == nil {
			pending = &pendingMedia{ids: map[string]bool{}}
			result[owner] = pending
		}
		var request domains.SendRequest
		if json.Unmarshal([]byte(body), &request) != nil {
			pending.unreadable = true
			continue
		}
		ids, err := domains.ReferencedMediaIDs(request)
		if err != nil {
			pending.unreadable = true
			continue
		}
		for _, id := range ids {
			pending.ids[id] = true
		}
	}
	return result, rows.Err()
}

func deleteMediaTx(ctx context.Context, tx *sql.Tx, conn, id string) error {
	all, err := pendingMediaTx(ctx, tx, conn)
	if err != nil {
		return err
	}
	if pending := all[conn]; pending != nil {
		if pending.unreadable {
			return errors.New("stored media references cannot be decoded")
		}
		if pending.ids[id] {
			return domains.E("MEDIA_IN_USE", "media is referenced by pending work", 409)
		}
	}
	r, err := tx.ExecContext(ctx, `DELETE FROM media WHERE connection_id=? AND id=?`, conn, id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n == 0 {
		err = notFound()
	}
	return err
}

// ExpiredMedia returns the next uploads created before the given time that no
// unfinished work needs, including those of deleted devices. next is the cursor
// of the following page and zero after the last one.
func (s *Store) ExpiredMedia(ctx context.Context, before, after int64, limit int) (expired []domains.Media, next int64, err error) {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer s.rollbackTx(tx)
	pending, err := pendingMediaTx(ctx, tx, "")
	if err != nil {
		return nil, 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid,id,connection_id,size,path,created_at FROM media WHERE rowid>? ORDER BY rowid LIMIT ?`, after, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	visited := 0
	for rows.Next() {
		var v domains.Media
		var created int64
		if err = rows.Scan(&next, &v.ID, &v.ConnectionID, &v.Size, &v.Path, &created); err != nil {
			return nil, 0, err
		}
		visited++
		p := pending[v.ConnectionID]
		if created < before && (p == nil || (!p.unreadable && !p.ids[v.ID])) {
			v.CreatedAt = stamp(created)
			expired = append(expired, v)
		}
	}
	if visited < limit {
		next = 0
	}
	return expired, next, rows.Err()
}

// DeleteExpiredMedia removes only the registration, and checks again that no
// unfinished work needs it. Unlike DeleteMedia it accepts deleted devices.
func (s *Store) DeleteExpiredMedia(ctx context.Context, conn, id string) error {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	if err = deleteMediaTx(ctx, tx, conn, id); err != nil {
		return err
	}
	return s.commitTx(tx)
}
