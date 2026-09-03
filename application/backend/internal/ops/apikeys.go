package ops

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/apiauth"
)

// ErrAPIKeyNotFound reports that no api_keys row carries the given id. It is a
// refusal rather than a silent success: "the key you tried to revoke does not
// exist" and "the key is now revoked" must never look the same to an operator
// dealing with a compromised credential.
var ErrAPIKeyNotFound = errors.New("api key not found")

// ErrAPIKeyAlreadyRevoked reports a second revocation of the same key. The
// first revocation's operator and reason are the record; overwriting them
// would erase who actually withdrew the credential.
var ErrAPIKeyAlreadyRevoked = errors.New("api key is already revoked")

// ErrAPIKeyDigestExists reports that the presented digest is already stored.
// Adopting it twice would create two rows for one credential, and revoking one
// of them would leave the credential alive — which is the failure this whole
// lane exists to remove.
var ErrAPIKeyDigestExists = errors.New("api key digest is already stored")

// apiKeyHashAlgorithm is the one digest this deployment stores.
//
// SHA-256 of a 256-bit random secret, deliberately not a password KDF: the
// credential has full entropy, so there is no dictionary to slow down, and a
// KDF would put an Argon2 pass on every authenticated request. It is also the
// digest API_AUTH_KEYS_JSON already publishes, which is what lets a bootstrap
// key be adopted into the table by its digest alone — without anybody having
// to produce the plaintext again.
const apiKeyHashAlgorithm = "sha256"

// CreateAPIKeyRequest issues or adopts one durable credential.
//
// SHA256Digest is optional. When empty a fresh secret is generated and returned
// once. When set, that digest is adopted: the credential itself is never seen
// by this process, which is how a key that exists only in API_AUTH_KEYS_JSON
// becomes revocable without anybody re-issuing it to the integration.
type CreateAPIKeyRequest struct {
	ProjectID       uuid.UUID
	ProjectName     string
	Name            string
	Scopes          []apiauth.Scope
	SHA256Digest    string
	ExpiresIn       time.Duration
	RateLimitPerMin int
	Operator        string
	Reason          string
}

// CreateAPIKeyResult carries the plaintext secret exactly once, on its way to
// the operator's terminal. It is never stored and never logged.
type CreateAPIKeyResult struct {
	KeyID          uuid.UUID
	ProjectID      uuid.UUID
	ProjectCreated bool
	KeyPrefix      string
	Secret         string
	Adopted        bool
	ExpiresAt      *time.Time
	AuditEventID   uuid.UUID
}

