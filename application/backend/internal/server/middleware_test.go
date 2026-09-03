package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/reqctx"
)

// TestRequestIDBoundsClientChosenIDs pins the bound on a caller-supplied
// X-Request-ID. The value is echoed in the response and stamped on every log
// line for the request, and MaxHeaderBytes alone allows a megabyte of it.
func TestRequestIDBoundsClientChosenIDs(t *testing.T) {
	cases := []struct {
		name     string
		header   string
		honoured bool
	}{
		{"a safe id is honoured", "req-1.2_3", true},
		{"a 5000-byte id is replaced", strings.Repeat("a", 5000), false},
		{"an id with a header break is replaced", "abc\r\nX-Injected: 1", false},
		{"an id with a space is replaced", "abc def", false},
		{"an absent id is generated", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var seen string
			handler := requestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				seen = reqctx.RequestID(r.Context())
			}))
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.header != "" {
				request.Header.Set("X-Request-ID", tc.header)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			echoed := response.Header().Get("X-Request-ID")
			if echoed != seen {
				t.Fatalf("response echoed %q but the request context (and every log line) carried %q", echoed, seen)
			}
			if tc.honoured {
				if echoed != tc.header {
					t.Fatalf("safe id %q was replaced by %q", tc.header, echoed)
				}
				return
			}
			if _, err := uuid.Parse(echoed); err != nil {
				t.Fatalf("expected a generated uuid, got %d bytes starting %q", len(echoed), echoed[:min(len(echoed), 40)])
			}
		})
	}
}
