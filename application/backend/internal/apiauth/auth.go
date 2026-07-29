// Package apiauth provides the bootstrap API-key verifier used at the HTTP
// boundary. Only SHA-256 digests are configured in the Go service; plaintext
// credentials stay with callers and are never stored or logged by this package.
package apiauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/google/uuid"
)

// Scope is one explicitly granted API capability. Phase 0 intentionally has
// no wildcard or scope implication: every powerful capability must be listed.
type Scope string

const (
	ScopeLedgerRead       Scope = "ledger:read"
	ScopeWalletsWrite     Scope = "wallets:write"
	ScopeWithdrawalsWrite Scope = "withdrawals:write"
	ScopeWebhooksManage   Scope = "webhooks:manage"
	ScopeAdminSweep       Scope = "admin:sweep"
	ScopeAdminChains      Scope = "admin:chains"
	ScopeAdminMetrics     Scope = "admin:metrics"
)

var knownScopes = map[Scope]struct{}{
	ScopeLedgerRead:       {},
	ScopeWalletsWrite:     {},
	ScopeWithdrawalsWrite: {},
	ScopeWebhooksManage:   {},
	ScopeAdminSweep:       {},
	ScopeAdminChains:      {},
	ScopeAdminMetrics:     {},
}

// KeyConfig is one configured bootstrap key. SHA256 must be the lowercase or
// uppercase hexadecimal SHA-256 digest of the plaintext Bearer credential.
type KeyConfig struct {
	ID        string  `json:"id"`
	ProjectID string  `json:"project_id"`
	SHA256    string  `json:"sha256"`
	Scopes    []Scope `json:"scopes"`
}

type verifiedKey struct {
	id        string
	projectID uuid.UUID
	digest    [sha256.Size]byte
	scopes    map[Scope]struct{}
}

// Verifier authenticates a presented plaintext credential against configured
// digests. It is immutable and safe for concurrent use.
type Verifier struct {
	keys []verifiedKey
}

// Principal is the non-secret identity placed in request context after a key
// has authenticated successfully.
type Principal struct {
	keyID     string
	projectID uuid.UUID
	scopes    map[Scope]struct{}
	// Inbound ceilings carried with the identity so the limiter has one code
	// path: a durable key supplies its own, a bootstrap key the package
	// defaults. Zero means "unlimited" and is only produced by the zero
	// Principal, which never authenticates.
	keyLimit     int
	projectLimit int
}

// RateLimits returns the per-key and per-project inbound request ceilings that
// apply to this credential, in requests per minute.
func (p Principal) RateLimits() (perKey, perProject int) {
	return p.keyLimit, p.projectLimit
}

// KeyID returns the configured, non-secret identifier for the credential.
func (p Principal) KeyID() string { return p.keyID }

// ProjectID returns the tenant bound to the credential configuration. Callers
// must scope every canonical query and mutation with this value, never a
// project identifier supplied by an HTTP request.
func (p Principal) ProjectID() uuid.UUID { return p.projectID }

// HasAll reports whether the principal has every required scope.
func (p Principal) HasAll(required ...Scope) bool {
	for _, scope := range required {
		if _, ok := p.scopes[scope]; !ok {
			return false
		}
	}
	return true
}

// Scopes returns a stable, defensive copy suitable for auditing.
func (p Principal) Scopes() []Scope {
	scopes := make([]Scope, 0, len(p.scopes))
	for scope := range p.scopes {
		scopes = append(scopes, scope)
	}
	sort.Slice(scopes, func(i, j int) bool { return scopes[i] < scopes[j] })
	return scopes
}

