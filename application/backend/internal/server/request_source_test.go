package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/routes"
)

// TABLE-AUDIT: every request carries what its audit rows record of it; the address is the peer's, never a header's.
func TestEveryRequestCarriesItsAuditSource(t *testing.T) {
	var source [3]any
	router := routes.NewRouter(requestID)
	router.HandleFunc("GET /probe", func(w http.ResponseWriter, r *http.Request) {
		source[0], source[1], source[2] = reqctx.AuditSource(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})
	probe := func(remoteAddr, userAgent string) {
		request := httptest.NewRequest(http.MethodGet, "/probe", nil)
		request.RemoteAddr = remoteAddr
		request.Header.Set("X-Request-ID", "console-request-7")
		request.Header.Set("X-Forwarded-For", "203.0.113.9")
		request.Header.Set("User-Agent", userAgent)
		router.ServeHTTP(httptest.NewRecorder(), request)
	}

	probe("198.51.100.7:5555", "fiatless-console/1.0")
	if source != [3]any{"console-request-7", "198.51.100.7", "fiatless-console/1.0"} {
		t.Fatalf("source = %v, want the request id, the peer and the user agent", source)
	}
	probe("[::ffff:198.51.100.8]:5555", "")
	if source != [3]any{"console-request-7", "198.51.100.8", nil} {
		t.Fatalf("source = %v, want the mapped peer and no user agent", source)
	}
	// inet would refuse what is not an address, and text what is not UTF-8: either would fail the door's audit row.
	probe("pipe", strings.Repeat("é", 400)+"\xff")
	if source[1] != nil || source[2] != strings.Repeat("é", 256) {
		t.Fatalf("source = %v, want no address and the agent cut whole at 512 bytes", source)
	}
	if requestID, address, agent := reqctx.AuditSource(t.Context()); requestID != nil || address != nil || agent != nil {
		t.Fatalf("outside a request the source is %v %v %v, want none", requestID, address, agent)
	}
}
