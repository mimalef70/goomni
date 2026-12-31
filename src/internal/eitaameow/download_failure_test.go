package eitaameow

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/mimalef70/goomni/src/domains"
)

func TestFailedDownloadReportsReasonWithoutFileDetails(t *testing.T) {
	data, _ := json.Marshal(mediaReference{Account: "42", Kind: "photo", ID: 987654, Hash: 5, Reference: []byte("private"), Thumb: "x"})
	media := domains.ProviderMedia{Provider: domains.ProviderEitaa, Version: 1, Data: data, FileID: "987654", Size: 4, Name: "private.jpg", ContentType: "image/jpeg"}
	for name, tt := range map[string]struct {
		reply  object
		reason string
	}{
		"rejected":  {object{"_": "eitta_error", "code": 400, "text": "FILE_REFERENCE_987654_EXPIRED"}, "PROVIDER_REJECTED:code_400:FILE_REFERENCE_N_EXPIRED"},
		"free text": {object{"_": "eitta_error", "code": 400, "text": "private words"}, "PROVIDER_REJECTED:code_400"},
		"too long":  {object{"_": "upload.file", "type": object{"_": "storage.fileJpeg"}, "mtime": 1, "bytes": []byte("12345")}, "PROVIDER_PROTOCOL_ERROR:file_size"},
		"delivered": {object{"_": "upload.file", "type": object{"_": "storage.fileJpeg"}, "mtime": 1, "bytes": []byte("1234")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := nativeFixture(t, func(string, object) (object, int) { return tt.reply, 200 })
			c.session.Token, c.session.UserID = "synthetic", "42"
			reports := make(chan RecoveryReport, 2)
			c.cfg.OnRecovery = func(r RecoveryReport) { reports <- r }
			reader, err := c.Download(context.Background(), media)
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.ReadAll(reader)
			_ = reader.Close()
			if (err == nil) != (tt.reason == "") {
				t.Fatalf("read error=%v", err)
			}
			if tt.reason == "" {
				if len(reports) != 0 {
					t.Fatalf("successful download reported %+v", <-reports)
				}
				return
			}
			if r := <-reports; len(reports) != 0 || r.Stage != "upload.getFile" || r.Action != "download_failed" || r.Reason != tt.reason {
				t.Fatalf("report=%+v", r)
			}
		})
	}
}

func TestAbandonedDownloadIsNotReported(t *testing.T) {
	c, _ := nativeFixture(t, func(string, object) (object, int) { return nil, 500 })
	c.cfg.OnRecovery = func(r RecoveryReport) { t.Fatalf("reported %+v", r) }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.reportDownloadFailure(ctx, io.ErrClosedPipe)
}