// CreateAPIKey issues a durable API key, creating its project when needed.
//
// The project is created here because nothing else in this deployment creates
// one. Without that, the first command an operator runs on a fresh database
// fails on a foreign key and the durable authority is unreachable — in exactly
// the way it was unreachable for every release before this one.
func CreateAPIKey(ctx context.Context, db *gorm.DB, request CreateAPIKeyRequest) (CreateAPIKeyResult, error) {
	var result CreateAPIKeyResult
	if db == nil || ctx == nil {
		return result, errors.New("create api key requires a database and context")
	}
	if request.ProjectID == uuid.Nil {
		return result, errors.New("create api key requires a project id")
	}
	if strings.TrimSpace(request.Name) == "" {
		return result, errors.New("create api key requires a key name")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return result, errors.New("create api key requires both an operator and a reason")
	}
	if len(request.Scopes) == 0 {
		return result, errors.New("create api key requires at least one scope")
	}
	scopes, err := apiauth.ParseScopeList(scopeListString(request.Scopes))
	if err != nil {
		return result, err
	}
	if request.ExpiresIn < 0 {
		return result, errors.New("create api key expiry must not be negative")
	}
	if request.RateLimitPerMin < 0 {
		return result, errors.New("create api key rate limit must not be negative")
	}

	digest, secret, adopted, err := resolveKeyMaterial(request.SHA256Digest)
	if err != nil {
		return result, err
	}

	limit := request.RateLimitPerMin
	if limit == 0 {
		limit = apiauth.DefaultKeyRequestsPerMinute
	}
	keyID := uuid.New()
	result = CreateAPIKeyResult{
		KeyID:     keyID,
		ProjectID: request.ProjectID,
		KeyPrefix: keyPrefixFor(digest),
		Secret:    secret,
		Adopted:   adopted,
	}

	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		created, err := ensureProject(tx, request.ProjectID, request.ProjectName)
		if err != nil {
			return err
		}
		result.ProjectCreated = created

		// expires_at is derived from the database clock, never this process's:
		// ck_api_keys_expiry compares it to created_at, which the row's own
		// DEFAULT takes from CURRENT_TIMESTAMP. A Go-stamped value fails that
		// CHECK intermittently on any host whose clock drifts.
		insert := tx.Exec(`
			INSERT INTO api_keys (
				id, project_id, name, key_prefix, key_hash, hash_algorithm,
				scopes, metadata, expires_at, rate_limit_per_minute
			) VALUES (
				?, ?, ?, ?, ?, ?, ?::jsonb, '{}'::jsonb,
				CASE WHEN ?::float8 > 0
				     THEN CURRENT_TIMESTAMP + make_interval(secs => ?::float8)
				     ELSE NULL END,
				?
			)
		`, keyID, request.ProjectID, strings.TrimSpace(request.Name), result.KeyPrefix,
			digest, apiKeyHashAlgorithm, scopeJSON(scopes),
			request.ExpiresIn.Seconds(), request.ExpiresIn.Seconds(), limit)
		if insert.Error != nil {
			// Either constraint means the same thing: this digest is already
			// stored. key_prefix is derived from the digest, so whichever index
			// Postgres checks first is reporting one credential, not two.
			message := insert.Error.Error()
			if strings.Contains(message, "uq_api_keys_key_hash") ||
				strings.Contains(message, "api_keys_key_prefix_key") {
				return fmt.Errorf("%w: %s", ErrAPIKeyDigestExists, result.KeyPrefix)
			}
			return fmt.Errorf("insert api key: %w", insert.Error)
		}

		// Read the stored expiry back rather than reporting what was asked for:
		// the value an operator must diary is the one the database recorded.
		expiresAt, err := readKeyExpiry(tx, keyID)
		if err != nil {
			return err
		}
		result.ExpiresAt = expiresAt

		auditID, err := recordAuditTx(tx, auditEntry{
			Operator:   strings.TrimSpace(request.Operator),
			Action:     "api_key.create",
			TargetType: "api_key",
			TargetID:   keyID.String(),
			After: map[string]any{
				"scopes":     scopeStrings(scopes),
				"expires_at": formatAuditTime(expiresAt),
				"revoked":    false,
			},
			Metadata: map[string]any{
				"project_id":            request.ProjectID.String(),
				"project_created":       created,
				"key_prefix":            result.KeyPrefix,
				"adopted_digest":        adopted,
				"rate_limit_per_minute": limit,
				"reason":                strings.TrimSpace(request.Reason),
			},
		})
		if err != nil {
			return err
		}
		result.AuditEventID = auditID
		return nil
	})
	if err != nil {
		return CreateAPIKeyResult{}, err
	}
	return result, nil
}

// RevokeAPIKeyRequest withdraws one credential.
type RevokeAPIKeyRequest struct {
	KeyID    uuid.UUID
	Operator string
	Reason   string
}

// RevokeAPIKeyResult names what stopped working.
type RevokeAPIKeyResult struct {
	KeyID        uuid.UUID
	ProjectID    uuid.UUID
	Name         string
	KeyPrefix    string
	RevokedAt    time.Time
	AuditEventID uuid.UUID
}

