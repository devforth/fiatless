package apiauth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Default inbound ceilings for a credential that has no durable row — that is,
// a deployment still authenticating from API_AUTH_KEYS_JSON. They are
// deliberately generous: an upgrade must not throttle a working integration
// that has not been migrated yet. A durable key carries its own limits and
// ignores these.
const (
	DefaultKeyRequestsPerMinute     = 600
	DefaultProjectRequestsPerMinute = 1200
)

// The three refusals a caller can act on. They are deliberately distinct here
// and deliberately indistinguishable at the HTTP boundary: an operator needs to
// know from the log why a key stopped working, a client learns nothing useful
// from being told which of the three it hit.
var (
	// ErrCredentialUnknown is returned for an absent or unrecognised secret.
	ErrCredentialUnknown = errors.New("api credential is not recognised")
	// ErrCredentialRevoked is returned for a durable key an operator revoked.
	ErrCredentialRevoked = errors.New("api credential is revoked")
	// ErrCredentialExpired is returned for a durable key past its expiry.
	ErrCredentialExpired = errors.New("api credential has expired")
)

// Authority is the runtime authentication authority. It consults the durable
// api_keys table first and the static bootstrap key set only when no durable
// row carries the presented digest.
//
// That order is the whole point. A digest present in BOTH the table and
// API_AUTH_KEYS_JSON resolves from the table, so revoking it there actually
// stops it — falling through to the environment on a revoked row would make
// revocation a no-op for exactly the credentials an operator is most likely to
// want gone.
type Authority struct {
	bootstrap *Verifier
	db        *gorm.DB
}

// NewAuthority binds the bootstrap key set to a database. A nil db yields a
// bootstrap-only authority: no durable keys are read and none can be revoked.
// Production always passes the application database; the nil form exists for
// composition roots that have no database at all, which cannot serve money
// routes either.
func NewAuthority(bootstrap *Verifier, db *gorm.DB) *Authority {
	return &Authority{bootstrap: bootstrap, db: db}
}

// durableKey is the authority row as stored, before any policy is applied.
type durableKey struct {
	ID           string `gorm:"column:id"`
	ProjectID    string `gorm:"column:project_id"`
	Scopes       []byte `gorm:"column:scopes"`
	Revoked      bool   `gorm:"column:revoked"`
	Expired      bool   `gorm:"column:expired"`
	KeyLimit     int    `gorm:"column:key_limit"`
	ProjectLimit int    `gorm:"column:project_limit"`
}

// Authenticate resolves a presented plaintext credential to a principal.
//
// A returned error that is none of ErrCredential* is an infrastructure
// failure, and the caller must fail the request closed rather than retrying
// against the bootstrap set: a database that cannot answer "is this key
// revoked?" has not answered "no".
func (a *Authority) Authenticate(ctx context.Context, secret string) (Principal, error) {
	if a == nil || secret == "" {
		return Principal{}, ErrCredentialUnknown
	}

	if a.db != nil {
		digest := sha256.Sum256([]byte(secret))
		principal, found, err := a.authenticateDurable(ctx, digest[:])
		if err != nil {
			return Principal{}, err
		}
		if found {
			return principal, nil
		}
	}

	principal, ok := a.bootstrap.Authenticate(secret)
	if !ok {
		return Principal{}, ErrCredentialUnknown
	}
	principal.keyLimit = DefaultKeyRequestsPerMinute
	principal.projectLimit = DefaultProjectRequestsPerMinute
	return principal, nil
}

