package httpclient

import (
	"net/http"
	"time"
)

// Every outbound client dials through this: an HTTP/2 connection silent for 15 s is pinged and dropped 10 s unanswered.
func NewTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second}
	return transport
}

// Shared by every client that brings no transport of its own.
var DefaultTransport http.RoundTripper = NewTransport()
