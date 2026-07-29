package repositories_test

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// seedAPIKeyProject inserts one tenant and returns its id.
func seedAPIKeyProject(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if err := db.Exec(`INSERT INTO projects (id, slug, name) VALUES (?, ?, 'API key tenant')`,
		id, "api-key-tenant-"+id.String()[:8]).Error; err != nil {
		t.Fatalf("seed project: %v", err)
	}
	return id
}

func insertAPIKey(db *gorm.DB, projectID uuid.UUID, name, prefix string, digest []byte) error {
	return db.Exec(`
		INSERT INTO api_keys (id, project_id, name, key_prefix, key_hash, hash_algorithm, scopes)
		VALUES (?, ?, ?, ?, ?, 'sha256', '["ledger:read"]'::jsonb)
	`, uuid.New(), projectID, name, prefix, digest).Error
}

// TestOneDigestIsOneCredential.
//
// The authority answers "is this credential revoked?" by finding the row that
// carries its digest. Two rows carrying one digest makes that question
// ambiguous, and an ambiguous revocation resolves in the attacker's favour: the
// runtime could read the row that is still live.
//
// key_prefix has been UNIQUE since migration 4, but the prefix is only DERIVED
// from the digest by convention — a direct INSERT can pick any prefix it likes.
// So the prefix index does not close this, and the assertion below names
// uq_api_keys_key_hash specifically: a failure "for a different reason" would
// otherwise read as a pass.
func TestOneDigestIsOneCredential(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	projectID := seedAPIKeyProject(t, db)
	digest := sha256.Sum256([]byte("one-credential"))

	if err := insertAPIKey(db, projectID, "first", "fk_first_prefix", digest[:]); err != nil {
		t.Fatalf("first api key was refused: %v", err)
	}
	err := insertAPIKey(db, projectID, "second", "fk_second_prefix", digest[:])
	if err == nil {
		t.Fatal("a second row carrying the same digest was accepted")
	}
	if !strings.Contains(err.Error(), "uq_api_keys_key_hash") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
}

// TestRateLimitCeilingsAreDurableAndPositive. A ceiling of zero or below would
// refuse every request from a tenant, so the CHECK is what stops a fat-fingered
// operator taking a project offline.
func TestRateLimitCeilingsAreDurableAndPositive(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	projectID := seedAPIKeyProject(t, db)
	digest := sha256.Sum256([]byte("ceiling"))
	if err := insertAPIKey(db, projectID, "ceiling", "fk_ceiling", digest[:]); err != nil {
		t.Fatalf("seed api key: %v", err)
	}

	for _, tt := range []struct{ table, constraint string }{
		{"api_keys", "ck_api_keys_rate_limit"},
		{"projects", "ck_projects_rate_limit"},
	} {
		id := any(projectID)
		if tt.table == "api_keys" {
			var keyID string
			if err := db.Raw(`SELECT id::text FROM api_keys WHERE project_id = ?`, projectID).
				Scan(&keyID).Error; err != nil {
				t.Fatalf("read api key id: %v", err)
			}
			id = keyID
		}
		err := db.Exec("UPDATE "+tt.table+" SET rate_limit_per_minute = 0, updated_at = clock_timestamp() WHERE id = ?", id).Error
		if err == nil {
			t.Fatalf("%s accepted a zero rate limit", tt.table)
		}
		if !strings.Contains(err.Error(), tt.constraint) {
			t.Fatalf("%s refused for the wrong reason: %v", tt.table, err)
		}
	}
}

// TestMigration105RollbackRefusesToOrphanDurableKeys.
//
// No test in this repository executes a down migration, so a rollback's SQL is
// first run during an incident, by someone who has already decided to go
// backwards. This one runs it both ways.
//
// The refusal matters more than the drop. Rolling back with durable keys
// present would stop the runtime consulting them: keys an operator issued would
// stop working, and — worse — keys they REVOKED would come back to life if
// their digest is also still in API_AUTH_KEYS_JSON.
func TestMigration105RollbackRefusesToOrphanDurableKeys(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	down, err := os.ReadFile(filepath.Join(
		testutil.MigrationsDir(t), "105_durable_api_key_authority.down.sql"))
	if err != nil {
		t.Fatalf("read the down migration: %v", err)
	}

	projectID := seedAPIKeyProject(t, db)
	digest := sha256.Sum256([]byte("rollback-probe"))
	if err := insertAPIKey(db, projectID, "rollback probe", "fk_rollback", digest[:]); err != nil {
		t.Fatalf("seed api key: %v", err)
	}

	err = db.Exec(string(down)).Error
	if err == nil {
		t.Fatal("the rollback discarded the durable authority while keys existed")
	}
	if !strings.Contains(err.Error(), "durable API keys exist") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
	// The refusal must leave the schema intact, not half-dropped.
	var counters int64
	if err := db.Raw(`SELECT count(*) FROM api_rate_limit_counters`).Scan(&counters).Error; err != nil {
		t.Fatalf("the refused rollback still dropped the counters: %v", err)
	}

	if err := db.Exec(`DELETE FROM api_keys`).Error; err != nil {
		t.Fatalf("clear api keys: %v", err)
	}
	if err := db.Exec(string(down)).Error; err != nil {
		t.Fatalf("the rollback failed with no durable keys present: %v", err)
	}
	if err := db.Raw(`SELECT count(*) FROM api_rate_limit_counters`).Scan(&counters).Error; err == nil {
		t.Fatal("the rollback left the counters table behind")
	}
	var columns int64
	if err := db.Raw(`
		SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = 'public' AND column_name = 'rate_limit_per_minute'
	`).Scan(&columns).Error; err != nil {
		t.Fatalf("read columns: %v", err)
	}
	if columns != 0 {
		t.Fatalf("the rollback left %d rate_limit_per_minute columns behind", columns)
	}
}

// TestRateLimitCountersAreWritableByTheRuntimeRole.
//
// The application connects as fiatless_runtime, but every test in this suite
// connects as the schema owner. A missing GRANT would therefore pass the whole
// suite and fail on the first production request — that has already happened
// once in this repository, so the limiter's table is checked under the role
// that actually uses it.
func TestRateLimitCountersAreWritableByTheRuntimeRole(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Exec(`
			INSERT INTO api_rate_limit_counters (subject_type, subject_id, window_start, request_count)
			VALUES ('api_key', 'runtime-grant-probe', date_trunc('minute', clock_timestamp()), 1)
			ON CONFLICT (subject_type, subject_id) DO UPDATE
			   SET request_count = api_rate_limit_counters.request_count + 1
		`).Error; err != nil {
			t.Fatalf("fiatless_runtime cannot write the rate-limit counters: %v", err)
		}
	})
}
