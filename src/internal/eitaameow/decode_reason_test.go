package eitaameow

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/mimalef70/goomni/src/domains"
)

func TestDecodeReasonLocatesFailureWithoutResponseContent(t *testing.T) {
	c, err := bundledCodec()
	if err != nil {
		t.Fatal(err)
	}
	encode := func(kind string, v object) []byte {
		var b bytes.Buffer
		if err := c.encodeType(&b, kind, v, 0); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	state := encode("updates.State", object{"_": "updates.state", "pts": 1, "qts": 0, "date": 100, "seq": 0, "unread_count": 0})
	rejected := encode("Error", object{"_": "eitta_error", "code": 401, "text": "private words"})
	unknown := binary.LittleEndian.AppendUint32(nil, 0x01020304)
	for _, tt := range []struct {
		name, want string
		raw        []byte
	}{
		{"unknown root", "decode:updates.getState:root=0x01020304:bytes=4:at=root:unknown_TL_constructor_0x01020304", unknown},
		{"truncated field", "root=updates.state:bytes=20:at=updates.state.unread_count:unexpected_EOF", state[:20]},
		{"trailing data", "root=updates.state:bytes=36:at=root:trailing_TL_bytes", append(append([]byte(nil), state...), "private word"...)},
		{"trailing after error", "root=eitta_error:", append(append([]byte(nil), rejected...), 0, 0, 0, 0)},
		{"too short", "root=short:bytes=2:", []byte{1, 2}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := c.decodeResponse("updates.getState", tt.raw)
			if err == nil {
				t.Fatal("invalid response accepted")
			}
			got := c.decodeReason("updates.getState", tt.raw, err)
			if !strings.Contains(got, tt.want) || strings.Contains(got, "private") {
				t.Fatalf("reason=%s", got)
			}
		})
	}
}

func TestUnreadableReadReceiptDoesNotHoldBackMessages(t *testing.T) {
	for field, receipt := range map[string]object{
		"peer":               {"_": "updateReadHistoryInbox", "peer": object{"_": "peerUser", "user_id": int64(0)}, "max_id": 12, "still_unread_count": 0, "pts": 8, "pts_count": 1},
		"max_id":             {"_": "updateReadHistoryInbox", "peer": object{"_": "peerUser", "user_id": int64(43)}, "max_id": -1, "still_unread_count": 0, "pts": 8, "pts_count": 1},
		"still_unread_count": {"_": "updateReadHistoryInbox", "peer": object{"_": "peerUser", "user_id": int64(43)}, "max_id": 12, "still_unread_count": -1, "pts": 8, "pts_count": 1},
	} {
		t.Run(field, func(t *testing.T) {
			c, _ := nativeFixture(t, func(string, object) (object, int) {
				return object{"_": "updates.difference", "new_messages": []object{{"_": "message", "id": 12, "peer_id": object{"_": "peerUser", "user_id": 43}, "date": 100, "message": "synthetic"}}, "new_encrypted_messages": []object{}, "other_updates": []object{receipt}, "chats": []object{}, "users": []object{}, "state": object{"_": "updates.state", "pts": 9, "qts": 0, "date": 101, "seq": 0, "unread_count": 0}}, 200
			})
			c.session.Token, c.session.UserID = "synthetic", "42"
			var reports []RecoveryReport
			c.cfg.OnRecovery = func(r RecoveryReport) { reports = append(reports, r) }
			cp := checkpoint{Version: 1, Account: "42", PTS: 7, Date: 100}
			delivered := 0
			next, err := c.pollPage(context.Background(), checkpointJSON(cp), cp, func(_ context.Context, b domains.EventBatch) error {
				if len(b.Events) != 1 || b.Events[0].Type != "message" {
					t.Fatalf("events=%#v", b.Events)
				}
				delivered++
				return nil
			})
			if err != nil || delivered != 1 || next.PTS != 9 {
				t.Fatalf("delivered=%d next=%+v err=%v", delivered, next, err)
			}
			if len(reports) != 1 || reports[0].Action != "skipped" || !strings.HasSuffix(reports[0].Reason, "update:updateReadHistoryInbox:"+field) {
				t.Fatalf("reports=%+v", reports)
			}
		})
	}
}

func TestInvalidDeletionStillStopsThePage(t *testing.T) {
	c, _ := nativeFixture(t, func(string, object) (object, int) { return nil, 500 })
	_, _, _, err := c.projectStateUpdate(object{"_": "updateDeleteMessages", "messages": []any{int32(-1)}, "pts": 8, "pts_count": 1}, "")
	var de *domains.Error
	if !errors.As(err, &de) || c.skipUnreadableReceipt("updates.getDifference", "updateDeleteMessages", err) {
		t.Fatalf("deletion was skipped: %v", err)
	}
}
