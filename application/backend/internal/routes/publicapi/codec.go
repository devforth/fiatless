package publicapi

import (
	"bytes"
	"crypto/hmac"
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

	"fiatless/internal/apiauth"
	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
)

const (
	maximumRequestBodyBytes = 1 << 20
	defaultPageLimit        = 50
	maximumPageLimit        = 100
	idempotencyTTL          = 24 * time.Hour
	cursorVersion           = 1
	maximumCursorBytes      = 512
)

type cursorDocument struct {
	Version   int    `json:"v"`
	KeyID     string `json:"kid"`
	CreatedAt string `json:"created_at"`
	ID        string `json:"id"`
	ExpiresAt string `json:"exp"`
	Scope     string `json:"scope"`
}

type cursorCodec struct {
	keyID string
	key   [sha256.Size]byte
	ttl   time.Duration
}

func (cursorCodec) String() string   { return "publicapi.cursorCodec{redacted}" }
func (cursorCodec) GoString() string { return "publicapi.cursorCodec{redacted}" }

type pageRequest struct {
	Cursor *repositories.PageCursor
	Limit  int
}

type pageEnvelope[T any] struct {
	Data []T                `json:"data"`
	Page cursorPageResponse `json:"page"`
}

type cursorPageResponse struct {
	NextCursor *string `json:"next_cursor"`
	HasMore    bool    `json:"has_more"`
}

var errInvalidCursor = errors.New("invalid cursor")

func newCursorCodec(configuration config.APICursorConfig) (cursorCodec, error) {
	if err := configuration.Validate(); err != nil {
		return cursorCodec{}, err
	}
	decoded, _ := base64.RawURLEncoding.Strict().DecodeString(configuration.HMACKey)
	codec := cursorCodec{keyID: configuration.KeyID, ttl: configuration.TTL}
	copy(codec.key[:], decoded)
	return codec, nil
}