// RevokeAPIKey stops a credential without a deploy.
//
// The runtime resolves every request against api_keys before it consults
// API_AUTH_KEYS_JSON, and a matching row wins even when it is revoked. So this
// takes effect on the very next request, including for a digest still listed in
// the environment variable — which is the case that matters, because that is
// the credential an operator could not otherwise withdraw.
func RevokeAPIKey(ctx context.Context, db *gorm.DB, request RevokeAPIKeyRequest) (RevokeAPIKeyResult, error) {
	var result RevokeAPIKeyResult
	if db == nil || ctx == nil {
		return result, errors.New("revoke api key requires a database and context")
	}
	if request.KeyID == uuid.Nil {
		return result, errors.New("revoke api key requires a key id")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return result, errors.New("revoke api key requires both an operator and a reason")
	}

	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		revoked, err := revokeAPIKeyTx(tx, request.KeyID,
			strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason), nil)
		if err != nil {
			return err
		}
		result = revoked
		return nil
	})
	if err != nil {
		return RevokeAPIKeyResult{}, err
	}
	return result, nil
}

// RotateAPIKeyRequest replaces one credential with a fresh secret.
type RotateAPIKeyRequest struct {
	KeyID    uuid.UUID
	Operator string
	Reason   string
}

// RotateAPIKeyResult carries the replacement, secret included, once.
type RotateAPIKeyResult struct {
	Created CreateAPIKeyResult
	Revoked RevokeAPIKeyResult
}

// RotateAPIKey issues a replacement and revokes the original in ONE
// transaction.
//
// Doing it as two commands leaves a window in which either both keys work or
// neither does, depending on the order, and an operator rotating a credential
// they believe is compromised is exactly the person who must not be handed a
// window. The replacement inherits the original's project, scopes, rate limit
// and remaining lifetime, so a rotation cannot quietly widen a grant or drop an
// expiry — which is the other way rotation goes wrong.
func RotateAPIKey(ctx context.Context, db *gorm.DB, request RotateAPIKeyRequest) (RotateAPIKeyResult, error) {
	var result RotateAPIKeyResult
	if db == nil || ctx == nil {
		return result, errors.New("rotate api key requires a database and context")
	}
	if request.KeyID == uuid.Nil {
		return result, errors.New("rotate api key requires a key id")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return result, errors.New("rotate api key requires both an operator and a reason")
	}

	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	newKeyID := uuid.New()
	secret, digest := newAPIKeySecret()

	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			ProjectID string     `gorm:"column:project_id"`
			Name      string     `gorm:"column:name"`
			Scopes    []byte     `gorm:"column:scopes"`
			RateLimit int        `gorm:"column:rate_limit_per_minute"`
			RevokedAt *time.Time `gorm:"column:revoked_at"`
		}
		found := tx.Raw(`
			SELECT project_id::text AS project_id, name, scopes,
			       rate_limit_per_minute, revoked_at
			  FROM api_keys WHERE id = ? FOR UPDATE
		`, request.KeyID).Scan(&current)
		if found.Error != nil {
			return fmt.Errorf("read api key: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: %s", ErrAPIKeyNotFound, request.KeyID)
		}
		if current.RevokedAt != nil {
			return fmt.Errorf("%w: %s", ErrAPIKeyAlreadyRevoked, request.KeyID)
		}
		projectID, err := uuid.Parse(current.ProjectID)
		if err != nil {
			return fmt.Errorf("api key %s has an unusable project: %w", request.KeyID, err)
		}
		scopes, err := storedScopes(current.Scopes)
		if err != nil {
			return fmt.Errorf("api key %s carries unusable scopes: %w", request.KeyID, err)
		}

		// UNIQUE (project_id, name) forbids reusing the name, so the successor
		// is suffixed with its own short id: an operator reading the list can
		// still see which key replaced which.
		name := truncateName(current.Name) + " #" + newKeyID.String()[:8]
		prefix := keyPrefixFor(digest)
		insert := tx.Exec(`
			INSERT INTO api_keys (
				id, project_id, name, key_prefix, key_hash, hash_algorithm,
				scopes, metadata, expires_at, rate_limit_per_minute
			)
			SELECT ?, previous.project_id, ?, ?, ?, ?, previous.scopes, '{}'::jsonb,
			       CASE WHEN previous.expires_at IS NULL THEN NULL
			            ELSE CURRENT_TIMESTAMP + (previous.expires_at - previous.created_at)
			       END,
			       previous.rate_limit_per_minute
			  FROM api_keys AS previous WHERE previous.id = ?
		`, newKeyID, name, prefix, digest, apiKeyHashAlgorithm, request.KeyID)
		if insert.Error != nil {
			return fmt.Errorf("insert rotated api key: %w", insert.Error)
		}
		if insert.RowsAffected != 1 {
			return fmt.Errorf("%w: %s", ErrAPIKeyNotFound, request.KeyID)
		}
		expiresAt, err := readKeyExpiry(tx, newKeyID)
		if err != nil {
			return err
		}

		auditID, err := recordAuditTx(tx, auditEntry{
			Operator:   operator,
			Action:     "api_key.create",
			TargetType: "api_key",
			TargetID:   newKeyID.String(),
			After: map[string]any{
				"scopes":     scopeStrings(scopes),
				"expires_at": formatAuditTime(expiresAt),
				"revoked":    false,
			},
			Metadata: map[string]any{
				"project_id":            projectID.String(),
				"key_prefix":            prefix,
				"rotated_from":          request.KeyID.String(),
				"rate_limit_per_minute": current.RateLimit,
				"reason":                reason,
			},
		})
		if err != nil {
			return err
		}
		result.Created = CreateAPIKeyResult{
			KeyID:        newKeyID,
			ProjectID:    projectID,
			KeyPrefix:    prefix,
			Secret:       secret,
			ExpiresAt:    expiresAt,
			AuditEventID: auditID,
		}

		successor := newKeyID
		revoked, err := revokeAPIKeyTx(tx, request.KeyID, operator,
			fmt.Sprintf("rotated to %s: %s", newKeyID, reason), &successor)
		if err != nil {
			return err
		}
		result.Revoked = revoked
		return nil
	})
	if err != nil {
		return RotateAPIKeyResult{}, err
	}
	return result, nil
}

