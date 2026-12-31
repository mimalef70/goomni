package usecase

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mimalef70/goomni/src/domains"
	"github.com/stretchr/testify/require"
)

type accountEventFixture struct {
	t      *testing.T
	s      *Service
	client *fakeClient
	device domains.Device
	states map[string]*accountState
	now    time.Time
}

func newAccountEventFixture(t *testing.T, bound bool) *accountEventFixture {
	t.Helper()
	f := &accountEventFixture{t: t, client: &fakeClient{status: readyStatus()}, states: map[string]*accountState{}, now: time.Now().UTC().Truncate(time.Millisecond)}
	s, st := testService(t, Options{}, func(domains.Device) domains.Client { return f.client })
	f.s, f.device = s, mustDevice(t, s, "one")
	if bound {
		require.NoError(t, st.SaveSession(s.ctx, f.device.ConnectionID, &domains.Session{Provider: f.device.Provider, Version: 1, UserID: "42", Token: "token"}))
	}
	e, err := s.entry(f.device)
	require.NoError(t, err)
	e.setDesired(true)
	return f
}

func (f *accountEventFixture) set(auth, transport, lastError string) {
	f.client.mu.Lock()
	defer f.client.mu.Unlock()
	f.client.status.Auth, f.client.status.Transport, f.client.status.LastError = auth, transport, lastError
}

func (f *accountEventFixture) after(d time.Duration) {
	f.now = f.now.Add(d)
	f.s.reportAccountStates(f.states, f.now)
}

func (f *accountEventFixture) events() []domains.Event {
	f.t.Helper()
	events, err := f.s.serviceRuntime.eventStore.ListEvents(f.s.ctx, f.device.ConnectionID, "", 100, 0)
	require.NoError(f.t, err)
	return events
}

func (f *accountEventFixture) types() map[string]int {
	result := map[string]int{}
	for _, event := range f.events() {
		result[event.Type]++
	}
	return result
}

func TestAccountEventsReportEachSettledChangeOnce(t *testing.T) {
	f := newAccountEventFixture(t, true)
	f.after(0)
	f.after(accountEventInterval)
	require.Equal(t, map[string]int{eventDeviceConnected: 1}, f.types())

	// A short interruption is not worth a notification.
	f.set("authenticated", "disconnected", "CONNECTION_LOST")
	f.after(accountEventInterval)
	f.after(disconnectedSettle - time.Second)
	f.set("authenticated", "connected", "")
	f.after(accountEventInterval)
	require.Equal(t, map[string]int{eventDeviceConnected: 1}, f.types())

	f.set("authenticated", "disconnected", "CONNECTION_LOST")
	f.after(accountEventInterval)
	since := f.now
	f.after(disconnectedSettle)
	f.after(disconnectedSettle)
	require.Equal(t, map[string]int{eventDeviceConnected: 1, eventDeviceDisconnected: 1}, f.types())
	for _, event := range f.events() {
		if event.Type == eventDeviceDisconnected {
			require.Equal(t, since, event.Time.UTC())
			require.Equal(t, "42", event.AccountID)
			require.JSONEq(t, `{"reason":"connection_lost","auto_reconnect":true,"last_error":"CONNECTION_LOST"}`, string(event.Payload))
		}
	}

	f.set("auth_required", "disconnected", "AUTH_REQUIRED")
	f.after(accountEventInterval)
	require.Zero(t, f.types()[eventDeviceLoggedOut])
	f.after(loggedOutSettle)
	f.after(loggedOutSettle)
	require.Equal(t, 1, f.types()[eventDeviceLoggedOut])

	f.set("authenticated", "connected", "")
	f.after(accountEventInterval)
	require.Equal(t, map[string]int{eventDeviceConnected: 2, eventDeviceDisconnected: 1, eventDeviceLoggedOut: 1}, f.types())
}

func TestAccountEventsReportCurrentStateAfterRestart(t *testing.T) {
	f := newAccountEventFixture(t, true)
	f.after(0)
	f.states = map[string]*accountState{}
	f.after(accountEventInterval)
	require.Equal(t, map[string]int{eventDeviceConnected: 2}, f.types())
}

func TestAccountEventsIgnoreUnpairedAndDeletedAccounts(t *testing.T) {
	f := newAccountEventFixture(t, false)
	f.set("unauthenticated", "disconnected", "")
	f.after(0)
	f.after(2 * disconnectedSettle)
	require.Empty(t, f.events())

	f.s.mu.Lock()
	delete(f.s.clients, f.device.ConnectionID)
	f.s.mu.Unlock()
	f.after(accountEventInterval)
	require.Empty(t, f.states)
}

func TestAccountEventDuringSignInIsNotAnOutage(t *testing.T) {
	for _, auth := range []string{"awaiting_code", "awaiting_password"} {
		require.Empty(t, accountEvent(domains.ConnectionStatus{Auth: auth, Transport: "disconnected"}))
	}
}

func TestAccountEventRetryKeepsItsIdentity(t *testing.T) {
	since := time.Now()
	status := domains.ConnectionStatus{Auth: "auth_required"}
	first := newAccountEvent("conn", eventDeviceLoggedOut, since, status, true)
	again := newAccountEvent("conn", eventDeviceLoggedOut, since, status, true)
	require.Equal(t, first.ID, again.ID)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(first.Payload, &payload))
	require.Equal(t, false, payload["auto_reconnect"])
}

func TestAccountEventFollowsWebhookSubscription(t *testing.T) {
	for name, events := range map[string][]string{"subscribed": {eventDeviceConnected}, "other": {"message"}} {
		t.Run(name, func(t *testing.T) {
			f := newAccountEventFixture(t, true)
			url, secret := "https://hook.example.com", "secret"
			_, err := f.s.serviceRuntime.webhookStore.PatchWebhook(f.s.ctx, f.device.ConnectionID, domains.WebhookPatch{URL: &url, Secret: &secret, Events: &events})
			require.NoError(t, err)
			f.after(0)
			jobs, err := f.s.serviceRuntime.webhookStore.ClaimDeliveries(f.s.ctx, 10, time.Now().Add(time.Minute))
			require.NoError(t, err)
			require.Len(t, f.events(), 1)
			require.Len(t, jobs, map[string]int{"subscribed": 1, "other": 0}[name])
		})
	}
}
