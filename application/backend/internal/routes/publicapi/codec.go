package publicapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/jsonresponse"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"

	"github.com/google/uuid"
)

const (
	maximumRequestBodyBytes = 1 << 20
	defaultPageLimit        = 50
	maximumPageLimit        = 100
	// A position encodes to 88 bytes; reject anything longer before decoding.
	maximumCursorBytes = 128
)

type pageRequest struct {
	Cursor *repositories.PageCursor
	Limit  int
}

// A null next_cursor is the last page.
type pageEnvelope[T any] struct {
	Data       []T     `json:"data"`
	NextCursor *string `json:"next_cursor"`
}

var errInvalidCursor = errors.New("invalid cursor")

// Unsigned on purpose: a forged position only moves the caller around data it may already read.
func encodePageCursor(position repositories.PageCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(
		position.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + position.ID.String()))
}

func decodePageCursor(encoded string) (repositories.PageCursor, error) {
	if encoded == "" || len(encoded) > maximumCursorBytes {
		return repositories.PageCursor{}, errInvalidCursor
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return repositories.PageCursor{}, errInvalidCursor
	}
	timestamp, identifier, ok := strings.Cut(string(raw), "|")
	if !ok {
		return repositories.PageCursor{}, errInvalidCursor
	}
	createdAt, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return repositories.PageCursor{}, errInvalidCursor
	}
	id, err := uuid.Parse(identifier)
	if err != nil || id == uuid.Nil {
		return repositories.PageCursor{}, errInvalidCursor
	}
	return repositories.PageCursor{CreatedAt: createdAt.UTC(), ID: id}, nil
}

func principalFromRequest(r *http.Request) (apiauth.Principal, error) {
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok || principal.KeyID() == "" {
		return apiauth.Principal{}, apiError(
			http.StatusUnauthorized,
			errorCodeUnauthorized,
			"unauthorized",
			nil,
		)
	}
	return principal, nil
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, destination any) error {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return apiError(
			http.StatusUnsupportedMediaType,
			errorCodeUnsupportedMediaType,
			"Content-Type must be application/json",
			err,
		)
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maximumRequestBodyBytes))
	if err != nil {
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		// A member of the wrong JSON type is named, such as an amount sent as a number.
		var mistyped *json.UnmarshalTypeError
		if errors.As(err, &mistyped) && mistyped.Field != "" {
			return invalidField(mistyped.Field, err)
		}
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("unexpected trailing JSON value")
		}
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body", err)
	}
	if err := routes.RefuseAmbiguousMembers(body, destination); err != nil {
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body", err)
	}
	return nil
}

func parsePage(values map[string][]string) (pageRequest, error) {
	page := pageRequest{Limit: defaultPageLimit}
	if raw, ok := singleQueryValue(values, "limit"); ok {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > maximumPageLimit {
			return pageRequest{}, fieldError("limit", fmt.Sprintf("limit must be between 1 and %d", maximumPageLimit), err)
		}
		page.Limit = limit
	}
	if raw, ok := singleQueryValue(values, "cursor"); ok {
		cursor, err := decodePageCursor(raw)
		if err != nil {
			return pageRequest{}, fieldError("cursor", "invalid cursor", err)
		}
		page.Cursor = &cursor
	}
	return page, nil
}

// Not r.URL.Query(): it drops a malformed pair, and with it a filter the caller sent.
func queryValues(r *http.Request) (url.Values, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid query string", err)
	}
	return values, nil
}

func validateQuery(values map[string][]string, allowed ...string) error {
	allowedSet := make(map[string]struct{}, len(allowed)+2)
	allowedSet["cursor"] = struct{}{}
	allowedSet["limit"] = struct{}{}
	for _, key := range allowed {
		allowedSet[key] = struct{}{}
	}
	for key, entries := range values {
		if _, ok := allowedSet[key]; !ok {
			// The caller's own text: cut, and escaped where a reader could not see it.
			quoted := fmt.Sprintf("%.100q", key)
			return fieldError(quoted[1:len(quoted)-1], "unsupported query parameter: "+quoted, nil)
		}
		if len(entries) != 1 || entries[0] == "" {
			return fieldError(key, "query parameter must have one non-empty value: "+key, nil)
		}
	}
	return nil
}

func singleQueryValue(values map[string][]string, key string) (string, bool) {
	entries, ok := values[key]
	if !ok || len(entries) != 1 {
		return "", false
	}
	return entries[0], true
}

func canonicalRequestHash(request any) ([sha256.Size]byte, error) {
	encoded, err := json.Marshal(request)
	if err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("encode canonical request: %w", err)
	}
	return sha256.Sum256(encoded), nil
}

// No persistence: a bad key never reaches the database.
func idempotencyKey(r *http.Request) (string, error) {
	values := r.Header.Values("Idempotency-Key")
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return "", apiError(
			http.StatusBadRequest,
			errorCodeIdempotencyRequired,
			"Idempotency-Key header is empty or sent twice",
			nil,
		)
	}
	key := values[0]
	if key != strings.TrimSpace(key) || len(key) > 255 || !utf8.ValidString(key) {
		return "", fieldError("Idempotency-Key", "Idempotency-Key must be a valid non-empty value of at most 255 bytes", nil)
	}
	for _, character := range key {
		if character < 0x21 || character > 0x7e {
			return "", fieldError("Idempotency-Key", "Idempotency-Key contains unsupported characters", nil)
		}
	}
	return key, nil
}

// "" without the header; one sent is checked as a required one is.
func optionalIdempotencyKey(r *http.Request) (string, error) {
	if len(r.Header.Values("Idempotency-Key")) == 0 {
		return "", nil
	}
	return idempotencyKey(r)
}

func newIdempotencyClaim(key, operation string, requestHash [sha256.Size]byte) repositories.IdempotencyClaim {
	return repositories.IdempotencyClaim{
		Key:         key,
		Operation:   operation,
		RequestHash: requestHash,
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) error {
	if err := jsonresponse.RespondWithJSON(w, status, payload); err != nil {
		return fmt.Errorf("write public API response: %w", err)
	}
	return nil
}

// 201 for a wallet answered with its address, 200 for one its network's external_id already named, 202 for a payout
// queued to be sent.
func writeStoredCommand(w http.ResponseWriter, stored repositories.StoredCommandResponse) error {
	if (stored.StatusCode != http.StatusCreated && stored.StatusCode != http.StatusAccepted &&
		stored.StatusCode != http.StatusOK) || !json.Valid(stored.Body) {
		return errors.New("store returned an invalid durable command response")
	}
	for key, value := range stored.Headers {
		switch http.CanonicalHeaderKey(key) {
		case "Content-Type", "Location", "Cache-Control":
			w.Header().Set(key, value)
		}
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	if stored.Replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	w.WriteHeader(stored.StatusCode)
	if _, err := w.Write(stored.Body); err != nil {
		return fmt.Errorf("write stored durable command response: %w", err)
	}
	return nil
}