// SetAPIRateLimitRequest changes one durable ceiling. Exactly one of KeyID and
// ProjectID is set.
type SetAPIRateLimitRequest struct {
	KeyID          uuid.UUID
	ProjectID      uuid.UUID
	RequestsPerMin int
	Operator       string
	Reason         string
}

// SetAPIRateLimitResult reports the change that landed.
type SetAPIRateLimitResult struct {
	Subject      string
	SubjectID    uuid.UUID
	Previous     int
	Current      int
	AuditEventID uuid.UUID
}

// SetAPIRateLimit changes a per-key or per-project ceiling without a deploy.
//
// The counters are keyed by subject, not by limit, so a lowered ceiling applies
// to the window already in progress: a client that has already spent more than
// the new limit is refused immediately rather than at the top of the next
// minute. That is deliberate — the reason to lower a limit in a hurry is a
// client that is hurting the deployment right now.
func SetAPIRateLimit(ctx context.Context, db *gorm.DB, request SetAPIRateLimitRequest) (SetAPIRateLimitResult, error) {
	var result SetAPIRateLimitResult
	if db == nil || ctx == nil {
		return result, errors.New("set api rate limit requires a database and context")
	}
	if (request.KeyID == uuid.Nil) == (request.ProjectID == uuid.Nil) {
		return result, errors.New("set api rate limit requires exactly one of a key id or a project id")
	}
	if request.RequestsPerMin <= 0 {
		return result, errors.New("set api rate limit requires a positive requests-per-minute value")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return result, errors.New("set api rate limit requires both an operator and a reason")
	}

	// The table name is chosen from a two-value switch, never interpolated from
	// caller input.
	table, subject, id := "api_keys", "api_key", request.KeyID
	if request.ProjectID != uuid.Nil {
		table, subject, id = "projects", "project", request.ProjectID
	}
	result.Subject, result.SubjectID, result.Current = subject, id, request.RequestsPerMin

	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			RateLimit int `gorm:"column:rate_limit_per_minute"`
		}
		found := tx.Raw(fmt.Sprintf(
			`SELECT rate_limit_per_minute FROM %s WHERE id = ? FOR UPDATE`, table), id).
			Scan(&current)
		if found.Error != nil {
			return fmt.Errorf("read %s rate limit: %w", subject, found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: %s %s", ErrAPIKeyNotFound, subject, id)
		}
		result.Previous = current.RateLimit

		// updated_at is stamped by the database: the row's CHECK compares it to
		// created_at, and a Go-stamped value fails that on clock skew.
		updated := tx.Exec(fmt.Sprintf(`
			UPDATE %s SET rate_limit_per_minute = ?, updated_at = clock_timestamp()
			 WHERE id = ?
		`, table), request.RequestsPerMin, id)
		if updated.Error != nil {
			return fmt.Errorf("update %s rate limit: %w", subject, updated.Error)
		}
		if updated.RowsAffected != 1 {
			return fmt.Errorf("%w: %s %s", ErrAPIKeyNotFound, subject, id)
		}

		auditID, err := recordAuditTx(tx, auditEntry{
			Operator:   strings.TrimSpace(request.Operator),
			Action:     subject + ".rate_limit",
			TargetType: subject,
			TargetID:   id.String(),
			Before:     map[string]any{"rate_limit_per_minute": current.RateLimit},
			After:      map[string]any{"rate_limit_per_minute": request.RequestsPerMin},
			Metadata:   map[string]any{"reason": strings.TrimSpace(request.Reason)},
		})
		if err != nil {
			return err
		}
		result.AuditEventID = auditID
		return nil
	})
	if err != nil {
		return SetAPIRateLimitResult{}, err
	}
	return result, nil
}

