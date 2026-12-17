// Package apiauth verifies API keys against configured SHA-256 digests; never store or log the plaintext.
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
	"slices"
	"strings"
)

// Scope is one explicitly granted capability; there is no wildcard or implied scope.
type Scope string

const (
	ScopeLedgerRead     Scope = "ledger:read"
	ScopeWalletsWrite   Scope = "wallets:write"
	ScopePayoutsWrite   Scope = "payouts:write"
	ScopeWebhooksManage Scope = "webhooks:manage"
	ScopeAdminSweep     Scope = "admin:sweep"
	ScopeAdminChains    Scope = "admin:chains"
	ScopeAdminMetrics   Scope = "admin:metrics"
)

var knownScopes = map[Scope]struct{}{
	ScopeLedgerRead:     {},
	ScopeWalletsWrite:   {},
	ScopePayoutsWrite:   {},
	ScopeWebhooksManage: {},
	ScopeAdminSweep:     {},
	ScopeAdminChains:    {},
	ScopeAdminMetrics:   {},
}

type KeyConfig struct {
	ID     string  `json:"id"`
	SHA256 string  `json:"sha256"`
	Scopes []Scope `json:"scopes"`
}

type verifiedKey struct {
	id     string
	digest [sha256.Size]byte
	scopes map[Scope]struct{}
}

type Verifier struct {
	keys []verifiedKey
}

type Principal struct {
	keyID  string
	scopes map[Scope]struct{}
}

func (p Principal) KeyID() string { return p.keyID }

func (p Principal) HasAll(required ...Scope) bool {
	for _, scope := range required {
		if _, ok := p.scopes[scope]; !ok {
			return false
		}
	}
	return true
}

func (p Principal) Scopes() []Scope {
	scopes := make([]Scope, 0, len(p.scopes))
	for scope := range p.scopes {
		scopes = append(scopes, scope)
	}
	slices.Sort(scopes)
	return scopes
}

func NewVerifier(raw string) (*Verifier, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("API auth key set is required")
	}

	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var configs []KeyConfig
	if err := dec.Decode(&configs); err != nil {
		hint := ""
		// docker run --env-file and a _FILE file keep the quotes a shell would strip, as the image's start says.
		if trimmed := strings.TrimSpace(raw); strings.HasPrefix(trimmed, `"`) || strings.HasPrefix(trimmed, "'") {
			hint = ": write the array bare, since an env file keeps the quotes a shell strips"
		}
		return nil, fmt.Errorf("decode API auth key set: %w%s", err, hint)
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

	return verifiedKey{id: id, digest: digest, scopes: scopes}, nil
}

// Compares every digest in constant time with no early exit; duplicates are rejected at construction.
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
	return Principal{keyID: matched.id, scopes: scopes}, true
}

type principalContextKey struct{}

func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(Principal)
	return principal, ok
}