func (a *Authority) authenticateDurable(ctx context.Context, digest []byte) (Principal, bool, error) {
	var rows []durableKey
	// Expiry is evaluated by the database clock, never this process's: the
	// column is written against CURRENT_TIMESTAMP and an app clock that drifts
	// forward would refuse a live key, or backward would honour a dead one.
	//
	// Looking up by digest rather than by a prefix parsed out of the credential
	// leaks nothing: the value compared is derived entirely from what the caller
	// already supplied, so a timing difference tells an attacker only whether
	// their own guess exists — which the response already tells them.
	err := a.db.WithContext(ctx).Raw(`
		SELECT key.id::text AS id,
		       key.project_id::text AS project_id,
		       key.scopes AS scopes,
		       (key.revoked_at IS NOT NULL) AS revoked,
		       (key.expires_at IS NOT NULL AND key.expires_at <= clock_timestamp()) AS expired,
		       key.rate_limit_per_minute AS key_limit,
		       project.rate_limit_per_minute AS project_limit
		  FROM api_keys AS key
		  JOIN projects AS project ON project.id = key.project_id
		 WHERE key.hash_algorithm = 'sha256'
		   AND key.key_hash = ?
	`, digest).Scan(&rows).Error
	if err != nil {
		return Principal{}, false, fmt.Errorf("resolve durable API key: %w", err)
	}
	if len(rows) == 0 {
		return Principal{}, false, nil
	}
	if len(rows) > 1 {
		// uq_api_keys_key_hash makes this unreachable. If it ever is reached the
		// schema has drifted, and "which of these two rows is authoritative?"
		// must not be answered by row order.
		return Principal{}, false, fmt.Errorf("durable API key digest matches %d rows", len(rows))
	}
	row := rows[0]

	switch {
	case row.Revoked:
		return Principal{}, false, fmt.Errorf("%w: key %s", ErrCredentialRevoked, row.ID)
	case row.Expired:
		return Principal{}, false, fmt.Errorf("%w: key %s", ErrCredentialExpired, row.ID)
	}

	projectID, err := uuid.Parse(row.ProjectID)
	if err != nil {
		return Principal{}, false, fmt.Errorf("durable API key %s has an unusable project: %w", row.ID, err)
	}
	scopes, err := decodeScopes(row.Scopes)
	if err != nil {
		// Fail closed. A row naming a scope this build does not implement is a
		// grant nobody can reason about, so it grants nothing.
		return Principal{}, false, fmt.Errorf("durable API key %s: %w", row.ID, err)
	}

	return Principal{
		keyID:        row.ID,
		projectID:    projectID,
		scopes:       scopes,
		keyLimit:     row.KeyLimit,
		projectLimit: row.ProjectLimit,
	}, true, nil
}

func decodeScopes(raw []byte) (map[Scope]struct{}, error) {
	var values []Scope
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("decode scopes: %w", err)
	}
	scopes := make(map[Scope]struct{}, len(values))
	for _, scope := range values {
		if _, known := knownScopes[scope]; !known {
			return nil, fmt.Errorf("unknown scope %q", scope)
		}
		scopes[scope] = struct{}{}
	}
	if len(scopes) == 0 {
		return nil, errors.New("decode scopes: no scopes granted")
	}
	return scopes, nil
}

// ParseScopeList turns an operator's comma-separated scope list into the
// canonical, sorted, de-duplicated set stored on a key. A typo is refused here,
// at the terminal, rather than becoming a stored key that authenticates and
// then silently authorizes nothing.
func ParseScopeList(list string) ([]Scope, error) {
	values := make([]Scope, 0, 4)
	for _, field := range strings.Split(list, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		values = append(values, Scope(field))
	}
	scopes, err := decodeScopes(mustEncodeScopes(values))
	if err != nil {
		return nil, fmt.Errorf("%w (known scopes: %s)", err, strings.Join(ScopeNames(), ", "))
	}
	canonical := make([]Scope, 0, len(scopes))
	for scope := range scopes {
		canonical = append(canonical, scope)
	}
	sort.Slice(canonical, func(i, j int) bool { return canonical[i] < canonical[j] })
	return canonical, nil
}

// ScopeNames lists every scope this build implements, sorted.
func ScopeNames() []string {
	names := make([]string, 0, len(knownScopes))
	for scope := range knownScopes {
		names = append(names, string(scope))
	}
	sort.Strings(names)
	return names
}

func mustEncodeScopes(values []Scope) []byte {
	encoded, err := json.Marshal(values)
	if err != nil {
		// json.Marshal of a []string alias cannot fail.
		panic(err)
	}
	return encoded
}