// APIKeySummary is one row of the operator's inventory. It contains no secret
// and no digest.
type APIKeySummary struct {
	ID        string     `gorm:"column:id"`
	ProjectID string     `gorm:"column:project_id"`
	Name      string     `gorm:"column:name"`
	KeyPrefix string     `gorm:"column:key_prefix"`
	Scopes    []byte     `gorm:"column:scopes"`
	Status    string     `gorm:"column:status"`
	ExpiresAt *time.Time `gorm:"column:expires_at"`
	RateLimit int        `gorm:"column:rate_limit_per_minute"`
	RevokedBy *string    `gorm:"column:revoked_by"`
}

// ListAPIKeys returns every durable key, newest first.
//
// Revoking a key needs its id, and an id an operator cannot look up is an
// action they cannot take under pressure. Status is computed by the database
// clock, so an expired key reads as expired even where this process's clock
// disagrees with the one the runtime authenticates against.
func ListAPIKeys(ctx context.Context, db *gorm.DB, projectID uuid.UUID) ([]APIKeySummary, error) {
	if db == nil || ctx == nil {
		return nil, errors.New("list api keys requires a database and context")
	}
	var rows []APIKeySummary
	err := db.WithContext(ctx).Raw(`
		SELECT key.id::text AS id, key.project_id::text AS project_id, key.name,
		       key.key_prefix, key.scopes,
		       CASE WHEN key.revoked_at IS NOT NULL THEN 'revoked'
		            WHEN key.expires_at IS NOT NULL AND key.expires_at <= clock_timestamp() THEN 'expired'
		            ELSE 'active' END AS status,
		       key.expires_at, key.rate_limit_per_minute, key.revoked_by
		  FROM api_keys AS key
		 WHERE ?::uuid IS NULL OR key.project_id = ?::uuid
		 ORDER BY key.created_at DESC, key.id
	`, nullableUUID(projectID), nullableUUID(projectID)).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("list api keys: %w", err)
	}
	return rows, nil
}

