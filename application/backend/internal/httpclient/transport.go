package httpclient

import (
	"net"
	"net/http"
	"time"
)

// net/http's default is 10 MiB a response whatever the body's limit; no node, explorer or webhook endpoint needs more.
const MaxResponseHeaderBytes = 64 << 10

// Every outbound client dials through this: an HTTP/2 connection silent for 15 s is pinged and dropped 10 s unanswered.
// A gzip answer is inflated here, before any body limit, so every limit counts inflated bytes. net/http's
// DefaultTransport settings, built fresh: a clone would take a TLS dialer set on it, which https uses ahead of
// DialContext.
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy:                  http.ProxyFromEnvironment,
		DialContext:            (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           100,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		ExpectContinueTimeout:  1 * time.Second,
		HTTP2:                  &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second},
		MaxResponseHeaderBytes: MaxResponseHeaderBytes,
	}
}

// Shared by every client that brings no transport of its own.
var DefaultTransport http.RoundTripper = NewTransport()
