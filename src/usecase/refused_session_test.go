package usecase

import (
	"testing"
	"time"

	"github.com/mimalef70/goomni/src/domains"
	"github.com/stretchr/testify/require"
)

func TestRefusedSessionAllowsSignInWithoutLosingTheOldSession(t *testing.T) {
	client := &fakeClient{status: domains.ConnectionStatus{Auth: "authenticated", Transport: "connected", Recovery: "degraded", LastError: "RECOVERY_FAILED"}}
	registry := reconnectTestRegistry(t, func(domains.Device) domains.Client { return client })
	s, st := testService(t, Options{Providers: registry, ReconnectWorkers: 1}, nil)
	d, err := st.CreateDevice(s.ctx, "refused", domains.ProviderEitaa)
	require.NoError(t, err)
	old := &domains.Session{Provider: d.Provider, Version: 1, UserID: "42", Token: "old"}
	require.NoError(t, st.SaveSession(s.ctx, d.ConnectionID, old))
	e, err := s.entry(d)
	require.NoError(t, err)
	e.desired = true

	_, err = s.StartAuth(s.ctx, d.ID, "989120000000")
	require.ErrorContains(t, err, "log out before")

	client.status.RecoveryAction = "login_required"
	status, err := s.Status(s.ctx, d.ID)
	require.NoError(t, err)
	require.Equal(t, "auth_required", status.Auth)
	require.Equal(t, "login_required", status.RecoveryAction)
	require.True(t, status.RequiresReauth)
	cursor := reconnectCursor{}
	s.reconnectPass(&cursor)
	s.wg.Wait()
	saved, err := st.LoadSession(s.ctx, d.ConnectionID)
	require.NoError(t, err)
	require.Equal(t, old, saved)

	challenge, err := s.StartAuth(s.ctx, d.ID, "989120000000")
	require.NoError(t, err)
	saved, err = st.LoadSession(s.ctx, d.ConnectionID)
	require.NoError(t, err)
	require.Equal(t, old, saved, "an unfinished sign-in must not drop the old session")

	client.authSession = &domains.Session{Provider: d.Provider, Version: 1, UserID: "42", Token: "new"}
	_, err = s.SubmitCode(s.ctx, d.ID, challenge.ID, "12345")
	require.NoError(t, err)
	saved, err = st.LoadSession(s.ctx, d.ConnectionID)
	require.NoError(t, err)
	require.Equal(t, "new", saved.Token)
	require.True(t, e.desired)
	require.Equal(t, "connected", e.adminStatus(time.Now()).Transport)
}
