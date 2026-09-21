package publicapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"fiatless/internal/apiauth"
	"fiatless/internal/repositories"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
)

const (
	maximumRequestBodyBytes = 1 << 20
	defaultPageLimit        = 50
	maximumPageLimit        = 100
	// A position is an RFC 3339 Nano timestamp, a separator and a UUID: 66 bytes
	// raw, 88 encoded. The bound rejects a long value before it is decoded.
	maximumCursorBytes = 128
)

type pageRequest struct {
	Cursor *repositories.PageCursor
	Limit  int
}

type pageEnvelope[T any] struct {
	Data []T          `json:"data"`
	Page pageResponse `json:"page"`
}

type pageResponse struct {
	NextCursor *string `json:"next_cursor"`
	HasMore    bool    `json:"has_more"`
}

var errInvalidCursor = errors.New("invalid cursor")

// A cursor is the keyset position of the last row on the page — the created_at
// and id the next query compares against — and nothing else. Both values were
// just handed to the caller in that page, and one install serves one
// integrator, so a forged position can only move a caller around data it is
// already entitled to read. There is nothing here to sign, expire, or key.
func encodePageCursor(position repositories.PageCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(
		position.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + position.ID.String()))
}

func decodePageCursor(encoded string) (repositories.PageCursor, error) {
	if encoded == "" || len(encoded) > maximumCursorBytes {
		return repositories.PageCursor{}, errInvalidCursor
	}
	// Strict() additionally rejects a non-canonical encoding. Nothing here
	// depends on a position having one spelling -- both decode to the same row --
	// so it is the stricter default rather than a guard worth a test.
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

	r.Body = http.MaxBytesReader(w, r.Body, maximumRequestBodyBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("unexpected trailing JSON value")
		}
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid request body", err)
	}
	return nil
}

func parsePage(values map[string][]string) (pageRequest, error) {
	page := pageRequest{Limit: defaultPageLimit}
	if raw, ok := singleQueryValue(values, "limit"); ok {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > maximumPageLimit {
			return pageRequest{}, apiError(
				http.StatusBadRequest,
				errorCodeInvalidRequest,
				fmt.Sprintf("limit must be between 1 and %d", maximumPageLimit),
				err,
			)
		}
		page.Limit = limit
	}
	if raw, ok := singleQueryValue(values, "cursor"); ok {
		cursor, err := decodePageCursor(raw)
		if err != nil {
			return pageRequest{}, apiError(
				http.StatusBadRequest, errorCodeInvalidRequest, "invalid cursor", err)
		}
		page.Cursor = &cursor
	}
	return page, nil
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
			return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "unsupported query parameter: "+key, nil)
		}
		if len(entries) != 1 || entries[0] == "" {
			return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "query parameter must have one non-empty value: "+key, nil)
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

func idempotencyClaim(
	r *http.Request,
	operation string,
	requestHash [sha256.Size]byte,
) (repositories.IdempotencyClaim, error) {
	key, err := idempotencyKey(r)
	if err != nil {
		return repositories.IdempotencyClaim{}, err
	}
	return newIdempotencyClaim(key, operation, requestHash), nil
}

// idempotencyKey validates the header without touching persistence. Withdrawal
// creation calls this before resolving asset metadata so a missing or malformed
// key cannot trigger a database lookup.
func idempotencyKey(r *http.Request) (string, error) {
	values := r.Header.Values("Idempotency-Key")
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return "", apiError(
			http.StatusBadRequest,
			errorCodeIdempotencyRequired,
			"Idempotency-Key header is required",
			nil,
		)
	}
	key := values[0]
	if key != strings.TrimSpace(key) || len(key) > 255 || !utf8.ValidString(key) {
		return "", apiError(
			http.StatusBadRequest,
			errorCodeInvalidRequest,
			"Idempotency-Key must be a valid non-empty value of at most 255 bytes",
			nil,
		)
	}
	for _, character := range key {
		if character < 0x21 || character > 0x7e {
			return "", apiError(
				http.StatusBadRequest,
				errorCodeInvalidRequest,
				"Idempotency-Key contains unsupported characters",
				nil,
			)
		}
	}
	return key, nil
}

func newIdempotencyClaim(key, operation string, requestHash [sha256.Size]byte) repositories.IdempotencyClaim {
	return repositories.IdempotencyClaim{
		Key:         key,
		Operation:   operation,
		RequestHash: requestHash,
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) error {
	if err := utils.RespondWithJSON(w, status, payload); err != nil {
		return fmt.Errorf("write public API response: %w", err)
	}
	return nil
}

func writeStoredCommand(w http.ResponseWriter, stored repositories.StoredCommandResponse) error {
	if stored.StatusCode != http.StatusAccepted || !json.Valid(stored.Body) {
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
	w.WriteHeader(http.StatusAccepted)
	if _, err := w.Write(stored.Body); err != nil {
		return fmt.Errorf("write stored durable command response: %w", err)
	}
	return nil
}
