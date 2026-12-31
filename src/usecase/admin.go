package usecase

import (
	"time"
	"unicode"

	"github.com/mimalef70/goomni/src/domains"
)

func (e *clientEntry) adminStatus(now time.Time) domains.ConnectionStatus {
	status, _ := e.adminSnapshot(now)
	return status
}

func (e *clientEntry) adminSnapshot(now time.Time) (domains.ConnectionStatus, *domains.PublicChallenge) {
	// Copy once so a refresh never advertises an awaiting state with no usable
	// challenge. This read does not wait for the lifecycle/provider operation lock.
	challenge := e.publicChallenge(now)
	e.clientMu.RLock()
	client := e.client
	desired, busy, failures, next := e.desired, e.reconnecting, e.failures, e.nextConnect
	e.clientMu.RUnlock()
	status := cleanStatus(client.Status())
	// Expired provider challenges can remain in a client's status until another
	// authentication call. Never advertise them as usable in a refreshed form.
	if status.Auth == "awaiting_code" || status.Auth == "awaiting_password" {
		if challenge == nil {
			status.Auth = "auth_required"
		}
	} else {
		challenge = nil
	}
	// The provider keeps refusing this session. It stays stored in case the
	// provider accepts it again, but callers must see that sign-in is needed.
	if status.Auth == "authenticated" && status.RecoveryAction == "login_required" {
		status.Auth = "auth_required"
	}
	switch {
	case status.Auth == "auth_required" || challenge != nil:
		status.RecoveryAction, status.NextRetryAt = "", time.Time{}
	case busy || status.Transport == "connecting" || status.Transport == "handshaking":
		status.RecoveryAction, status.NextRetryAt = "reconnecting", time.Time{}
	case desired && status.Transport != "connected":
		status.ConsecutiveFailures = failures
		status.NextRetryAt = next.UTC()
		status.RecoveryAction = "retry_scheduled"
		if next.IsZero() || !now.Before(next) {
			status.RecoveryAction = "reconnecting"
			status.NextRetryAt = time.Time{}
		}
	case status.Recovery == "recovering" && status.RecoveryAction == "":
		status.RecoveryAction = "syncing"
	}
	return status, challenge
}

func (e *clientEntry) publicChallenge(now time.Time) *domains.PublicChallenge {
	e.authMetaMu.Lock()
	defer e.authMetaMu.Unlock()
	if e.challenge != nil && !now.Before(e.challenge.ExpiresAt) {
		e.challenge = nil
	}
	if e.challenge == nil {
		return nil
	}
	copy := *e.challenge
	copy.AvailableDeliveries = append([]string{}, copy.AvailableDeliveries...)
	copy.AvailableSendCodeTypes = append([]int32{}, copy.AvailableSendCodeTypes...)
	return &copy
}

func (e *clientEntry) clearAuthMetadata() {
	e.authMetaMu.Lock()
	e.challenge = nil
	e.resendAvailableAt = time.Time{}
	e.authMetaMu.Unlock()
}

func maskedPhone(phone string) string {
	// Keep only the last two digits. No raw caller text can become UI markup or
	// reveal an international prefix with a short input.
	var digits []rune
	for _, r := range phone {
		if unicode.IsDigit(r) {
			digits = append(digits, r)
		}
	}
	if len(digits) < 3 {
		return "••••"
	}
	return "••••••••" + string(digits[len(digits)-2:])
}

// Initial pairing and a restored session waiting for a worker are not revocations.
func boundAccount(status *domains.ConnectionStatus, bound bool) {
	status.RequiresReauth = bound && (status.Auth == "auth_required" ||
		(status.Auth == "unauthenticated" && status.RecoveryAction == ""))
	if status.RequiresReauth {
		status.RecoveryAction, status.NextRetryAt = "login_required", time.Time{}
	}
}

// Writers own e.mu. The brief clientMu section also publishes state to
// adminSnapshot without waiting for any network call or the lifecycle lock.
func (e *clientEntry) setDesired(desired bool) {
	e.clientMu.Lock()
	e.desired = desired
	if !desired {
		e.failures, e.nextConnect = 0, time.Time{}
	}
	e.clientMu.Unlock()
}

func (e *clientEntry) setReconnecting(active bool) {
	e.clientMu.Lock()
	e.reconnecting = active
	e.clientMu.Unlock()
}

func (e *clientEntry) recordConnectResult(err error) {
	e.clientMu.Lock()
	defer e.clientMu.Unlock()
	if err == nil {
		e.failures, e.nextConnect = 0, time.Time{}
		return
	}
	e.failures++
	e.nextConnect = time.Now().Add(reconnectDelay(e.failures))
}
