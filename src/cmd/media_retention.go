package cmd

import (
	"context"
	"errors"
	"time"

	"github.com/mimalef70/goomni/src/domains"
	"github.com/mimalef70/goomni/src/infrastructure/mediafile"
	"github.com/mimalef70/goomni/src/infrastructure/storage"
	"github.com/sirupsen/logrus"
)

const (
	mediaRetentionInterval = time.Hour
	mediaRetentionBatch    = 200
	// Each file needs a few disk syncs. Resting keeps a large first pass from
	// competing with live message persistence.
	mediaRetentionPause = 20 * time.Millisecond
)

// startMediaRetention returns a stop function that waits for the current file.
func startMediaRetention(ctx context.Context, st *storage.Store, files *mediafile.Manager, age time.Duration) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if age <= 0 {
			return
		}
		for {
			count, bytes, err := expireMedia(ctx, st, files, time.Now().Add(-age))
			if ctx.Err() != nil {
				return
			}
			log := logrus.WithFields(logrus.Fields{"files": count, "bytes": bytes})
			if err != nil {
				log.WithField("code", "MEDIA_RETENTION_DEFERRED").Warn("Media retention deferred")
			} else if count > 0 {
				log.Info("Expired uploads removed")
			}
			if !restMedia(ctx, mediaRetentionInterval) {
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// expireMedia makes one pass. One file that cannot be removed does not hold back
// the others; it is tried again on the next pass.
func expireMedia(ctx context.Context, st *storage.Store, files *mediafile.Manager, before time.Time) (count int, bytes int64, first error) {
	for cursor := int64(0); ; {
		expired, next, err := st.ExpiredMedia(ctx, before.UnixMilli(), cursor, mediaRetentionBatch)
		if err != nil {
			return count, bytes, errors.Join(first, err)
		}
		for _, v := range expired {
			err := files.Expire(ctx, v.ConnectionID, v.ID, v.Path, func(ctx context.Context) error {
				return st.DeleteExpiredMedia(ctx, v.ConnectionID, v.ID)
			})
			var known *domains.Error
			switch {
			case err == nil:
				count++
				bytes += v.Size
			case errors.As(err, &known) && known.Code == "MEDIA_IN_USE":
				// A send accepted after the listing still needs this file.
			case first == nil:
				first = err
			}
			if !restMedia(ctx, mediaRetentionPause) {
				return count, bytes, first
			}
		}
		if next == 0 {
			return count, bytes, first
		}
		cursor = next
	}
}

func restMedia(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