// revokeAPIKeyTx is the single write that withdraws a credential. Both the
// standalone revocation and the rotation go through it, so the audit evidence
// and the "already revoked" refusal cannot diverge between them.
func revokeAPIKeyTx(tx *gorm.DB, keyID uuid.UUID, operator, reason string, successor *uuid.UUID) (RevokeAPIKeyResult, error) {
	var result RevokeAPIKeyResult
	var current struct {
		ProjectID string     `gorm:"column:project_id"`
		Name      string     `gorm:"column:name"`
		KeyPrefix string     `gorm:"column:key_prefix"`
		RevokedAt *time.Time `gorm:"column:revoked_at"`
	}
	found := tx.Raw(`
		SELECT project_id::text AS project_id, name, key_prefix, revoked_at
		  FROM api_keys WHERE id = ? FOR UPDATE
	`, keyID).Scan(&current)
	if found.Error != nil {
		return result, fmt.Errorf("read api key: %w", found.Error)
	}
	if found.RowsAffected != 1 {
		return result, fmt.Errorf("%w: %s", ErrAPIKeyNotFound, keyID)
	}
	if current.RevokedAt != nil {
		return result, fmt.Errorf("%w: %s", ErrAPIKeyAlreadyRevoked, keyID)
	}
	projectID, err := uuid.Parse(current.ProjectID)
	if err != nil {
		return result, fmt.Errorf("api key %s has an unusable project: %w", keyID, err)
	}

	// revoked_at comes from the database clock because ck_api_keys_revocation
	// compares it to created_at. The WHERE clause keeps the write idempotent
	// under a concurrent revocation even though the row is already locked.
	updated := tx.Exec(`
		UPDATE api_keys
		   SET revoked_at = clock_timestamp(), revoked_by = ?, revocation_reason = ?,
		       updated_at = clock_timestamp()
		 WHERE id = ? AND revoked_at IS NULL
	`, operator, reason, keyID)
	if updated.Error != nil {
		return result, fmt.Errorf("revoke api key: %w", updated.Error)
	}
	if updated.RowsAffected != 1 {
		return result, fmt.Errorf("%w: %s", ErrAPIKeyAlreadyRevoked, keyID)
	}

	var revoked struct {
		RevokedAt time.Time `gorm:"column:revoked_at"`
	}
	if err := tx.Raw(`SELECT revoked_at FROM api_keys WHERE id = ?`, keyID).
		Scan(&revoked).Error; err != nil {
		return result, fmt.Errorf("read api key revocation: %w", err)
	}

	metadata := map[string]any{"key_prefix": current.KeyPrefix, "reason": reason}
	if successor != nil {
		metadata["rotated_to"] = successor.String()
	}
	auditID, err := recordAuditTx(tx, auditEntry{
		Operator:   operator,
		Action:     "api_key.revoke",
		TargetType: "api_key",
		TargetID:   keyID.String(),
		Before:     map[string]any{"revoked": false},
		After: map[string]any{
			"revoked":           true,
			"revoked_by":        operator,
			"revocation_reason": reason,
		},
		Metadata: metadata,
	})
	if err != nil {
		return result, err
	}
	return RevokeAPIKeyResult{
		KeyID:        keyID,
		ProjectID:    projectID,
		Name:         current.Name,
		KeyPrefix:    current.KeyPrefix,
		RevokedAt:    revoked.RevokedAt,
		AuditEventID: auditID,
	}, nil
}

