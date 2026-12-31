package rubikameow

import (
	"context"
	"errors"

	"github.com/mimalef70/goomni/src/domains"
)

// Only an explicit rejection or a different bound identity proves session
// loss. A timeout or incomplete profile is inconclusive.
func (c *Client) checkSession(ctx context.Context) error {
	c.mu.RLock()
	account := c.session.UserID
	c.mu.RUnlock()
	profile, err := c.invoke(ctx, "getUserInfo", object{"user_guid": account}, false, "")
	if err != nil {
		return err
	}
	observed := asObject(profile["user"]).str("user_guid")
	if !(protocolRules{}).ValidateUserID(observed) {
		return protocolError()
	}
	if observed != account {
		return domains.E("ACCOUNT_CHANGED", "Rubika session changed account", 409)
	}
	return nil
}

func sessionRejected(err error) bool {
	var de *domains.Error
	return errors.As(err, &de) && (de.Code == "AUTH_REQUIRED" || de.Code == "ACCOUNT_CHANGED")
}

// A rejection while reading one peer is not enough evidence to erase an
// authenticated account. Confirm loss against the already-bound self identity.
// A transient validation failure retains the session and degraded recovery.
func (c *Client) recoveryAuthRequired(ctx context.Context, cause error) bool {
	var rejection *domains.Error
	if !errors.As(cause, &rejection) || rejection.Code != "AUTH_REQUIRED" {
		return false
	}
	return sessionRejected(c.checkSession(ctx))
}

// A nil result defers only this peer. Propagate a failed identity check so
// the scheduler can honor throttling or stop without a second self request.
func (c *Client) accountFailureForPeer(ctx context.Context, cause error) error {
	var rejection *domains.Error
	if !errors.As(cause, &rejection) {
		return cause
	}
	switch rejection.Code {
	case "PROVIDER_PROTOCOL_ERROR", "PROVIDER_FORBIDDEN", "PROVIDER_INVALID_ARGUMENT", "PROVIDER_REJECTED":
		return nil
	case "AUTH_REQUIRED":
		err := c.checkSession(ctx)
		if sessionRejected(err) {
			return errors.Join(errAuthLost, err)
		}
		return err
	}
	return cause
}
