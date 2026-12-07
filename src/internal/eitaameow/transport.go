package eitaameow

import (
	"crypto/tls"
	"net"
	"net/http"
	"time"
)

// sharedTransport is used by every Eitaa client in the process that is not
// given its own HTTPClient. It deliberately speaks HTTP/1.1 only.
//
// With HTTP/2 every account in the process multiplexes onto one TCP connection
// per Eitaa host. Eitaa has been observed to silently drop such a busy
// connection (no ACK, no RST) while fresh connections from the same address
// keep working. Go's default HTTP/2 transport sends no health pings, so the
// dead connection is kept until the kernel gives up (about 15 minutes with
// tcp_retries2=15) and every RPC of every account times out meanwhile.
//
// Over HTTP/1.1 each in-flight request owns its connection: a client timeout
// closes that connection, the next request dials a new one, and load is spread
// over several connections instead of one.
var sharedTransport = newTransport()

const (
	maxConnsPerHost     = 32
	maxIdleConnsPerHost = 16
)

func newTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
		TLSHandshakeTimeout:   10 * time.Second,
		MaxIdleConns:          maxIdleConnsPerHost * 4,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		MaxConnsPerHost:       maxConnsPerHost,
		IdleConnTimeout:       60 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}