// ensureProject creates the tenant row when it is absent, and reports whether
// it did. The slug carries the project's short id so two projects named the
// same never collide on the UNIQUE slug and force an operator to rename one
// mid-incident.
func ensureProject(tx *gorm.DB, projectID uuid.UUID, name string) (bool, error) {
	var exists []bool
	if err := tx.Raw(`SELECT true FROM projects WHERE id = ?`, projectID).Scan(&exists).Error; err != nil {
		return false, fmt.Errorf("read project: %w", err)
	}
	if len(exists) > 0 {
		return false, nil
	}
	if strings.TrimSpace(name) == "" {
		return false, fmt.Errorf("project %s does not exist; pass -project-name to create it", projectID)
	}
	slug := slugify(name) + "-" + projectID.String()[:8]
	if err := tx.Exec(`INSERT INTO projects (id, slug, name) VALUES (?, ?, ?)`,
		projectID, slug, strings.TrimSpace(name)).Error; err != nil {
		return false, fmt.Errorf("insert project: %w", err)
	}
	return true, nil
}

func readKeyExpiry(tx *gorm.DB, keyID uuid.UUID) (*time.Time, error) {
	var row struct {
		ExpiresAt *time.Time `gorm:"column:expires_at"`
	}
	if err := tx.Raw(`SELECT expires_at FROM api_keys WHERE id = ?`, keyID).Scan(&row).Error; err != nil {
		return nil, fmt.Errorf("read api key expiry: %w", err)
	}
	return row.ExpiresAt, nil
}

// resolveKeyMaterial either generates a new secret or adopts a digest that
// already exists elsewhere — in API_AUTH_KEYS_JSON, specifically.
func resolveKeyMaterial(presented string) (digest []byte, secret string, adopted bool, err error) {
	if strings.TrimSpace(presented) == "" {
		secret, digest = newAPIKeySecret()
		return digest, secret, false, nil
	}
	decoded, decodeErr := hex.DecodeString(strings.TrimSpace(presented))
	if decodeErr != nil || len(decoded) != sha256.Size {
		return nil, "", false, errors.New("adopted digest must be exactly 64 hexadecimal characters")
	}
	return decoded, "", true, nil
}

func newAPIKeySecret() (secret string, digest []byte) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		// crypto/rand.Read does not fail on any supported platform; continuing
		// with a weak secret would be worse than stopping.
		panic(fmt.Errorf("generate API key secret: %w", err))
	}
	secret = hex.EncodeToString(raw)
	sum := sha256.Sum256([]byte(secret))
	return secret, sum[:]
}

// keyPrefixFor derives the non-secret handle from the digest, which is itself
// stored. It leaks nothing about the plaintext, and it is unique because
// uq_api_keys_key_hash makes the digest unique.
func keyPrefixFor(digest []byte) string {
	return "fk_" + hex.EncodeToString(digest)[:12]
}

var slugUnsafe = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(name string) string {
	slug := strings.Trim(slugUnsafe.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-"), "-")
	if len(slug) > 80 {
		slug = strings.Trim(slug[:80], "-")
	}
	if slug == "" {
		slug = "project"
	}
	return slug
}

func truncateName(name string) string {
	if len(name) > 200 {
		return strings.TrimSpace(name[:200])
	}
	return name
}

// storedScopes re-validates a stored scope array against this build's allowlist
// before it is copied onto a rotated key.
func storedScopes(raw []byte) ([]apiauth.Scope, error) {
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("decode stored scopes: %w", err)
	}
	return apiauth.ParseScopeList(strings.Join(values, ","))
}

func scopeStrings(scopes []apiauth.Scope) []string {
	values := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		values = append(values, string(scope))
	}
	return values
}

func scopeListString(scopes []apiauth.Scope) string {
	return strings.Join(scopeStrings(scopes), ",")
}

func scopeJSON(scopes []apiauth.Scope) string {
	encoded, err := json.Marshal(scopeStrings(scopes))
	if err != nil {
		panic(fmt.Errorf("encode api key scopes: %w", err))
	}
	return string(encoded)
}

func formatAuditTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func nullableUUID(value uuid.UUID) any {
	if value == uuid.Nil {
		return nil
	}
	return value.String()
}
