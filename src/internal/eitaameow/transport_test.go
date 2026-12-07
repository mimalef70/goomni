package eitaameow

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSharedTransportIsHTTP1Only(t *testing.T) {
	if sharedTransport.ForceAttemptHTTP2 {
		t.Fatal("shared Eitaa transport must not attempt HTTP/2")
	}
	if sharedTransport.TLSNextProto == nil || len(sharedTransport.TLSNextProto) != 0 {
		t.Fatal("shared Eitaa transport must disable ALPN upgrades with an empty TLSNextProto")
	}
	if sharedTransport.MaxConnsPerHost <= 1 || sharedTransport.MaxIdleConnsPerHost <= 1 {
		t.Fatal("shared Eitaa transport must spread load over several connections")
	}
}

func TestSharedTransportNegotiatesHTTP1AgainstHTTP2Server(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	tr := newTransport()
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	defer tr.CloseIdleConnections()
	res, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.ProtoMajor != 1 {
		t.Fatalf("negotiated %s, want HTTP/1.1", res.Proto)
	}
}

func TestNewUsesSharedTransportByDefault(t *testing.T) {
	c, err := New(Config{Endpoint: "https://example.invalid/eitaa/"})
	if err != nil {
		t.Fatal(err)
	}
	if c.http.Transport != sharedTransport {
		t.Fatal("client without HTTPClient must use the shared Eitaa transport")
	}
}

func TestStartupDelayIsBounded(t *testing.T) {
	for _, interval := range []time.Duration{time.Second, 2 * time.Second, time.Minute} {
		window := min(5*interval, 10*time.Second)
		for range 1000 {
			if d := startupDelay(interval); d < 0 || d >= window {
				t.Fatalf("startupDelay(%s) = %s, want [0, %s)", interval, d, window)
			}
		}
	}
}
