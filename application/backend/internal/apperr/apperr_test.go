package apperr

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fiatless/internal/reqctx"

	"github.com/ggicci/httpin/core"
)

// TestKindStatus asserts every Kind maps to its intended HTTP status, and that
// a Kind value outside the five declared constants falls through to the
// default (500) rather than, say, panicking or returning 0.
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

// TestErrorMessageAndUnwrap covers Error's two branches (cause nil vs set)
// and that Unwrap exposes the cause for errors.Is/errors.As chains -- the
// mechanism Wrap and every caller of E rely on.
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

// TestWrapMapsEachKindToItsStatus drives Wrap end-to-end (real
// httptest.ResponseRecorder, real handler) for every Kind, so the assertion
// covers the whole path Status() feeds into, not just the method in
// isolation.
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

// TestWrapNeverLeaksTheInternalCause is the leak test: HandleHTTPInError's and
// Wrap's whole reason to exist is that Public reaches the client and err does
// not. A body that happened to contain the cause text would defeat that
// design even though the status code and top-level shape looked correct.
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

	var decoded struct {
		Error     string `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode response body: %v (body=%s)", err, body)
	}
	if decoded.Error != "could not complete the request" {
		t.Fatalf("error field = %q, want the Public message", decoded.Error)
	}
	if decoded.RequestID != "req-abc-123" {
		t.Fatalf("request_id field = %q, want %q", decoded.RequestID, "req-abc-123")
	}
}

// TestWrapDefaultsPlainErrorsToInternalWithoutLeaking covers the errors.As
// miss: a handler returning an ordinary error (not one built with E) must
// still get a safe, generic public message -- not the raw error text, which
// callers throughout the codebase often build from %w-wrapped SQL errors,
// file paths, or other internals.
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

// TestWrapDoesNothingOnNilError proves a successful handler's own response is
// untouched -- Wrap must not write anything when there is no error to report.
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

// TestWrapDoesNotDoubleRespondAfterHeadersSent covers the statusWriter guard:
// a handler that starts a successful response and only then hits a failure
// (e.g. a write error partway through streaming a body) must not have Wrap
// attempt a second WriteHeader/body underneath it -- that would either panic
// against a real http.ResponseWriter or silently corrupt the response.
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

// TestHandleHTTPInErrorSurfacesFieldNameNotCause exercises the one case
// HandleHTTPInError treats as safe to surface (the field name) and confirms
// the underlying parser detail -- which can contain the raw input value or
// internal type information -- never reaches the body alongside it.
func TestHandleHTTPInErrorSurfacesFieldNameNotCause(t *testing.T) {
	fieldErr := &core.InvalidFieldError{
		Field:        "amount",
		ErrorMessage: "strconv.ParseInt: parsing \"not-a-number\": invalid syntax (raw input leaked here)",
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(reqctx.WithRequestID(req.Context(), "req-field-1"))
	rec := httptest.NewRecorder()

	HandleHTTPInError(rec, req, fieldErr)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	body := rec.Body.String()
	if strings.Contains(body, "raw input leaked here") || strings.Contains(body, "strconv.ParseInt") {
		t.Fatalf("response body leaked the parser's internal error: %s", body)
	}
	var decoded struct {
		Error     string `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode response body: %v (body=%s)", err, body)
	}
	if decoded.Error != "invalid request field: amount" {
		t.Fatalf("error field = %q, want %q", decoded.Error, "invalid request field: amount")
	}
	if decoded.RequestID != "req-field-1" {
		t.Fatalf("request_id field = %q, want %q", decoded.RequestID, "req-field-1")
	}
}

// TestHandleHTTPInErrorGenericWhenNoFieldName covers both misses in the type
// switch: a decode failure that is not an *core.InvalidFieldError at all, and
// one whose Field is empty (httpin can construct these without a resolved
// field). Both must fall back to the generic message rather than surfacing
// whatever the error happened to stringify to.
func TestHandleHTTPInErrorGenericWhenNoFieldName(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{"not an InvalidFieldError", errors.New("malformed JSON body: unexpected token")},
		{"InvalidFieldError with no field resolved", &core.InvalidFieldError{ErrorMessage: "some internal detail"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			HandleHTTPInError(rec, httptest.NewRequest(http.MethodGet, "/", nil), test.err)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
			}
			body := rec.Body.String()
			if strings.Contains(body, "internal detail") || strings.Contains(body, "unexpected token") {
				t.Fatalf("response body leaked the underlying error: %s", body)
			}
			var decoded struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("decode response body: %v (body=%s)", err, body)
			}
			if decoded.Error != "invalid request" {
				t.Fatalf("error field = %q, want %q", decoded.Error, "invalid request")
			}
		})
	}
}