// NewVerifier parses and validates the complete API_AUTH_KEYS_JSON value.
func NewVerifier(raw string) (*Verifier, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("API auth key set is required")
	}

	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var configs []KeyConfig
	if err := dec.Decode(&configs); err != nil {
		return nil, fmt.Errorf("decode API auth key set: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return nil, err
	}
	if len(configs) == 0 {
		return nil, errors.New("API auth key set must contain at least one key")
	}

	keys := make([]verifiedKey, 0, len(configs))
	seenIDs := make(map[string]struct{}, len(configs))
	seenDigests := make(map[[sha256.Size]byte]struct{}, len(configs))
	for i, cfg := range configs {
		key, err := validateKeyConfig(cfg)
		if err != nil {
			return nil, fmt.Errorf("API auth key %d: %w", i, err)
		}
		if _, exists := seenIDs[key.id]; exists {
			return nil, fmt.Errorf("API auth key %d: duplicate id %q", i, key.id)
		}
		if _, exists := seenDigests[key.digest]; exists {
			return nil, fmt.Errorf("API auth key %d: duplicate SHA-256 digest", i)
		}
		seenIDs[key.id] = struct{}{}
		seenDigests[key.digest] = struct{}{}
		keys = append(keys, key)
	}

	return &Verifier{keys: keys}, nil
}

func ensureJSONEOF(dec *json.Decoder) error {
	var extra any
	err := dec.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("decode API auth key set: %w", err)
	}
	return errors.New("decode API auth key set: unexpected trailing JSON value")
}

func validateKeyConfig(cfg KeyConfig) (verifiedKey, error) {
	id := strings.TrimSpace(cfg.ID)
	if id == "" {
		return verifiedKey{}, errors.New("id is required")
	}
	if id != cfg.ID {
		return verifiedKey{}, errors.New("id must not have surrounding whitespace")
	}
	if len(id) > 128 {
		return verifiedKey{}, errors.New("id must be at most 128 bytes")
	}
	projectID, err := uuid.Parse(cfg.ProjectID)
	if err != nil || projectID == uuid.Nil {
		return verifiedKey{}, errors.New("project_id must be a non-zero UUID")
	}

	digestBytes, err := hex.DecodeString(cfg.SHA256)
	if err != nil || len(digestBytes) != sha256.Size {
		return verifiedKey{}, errors.New("sha256 must be exactly 64 hexadecimal characters")
	}
	var digest [sha256.Size]byte
	copy(digest[:], digestBytes)

	if len(cfg.Scopes) == 0 {
		return verifiedKey{}, errors.New("at least one scope is required")
	}
	scopes := make(map[Scope]struct{}, len(cfg.Scopes))
	for _, scope := range cfg.Scopes {
		if _, known := knownScopes[scope]; !known {
			return verifiedKey{}, fmt.Errorf("unknown scope %q", scope)
		}
		if _, duplicate := scopes[scope]; duplicate {
			return verifiedKey{}, fmt.Errorf("duplicate scope %q", scope)
		}
		scopes[scope] = struct{}{}
	}

	return verifiedKey{id: id, projectID: projectID, digest: digest, scopes: scopes}, nil
}

// Authenticate hashes secret once, compares it to every configured digest in
// constant time, and returns only non-secret identity data. Duplicate digests
// are rejected during construction, so at most one key can match.
func (v *Verifier) Authenticate(secret string) (Principal, bool) {
	if v == nil || secret == "" {
		return Principal{}, false
	}
	digest := sha256.Sum256([]byte(secret))

	var matched *verifiedKey
	for i := range v.keys {
		if subtle.ConstantTimeCompare(digest[:], v.keys[i].digest[:]) == 1 {
			matched = &v.keys[i]
		}
	}
	if matched == nil {
		return Principal{}, false
	}

	scopes := make(map[Scope]struct{}, len(matched.scopes))
	for scope := range matched.scopes {
		scopes[scope] = struct{}{}
	}
	return Principal{keyID: matched.id, projectID: matched.projectID, scopes: scopes}, true
}

type principalContextKey struct{}

// WithPrincipal attaches authenticated, non-secret API identity to ctx.
func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

// PrincipalFromContext returns the authenticated API identity, if present.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(Principal)
	return principal, ok
}
