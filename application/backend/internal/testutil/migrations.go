package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

// applyMigrations runs every *.up.sql migration, in version order, against db.
// It mirrors the `migrate ... up` step from deploy/init-db.sh but runs
// in-process so tests need no external migrate tooling.
func applyMigrations(db *gorm.DB) error {
	dir, err := migrationsDir()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read migrations dir %s: %w", dir, err)
	}

	var upFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".up.sql") {
			upFiles = append(upFiles, e.Name())
		}
	}
	if err := sortMigrationNames(upFiles); err != nil {
		return err
	}

	// golang-migrate creates its own bookkeeping table BEFORE it applies
	// anything, so in every database this repository's scripts build, migration
	// 1 already runs with public.schema_migrations present. This harness execs
	// the files directly instead, and that one omission is a divergence a
	// migration can trip over rather than a cosmetic difference: version 10
	// GRANTs on that relation, and a GRANT naming a relation that does not
	// exist aborts the whole template build.
	//
	// Two test files already hand-rolled this same CREATE to compensate
	// (internal/release's installSchemaMigrations, internal/server's
	// installSchemaMigrationsRow); both are CREATE ... IF NOT EXISTS and keep
	// working unchanged. The DDL is golang-migrate's own, verbatim from its
	// postgres driver's ensureVersionTable.
	//
	// No version row is inserted. `migrate` writes one per version as it goes,
	// and the two callers above insert exactly the row their assertion needs;
	// seeding one here would collide with them on the primary key. An empty
	// table is a case readiness already handles explicitly — see checkSchema,
	// which scans into a slice precisely because it must not assume a row.
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS public.schema_migrations (
		version bigint NOT NULL PRIMARY KEY,
		dirty boolean NOT NULL
	)`).Error; err != nil {
		return fmt.Errorf("create the golang-migrate version table: %w", err)
	}

	for _, name := range upFiles {
		sqlBytes, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		if err := db.Exec(string(sqlBytes)).Error; err != nil {
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
	}
	return nil
}

func sortMigrationNames(names []string) error {
	versions := make(map[string]uint64, len(names))
	seen := make(map[uint64]string, len(names))
	for _, name := range names {
		prefix, _, ok := strings.Cut(name, "_")
		if !ok || prefix == "" {
			return fmt.Errorf("migration %q must start with a numeric version followed by underscore", name)
		}
		version, err := strconv.ParseUint(prefix, 10, 64)
		if err != nil {
			return fmt.Errorf("migration %q has invalid numeric version: %w", name, err)
		}
		if previous, exists := seen[version]; exists {
			return fmt.Errorf("migrations %q and %q use duplicate version %d", previous, name, version)
		}
		versions[name] = version
		seen[version] = name
	}

	sort.Slice(names, func(i, j int) bool {
		return versions[names[i]] < versions[names[j]]
	})
	return nil
}

// MigrationsDirEnv points the whole test suite at a migration directory other than
// the committed one.
//
// G0 step 8 requires representative behavioural probes against BOTH the audited
// stream and the compact baseline, and step 11 requires the full suite against the
// compact one. Neither is possible while this path is a constant: proving them by
// swapping files in place would mean the suite could only ever see one stream, and
// a failure would leave the checkout mid-swap.
//
// Unset — which is every ordinary run, including CI — resolves to the committed
// directory exactly as before.
const MigrationsDirEnv = "FIATLESS_MIGRATIONS_DIR"

func migrationsDir() (string, error) {
	dir := strings.TrimSpace(os.Getenv(MigrationsDirEnv))
	if dir == "" {
		base, err := backendDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(base, "migrations")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("migrations directory %q is not accessible: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("migrations path %q is not a directory", dir)
	}
	return dir, nil
}
