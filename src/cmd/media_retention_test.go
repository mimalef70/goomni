package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mimalef70/goomni/src/domains"
	"github.com/mimalef70/goomni/src/infrastructure/mediafile"
	"github.com/mimalef70/goomni/src/infrastructure/providers"
	"github.com/mimalef70/goomni/src/infrastructure/storage"
	"github.com/stretchr/testify/require"
)

func TestExpireMediaRemovesOnlyFinishedUploads(t *testing.T) {
	ctx := context.Background()
	st, err := storage.Open(filepath.Join(t.TempDir(), "test.db"), bytes.Repeat([]byte{7}, 32), providers.Contracts())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	root := t.TempDir()
	files, err := mediafile.Open(root, st.MediaFileRegistered)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, files.Close()) })
	d, err := st.CreateDevice(ctx, "one", domains.ProviderBale)
	require.NoError(t, err)
	upload := func(age time.Duration) (string, string) {
		u, err := files.Begin(ctx, d.ConnectionID)
		require.NoError(t, err)
		_, err = u.File.WriteString("data")
		require.NoError(t, err)
		require.NoError(t, u.Publish())
		require.NoError(t, st.SaveMedia(ctx, domains.Media{ID: u.ID(), ConnectionID: d.ConnectionID, Path: u.RelativePath(), Size: 4, CreatedAt: time.Now().Add(-age)}))
		u.Release()
		return u.ID(), filepath.Join(root, filepath.FromSlash(u.RelativePath()))
	}
	week := 7 * 24 * time.Hour
	_, unused := upload(week)
	pendingID, pending := upload(week)
	_, recent := upload(0)
	_, missing := upload(week)
	require.NoError(t, os.Remove(missing))
	_, _, err = st.Enqueue(ctx, d.ConnectionID, domains.SendRequest{Kind: "image", MediaID: pendingID, Peer: domains.Peer{Type: "user", ID: "42"}}, "key", domains.AdmissionLimits{Global: 10})
	require.NoError(t, err)

	count, size, err := expireMedia(ctx, st, files, time.Now().Add(-72*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 2, count)
	require.Equal(t, int64(8), size)
	require.NoFileExists(t, unused)
	require.FileExists(t, pending)
	require.FileExists(t, recent)

	count, _, err = expireMedia(ctx, st, files, time.Now().Add(-72*time.Hour))
	require.NoError(t, err)
	require.Zero(t, count)
	left, err := os.ReadDir(filepath.Join(root, ".gobale-staging"))
	require.NoError(t, err)
	require.Empty(t, left)
}

func TestMediaRetentionCanBeDisabled(t *testing.T) {
	startMediaRetention(context.Background(), nil, nil, 0)()
}