func principalFromRequest(r *http.Request) (apiauth.Principal, error) {
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok || principal.ProjectID() == uuid.Nil || principal.KeyID() == "" {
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

func parsePage(
	values map[string][]string,
	codec cursorCodec,
	scope [sha256.Size]byte,
	now time.Time,
) (pageRequest, error) {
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
		cursor, err := decodePageCursor(codec, raw, scope, now)
		if err != nil {
			return pageRequest{}, apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid cursor", err)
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

func cursorRequestScope(
	projectID uuid.UUID,
	endpoint string,
	values map[string][]string,
) [sha256.Size]byte {
	filters := make(url.Values, len(values))
	for key, entries := range values {
		if key == "cursor" || key == "limit" {
			continue
		}
		filters[key] = append([]string(nil), entries...)
	}

	hasher := sha256.New()
	_, _ = hasher.Write(projectID[:])
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(endpoint))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(filters.Encode()))
	var scope [sha256.Size]byte
	copy(scope[:], hasher.Sum(nil))
	return scope
}

func encodePageCursor(
	codec cursorCodec,
	cursor repositories.PageCursor,
	scope [sha256.Size]byte,
	now time.Time,
) (string, error) {
	if cursor.ID == uuid.Nil || cursor.CreatedAt.IsZero() || now.IsZero() {
		return "", errors.New("cannot encode empty cursor")
	}
	document, err := json.Marshal(cursorDocument{
		Version:   cursorVersion,
		KeyID:     codec.keyID,
		CreatedAt: cursor.CreatedAt.UTC().Format(time.RFC3339Nano),
		ID:        cursor.ID.String(),
		ExpiresAt: now.UTC().Add(codec.ttl).Format(time.RFC3339Nano),
		Scope:     base64.RawURLEncoding.EncodeToString(scope[:]),
	})
	if err != nil {
		return "", fmt.Errorf("encode cursor: %w", err)
	}
	mac := hmac.New(sha256.New, codec.key[:])
	_, _ = mac.Write(document)
	encoded := base64.RawURLEncoding.EncodeToString(document) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if len(encoded) > maximumCursorBytes {
		return "", errors.New("encoded cursor is too long")
	}
	return encoded, nil
}

func decodePageCursor(
	codec cursorCodec,
	encoded string,
	scope [sha256.Size]byte,
	now time.Time,
) (repositories.PageCursor, error) {
	if encoded == "" || len(encoded) > maximumCursorBytes {
		return repositories.PageCursor{}, errInvalidCursor
	}
	documentPart, signaturePart, ok := strings.Cut(encoded, ".")
	if !ok || documentPart == "" || signaturePart == "" || strings.Contains(signaturePart, ".") {
		return repositories.PageCursor{}, errInvalidCursor
	}
	documentBytes, err := base64.RawURLEncoding.Strict().DecodeString(documentPart)
	if err != nil {
		return repositories.PageCursor{}, errInvalidCursor
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(signaturePart)
	if err != nil || len(signature) != sha256.Size {
		return repositories.PageCursor{}, errInvalidCursor
	}
	mac := hmac.New(sha256.New, codec.key[:])
	_, _ = mac.Write(documentBytes)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return repositories.PageCursor{}, errInvalidCursor
	}

	decoder := json.NewDecoder(bytes.NewReader(documentBytes))
	decoder.DisallowUnknownFields()
	var document cursorDocument
	if err := decoder.Decode(&document); err != nil {
		return repositories.PageCursor{}, errInvalidCursor
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return repositories.PageCursor{}, errInvalidCursor
	}
	if document.Version != cursorVersion || document.KeyID != codec.keyID {
		return repositories.PageCursor{}, errInvalidCursor
	}
	encodedScope, err := base64.RawURLEncoding.Strict().DecodeString(document.Scope)
	if err != nil || len(encodedScope) != sha256.Size || !hmac.Equal(encodedScope, scope[:]) {
		return repositories.PageCursor{}, errInvalidCursor
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, document.ExpiresAt)
	if err != nil || !now.UTC().Before(expiresAt.UTC()) {
		return repositories.PageCursor{}, errInvalidCursor
	}
	createdAt, err := time.Parse(time.RFC3339Nano, document.CreatedAt)
	if err != nil {
		return repositories.PageCursor{}, errInvalidCursor
	}
	id, err := uuid.Parse(document.ID)
	if err != nil || id == uuid.Nil {
		return repositories.PageCursor{}, errInvalidCursor
	}
	return repositories.PageCursor{CreatedAt: createdAt.UTC(), ID: id}, nil
}

func nextPageCursor(
	codec cursorCodec,
	createdAt time.Time,
	id uuid.UUID,
	scope [sha256.Size]byte,
	now time.Time,
) (*string, error) {
	encoded, err := encodePageCursor(
		codec,
		repositories.PageCursor{CreatedAt: createdAt, ID: id},
		scope,
		now,
	)
	if err != nil {
		return nil, err
	}
	return &encoded, nil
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
	now time.Time,
) (repositories.IdempotencyClaim, error) {
	key, err := idempotencyKey(r)
	if err != nil {
		return repositories.IdempotencyClaim{}, err
	}
	return newIdempotencyClaim(key, operation, requestHash, now), nil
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

func newIdempotencyClaim(key, operation string, requestHash [sha256.Size]byte, now time.Time) repositories.IdempotencyClaim {
	return repositories.IdempotencyClaim{
		Key:         key,
		Operation:   operation,
		RequestHash: requestHash,
		ExpiresAt:   now.UTC().Add(idempotencyTTL),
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
	var command struct {
		ID     uuid.UUID `json:"id"`
		Status string    `json:"status"`
	}
	if err := json.Unmarshal(stored.Body, &command); err != nil ||
		stored.ResourceID == uuid.Nil ||
		command.ID != stored.ResourceID ||
		command.Status != "queued" {
		return errors.New("store returned a non-queued or mismatched durable command response")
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
