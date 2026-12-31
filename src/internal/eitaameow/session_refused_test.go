package eitaameow

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/mimalef70/goomni/src/domains"
)

func TestRefusedRenewalAsksForSignInAndKeepsSession(t *testing.T) {
	reply := object{"_": "eitta_error", "code": 401, "text": "INVALID_LOGIN"}
	c, _ := nativeFixture(t, func(string, object) (object, int) { return reply, 200 })
	c.session.Token, c.session.UserID = "synthetic", "42"
	c.cfg.PersistSession = func(context.Context, *domains.Session) error { return nil }
	var last RecoveryReport
	c.cfg.OnRecovery = func(r RecoveryReport) { last = r }
	c.setStatus("authenticated", "connected", "degraded", "RECOVERY_FAILED")
	check := func(want string) {
		t.Helper()
		if c.checkStalledSession(t.Context(), "42") {
			t.Fatal("a refused renewal must not end the connection")
		}
		if got := c.Status(); got.RecoveryAction != want || got.Auth != "authenticated" || last.Action != want {
			t.Fatalf("want %s, got %+v and report %+v", want, got, last)
		}
	}
	check("retry_probe")
	if last.Reason != "SESSION_RENEWAL_REJECTED:code_401:INVALID_LOGIN" {
		t.Fatalf("unhelpful reason %q", last.Reason)
	}
	check("retry_probe")
	// Anything else before the limit starts the count again.
	reply = object{"_": "eitta_error", "code": 500, "text": "INTERNAL"}
	check("retry_probe")
	reply = object{"_": "eitaa_updates_expire_token"}
	check("retry_probe")
	check("retry_probe")
	check("login_required")
	// Later transient failures do not make the request flicker.
	reply = object{"_": "eitta_error", "code": 500, "text": "INTERNAL"}
	check("login_required")
	if c.session.Token != "synthetic" {
		t.Fatal("stored session was discarded")
	}
}

func TestProviderReasonDropsPrivateText(t *testing.T) {
	for text, want := range map[string]string{
		"USER_DEACTIVATED":      "code_400:USER_DEACTIVATED",
		"PEER_98912345678":      "code_400:PEER_N",
		"token abc for user 42": "code_400",
		"":                      "code_400",
	} {
		if got := providerReason(object{"code": 400, "text": text}); got != want {
			t.Errorf("%q gave %q", text, got)
		}
	}
}

func TestFullPeerCacheNeverBlocksSync(t *testing.T) {
	c, _ := nativeFixture(t, func(string, object) (object, int) { return nil, 500 })
	c.session.UserID = "42"
	saves := 0
	c.cfg.PersistSession = func(context.Context, *domains.Session) error { saves++; return nil }
	fill := func(kind string) {
		c.session.Peers = make(map[string]object, maxPeers)
		for i := range maxPeers {
			id := int64(1000 + i)
			ref := object{"_": "inputPeerChannel", "channel_id": id, "access_hash": int64(1)}
			if kind == "user" {
				ref = object{"_": "inputPeerUser", "user_id": id, "access_hash": int64(1)}
			}
			c.session.Peers[fmt.Sprintf("%s:%d", kind, id)] = ref
		}
	}
	remember := func(o object) {
		t.Helper()
		if err := c.rememberEntities(t.Context(), o); err != nil {
			t.Fatal(err)
		}
		if len(c.session.Peers) != maxPeers {
			t.Fatalf("cache holds %d peers", len(c.session.Peers))
		}
	}
	person := object{"users": []any{object{"_": "user", "id": 7, "access_hash": 9}, object{"_": "user", "id": 8, "access_hash": 9}}}
	fill("channel")
	remember(object{"chats": []any{object{"_": "channel", "id": 5, "access_hash": 9}}})
	if c.session.Peers["channel:5"] != nil || saves != 0 {
		t.Fatal("a new channel rotated through a full cache")
	}
	for _, kind := range []string{"channel", "user"} {
		fill(kind)
		remember(person)
		if c.session.Peers["user:7"] == nil || c.session.Peers["user:8"] == nil {
			t.Fatalf("new people were not kept over old %s entries", kind)
		}
	}
	fill("channel")
	delete(c.session.Peers, "channel:1000")
	c.session.Peers["user:1"] = object{"_": "inputPeerUser", "user_id": int64(1), "access_hash": int64(1)}
	remember(person)
	if c.session.Peers["user:1"] == nil {
		t.Fatal("a person was dropped while channels remained")
	}
}

func TestAccountPageReportsWhatWasRejected(t *testing.T) {
	c, _ := nativeFixture(t, func(string, object) (object, int) {
		return object{"_": "updates.differenceEmpty", "date": 50, "seq": 0}, 200
	})
	c.session.Token, c.session.UserID = "synthetic", "42"
	_, err := c.pollPage(t.Context(), "", checkpoint{Version: 2, Account: "42", Date: 100}, func(context.Context, domains.EventBatch) error { return nil })
	if got := recoveryReason(err); !strings.HasSuffix(got, ":went_back:date") {
		t.Fatalf("reason %q", got)
	}
}
