package httpclient

import (
	"net/http"
	"time"
)

// net/http's default is 10 MiB a response whatever the body's limit; no node, explorer or webhook endpoint needs more.
const MaxResponseHeaderBytes = 64 << 10

// Every outbound client dials through this: an HTTP/2 connection silent for 15 s is pinged and dropped 10 s unanswered.
// A gzip answer is inflated here, before any body limit, so every limit counts inflated bytes.
func NewTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second}
	transport.MaxResponseHeaderBytes = MaxResponseHeaderBytes
	return transport
}

// Shared by every client that brings no transport of its own.
var DefaultTransport http.RoundTripper = NewTransport()
