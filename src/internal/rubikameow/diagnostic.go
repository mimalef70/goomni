package rubikameow

import (
	"context"
	"errors"
	"time"

	"github.com/mimalef70/goomni/src/domains"
)

// Diagnostic is deliberately limited to local labels, counts and durations.
// The callback may run concurrently for the socket and recovery workers.
type Diagnostic struct {
	Stage, Action, Code string
	PeerTag             string
	Pending, Failures   int
	RetryAfter          time.Duration
	SinceSync           time.Duration
}

func (c *Client) report(d Diagnostic, err error) {
	if c.cfg.OnDiagnostic == nil {
		return
	}
	if err != nil {
		d.Code = diagnosticCode(err)
	}
	c.mu.RLock()
	if !c.lastSync.IsZero() {
		d.SinceSync = time.Since(c.lastSync)
	}
	c.mu.RUnlock()
	c.cfg.OnDiagnostic(d)
}

// Storage, hooks and provider responses may contain private data, even in
// domain errors. Never pass through arbitrary strings.
func diagnosticCode(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "TIMEOUT"
	}
	if errors.Is(err, context.Canceled) {
		return "CANCELLED"
	}
	var de *domains.Error
	if errors.As(err, &de) {
		switch de.Code {
		case "PROVIDER_PROTOCOL_ERROR", "PROVIDER_FORBIDDEN", "PROVIDER_INVALID_ARGUMENT",
			"PROVIDER_REJECTED", "PROVIDER_TRANSPORT_ERROR", "PROVIDER_HTTP_ERROR",
			"AUTH_REQUIRED", "ACCOUNT_CHANGED", "DEVICE_REGISTRATION_REQUIRED", "RATE_LIMITED",
			"INVALID_CHECKPOINT", "CHECKPOINT_CONFLICT", "INVALID_EVENT", "INVALID_EVENT_BATCH":
			return de.Code
		}
	}
	return "RECOVERY_ERROR"
}
