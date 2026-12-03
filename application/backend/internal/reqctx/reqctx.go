// Package reqctx is separate so middleware and apperr share the request ID without an import cycle.
package reqctx

import (
	"context"
	"net"
	"strings"
	"unicode/utf8"
)

type ctxKey struct{}

type clientKey struct{}

type client struct{ ip, userAgent string }

// What an audit row keeps of a caller's user agent; a header can carry kilobytes.
const maxUserAgent = 512

func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

// WithClient keeps the caller's address (an http.Request's RemoteAddr) and user agent for the audit rows the request
// writes. An address that is not one (inet would refuse it, and the door with it) is kept as none.
func WithClient(ctx context.Context, remoteAddr, userAgent string) context.Context {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := ""
	if parsed := net.ParseIP(host); parsed != nil {
		ip = parsed.String()
	}
	// text holds UTF-8 only; the header's bytes need not be.
	agent := strings.ToValidUTF8(userAgent, "")
	for len(agent) > maxUserAgent {
		_, size := utf8.DecodeLastRuneInString(agent)
		agent = agent[:len(agent)-size]
	}
	return context.WithValue(ctx, clientKey{}, client{ip: ip, userAgent: agent})
}

// AuditSource is what an audit row records of the request that wrote it (audit_events.request_id, source_ip,
// user_agent): each a value, or nil (NULL) outside a request, as in a worker or the CLI.
func AuditSource(ctx context.Context) (requestID, sourceIP, userAgent any) {
	if ctx == nil {
		return nil, nil, nil
	}
	orNil := func(value string) any {
		if value == "" {
			return nil
		}
		return value
	}
	caller, _ := ctx.Value(clientKey{}).(client)
	return orNil(RequestID(ctx)), orNil(caller.ip), orNil(caller.userAgent)
}
