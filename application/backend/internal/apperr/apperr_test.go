package apperr

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/reqctx"
)

// An undeclared Kind must fall through to 500.
func TestKindStatus(t *testing.T) {
	tests := []struct {
		name string
		kind Kind
		want int
	}{
		{"Internal", Internal, http.StatusInternalServerError},
		{"NotFound", NotFound, http.StatusNotFound},
		{"Invalid", Invalid, http.StatusBadRequest},
		{"Conflict", Conflict, http.StatusConflict},
		{"Unauthorized", Unauthorized, http.StatusUnauthorized},
		{"Unavailable", Unavailable, http.StatusServiceUnavailable},
		{"UnsupportedMediaType", UnsupportedMediaType, http.StatusUnsupportedMediaType},
		{"unknown kind falls through to default", Kind(99), http.StatusInternalServerError},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.kind.Status(); got != test.want {
				t.Fatalf("Kind(%d).Status() = %d, want %d", test.kind, got, test.want)
			}
		})
	}
}

func TestErrorMessageAndUnwrap(t *testing.T) {
	bare := E(NotFound, "thing not found", nil)
	if got := bare.Error(); got != "thing not found" {
		t.Fatalf("Error() with nil cause = %q, want %q", got, "thing not found")
	}
	if got := bare.Unwrap(); got != nil {
		t.Fatalf("Unwrap() with nil cause = %v, want nil", got)
	}

	cause := errors.New("pq: connection refused")
	wrapped := E(Conflict, "could not save", cause)
	if got, want := wrapped.Error(), "could not save: pq: connection refused"; got != want {
		t.Fatalf("Error() with cause = %q, want %q", got, want)
	}
	if !errors.Is(wrapped, cause) {
		t.Fatal("errors.Is(wrapped, cause) = false, want true -- Unwrap must expose the cause")
	}
}

func TestWrapMapsEachKindToItsStatus(t *testing.T) {
	tests := []struct {
		kind Kind
		want int
	}{
		{Internal, http.StatusInternalServerError},
		{NotFound, http.StatusNotFound},
		{Invalid, http.StatusBadRequest},
		{Conflict, http.StatusConflict},
		{Unauthorized, http.StatusUnauthorized},
		{Unavailable, http.StatusServiceUnavailable},
		{UnsupportedMediaType, http.StatusUnsupportedMediaType},
	}
	for _, test := range tests {
		t.Run(http.StatusText(test.want), func(t *testing.T) {
			handler := Wrap(func(http.ResponseWriter, *http.Request) error {
				return E(test.kind, "public message", errors.New("internal cause"))
			})
			rec := httptest.NewRecorder()
			handler(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if rec.Code != test.want {
				t.Fatalf("status = %d, want %d", rec.Code, test.want)
			}
		})
	}
}

func TestWrapNeverLeaksTheInternalCause(t *testing.T) {
	const secret = "pq: password authentication failed for user \"fiatless_admin\" dsn=super-secret-connection-string"
	handler := Wrap(func(http.ResponseWriter, *http.Request) error {
		return E(Internal, "could not complete the request", errors.New(secret))
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(reqctx.WithRequestID(req.Context(), "req-abc-123"))
	rec := httptest.NewRecorder()
	handler(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	body := rec.Body.String()
	if strings.Contains(body, secret) || strings.Contains(body, "super-secret-connection-string") {
		t.Fatalf("response body leaked the internal cause: %s", body)
	}

	if body != `{"error":{"code":"internal_error","message":"could not complete the request"},"request_id":"req-abc-123"}` {
		t.Fatalf("body = %s, want the envelope with the Public message and the request id", body)
	}
}

// Each kind answers the envelope with the code the specs' ErrorCode names for it.
func TestWrapAnswersEachKindWithItsCode(t *testing.T) {
	for kind, code := range map[Kind]string{
		Internal: "internal_error", NotFound: "resource_not_found", Invalid: "invalid_request",
		Conflict: "resource_conflict", Unauthorized: "authentication_required", Unavailable: "service_unavailable",
		UnsupportedMediaType: "unsupported_media_type",
	} {
		rec := httptest.NewRecorder()
		Wrap(func(http.ResponseWriter, *http.Request) error { return E(kind, "said", nil) })(rec,
			httptest.NewRequest(http.MethodGet, "/", nil))
		var decoded Envelope
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil || decoded.Error.Code != code ||
			decoded.Error.Message != "said" || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("kind %d answered %s, want code %s", kind, rec.Body.String(), code)
		}
		if challenge := rec.Header().Get("WWW-Authenticate"); (kind == Unauthorized) != (challenge != "") {
			t.Errorf("kind %d: WWW-Authenticate %q", kind, challenge)
		}
	}
}

func TestWrapDefaultsPlainErrorsToInternalWithoutLeaking(t *testing.T) {
	handler := Wrap(func(http.ResponseWriter, *http.Request) error {
		return errors.New("open /etc/fiatless/secrets.yaml: permission denied")
	})
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	body := rec.Body.String()
	if strings.Contains(body, "secrets.yaml") || strings.Contains(body, "permission denied") {
		t.Fatalf("response body leaked a plain (non-apperr) error: %s", body)
	}
	if !strings.Contains(body, "internal error") {
		t.Fatalf("response body = %s, want the generic \"internal error\" message", body)
	}
}

func TestWrapDoesNothingOnNilError(t *testing.T) {
	handler := Wrap(func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("teapot"))
		return nil
	})
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusTeapot {
		t.Fatalf("status = %d, want %d (nil error must not touch the response)", rec.Code, http.StatusTeapot)
	}
	if rec.Body.String() != "teapot" {
		t.Fatalf("body = %q, want %q", rec.Body.String(), "teapot")
	}
}

func TestWrapDoesNotDoubleRespondAfterHeadersSent(t *testing.T) {
	handler := Wrap(func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		return E(Internal, "should never reach the client", errors.New("stream broke"))
	})
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (the header was already sent)", rec.Code, http.StatusOK)
	}
	if rec.Body.String() != "partial" {
		t.Fatalf("body = %q, want %q (no second response should have been appended)", rec.Body.String(), "partial")
	}
}
