package schemaupgrade

import (
	"bytes"
	"fmt"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// pinnedCommit is the last commit whose migration files predate the in-place
// edits audit finding P0.11 describes. Its migrations 4, 14 and 44 are the
// versions a deployed database actually ran; today's files with the same version
// numbers are different SQL, and `migrate up` will never re-run them.
//
// Replaying today's files, or a schema synthesized from them, proves nothing —
// that is the fresh-install path, and it is what let this defect survive. The
// only honest source for the old shape is the old commit.
const pinnedCommit = "d65e4431fc2b40fa2a6161b6d2800f31ccfad607"

// pinnedThroughVersion is the highest version the pinned commit had. Everything
// above it comes from today's tree, exactly as a real upgrade would.
const pinnedThroughVersion = 47

// pinnedMigrationPrefix is the repository path the pinned files live under.
const pinnedMigrationPrefix = "application/backend/migrations/"

// TestPinnedHistoricalUpgradeMatchesFreshInstall builds the schema a database
// that upgraded through the pinned commit actually has, runs today's remaining
// migrations on top of it, and requires the result to be catalog-identical to a
// fresh install.
//
// There are no accepted differences. The exception list is empty on purpose: the
// current migration stream converges exactly, so anything this test reports is a
// real divergence. If a future migration produces one that is genuinely
// acceptable, name it here with its reason — never widen the comparison.
func TestPinnedHistoricalUpgradeMatchesFreshInstall(t *testing.T) {
	if testing.Short() {
		t.Skip("builds two full schemas in a container")
	}

	// Registered before any database is created, so it runs last: t.Cleanup is
	// LIFO and the per-database drops must happen while the container is alive.
	stopPostgres := startPostgres(t)
	t.Cleanup(stopPostgres)

	// The template this clones is built by applying every current migration to an
	// empty database, which is precisely a fresh install.
	fresh := testutil.NewPostgresDB(t)

	upgraded := testutil.NewEmptyPostgresDB(t)
	applyPinnedMigrations(t, upgraded)
	assertPinnedShapeIsTheOldOne(t, upgraded)
	testutil.ApplyUpMigrationsFrom(t, upgraded, pinnedThroughVersion+1)

	for _, probe := range catalogProbes {
		freshRows := catalogRows(t, fresh, probe)
		upgradedRows := catalogRows(t, upgraded, probe)
		if len(freshRows) == 0 {
			// A probe that returns nothing on both databases compares nothing.
			// Only "default privileges" and "column grants" are allowed to be
			// small; none of them may be empty, or the probe is decoration.
			t.Errorf("catalog probe %q returned no rows on a fresh install; it proves nothing", probe.name)
			continue
		}
		reportDifference(t, probe.name, freshRows, upgradedRows)
	}

	assertRepairedRuntimeBehaviour(t, upgraded)
	assertRepairedRuntimeBehaviour(t, fresh)
}

// assertPinnedShapeIsTheOldOne fails if the pinned replay did not actually
// produce the pre-edit schema. Without it the whole test degrades silently into
// a second fresh-install run the moment the pinned commit stops resolving to
// what we think it does — a lane that claims no work looks exactly like a lane
// with no work.
func assertPinnedShapeIsTheOldOne(t *testing.T, db *gorm.DB) {
	t.Helper()

	var nonceNotNull bool
	if err := db.Raw(`
		SELECT a.attnotnull
		  FROM pg_attribute a
		 WHERE a.attrelid = 'public.outbound_canonical_reorg_cases'::regclass
		   AND a.attname = 'evm_nonce_allocation_id'`).Scan(&nonceNotNull).Error; err != nil {
		t.Fatalf("read pinned outbound_canonical_reorg_cases.evm_nonce_allocation_id nullability: %v", err)
	}
	if !nonceNotNull {
		t.Fatal("pinned replay produced a NULLABLE evm_nonce_allocation_id; " +
			"that is the EDITED migration 14, so this test is comparing a fresh install with itself")
	}

	var absenceProofExists bool
	if err := db.Raw(
		`SELECT to_regprocedure('public.xrpl_signed_send_is_provably_absent(uuid, uuid)') IS NOT NULL`,
	).Scan(&absenceProofExists).Error; err != nil {
		t.Fatalf("read pinned xrpl_signed_send_is_provably_absent presence: %v", err)
	}
	if absenceProofExists {
		t.Fatal("pinned replay already has xrpl_signed_send_is_provably_absent; " +
			"that is the EDITED migration 44, so this test is comparing a fresh install with itself")
	}

	var activationJobsExist bool
	if err := db.Raw(`SELECT to_regclass('public.asset_activation_jobs') IS NOT NULL`).
		Scan(&activationJobsExist).Error; err != nil {
		t.Fatalf("read pinned asset_activation_jobs presence: %v", err)
	}
	if !activationJobsExist {
		t.Fatal("pinned replay has no asset_activation_jobs; " +
			"that is the EDITED migration 4, so this test is comparing a fresh install with itself")
	}
}

// assertRepairedRuntimeBehaviour exercises what a catalog row cannot: that the
// runtime role can actually call the XRPL absence proof, and that the obsolete
// activation table is gone. It runs against BOTH databases, because a repair
// that only works on the upgraded one is still a divergence.
func assertRepairedRuntimeBehaviour(t *testing.T, db *gorm.DB) {
	t.Helper()

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtimeDB *gorm.DB) {
		var provablyAbsent bool
		// An unknown withdrawal has no XRPL intent at all, and the function
		// requires at least one — so false is the correct answer, and getting it
		// back proves the function exists, runs, and is EXECUTE-able as runtime.
		if err := runtimeDB.Raw(`
			SELECT public.xrpl_signed_send_is_provably_absent(
				'00000000-0000-0000-0000-0000000000ff'::uuid,
				'00000000-0000-0000-0000-0000000000fe'::uuid)`).
			Scan(&provablyAbsent).Error; err != nil {
			t.Fatalf("runtime call of xrpl_signed_send_is_provably_absent: %v", err)
		}
		if provablyAbsent {
			t.Error("xrpl_signed_send_is_provably_absent returned true for a withdrawal with no XRPL intent; " +
				"that vacuous true would let an unrelated withdrawal be re-signed")
		}
	})

	var activationJobsExist bool
	if err := db.Raw(`SELECT to_regclass('public.asset_activation_jobs') IS NOT NULL`).
		Scan(&activationJobsExist).Error; err != nil {
		t.Fatalf("read asset_activation_jobs presence: %v", err)
	}
	if activationJobsExist {
		t.Error("asset_activation_jobs still exists; migration 66 did not drop it")
	}
}

func startPostgres(t *testing.T) func() {
	t.Helper()

	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start shared postgres: %v", err)
	}
	return cleanup
}

// applyPinnedMigrations reads the pinned commit's own migration files out of git
// and applies every up-migration at or below pinnedThroughVersion in order.
func applyPinnedMigrations(t *testing.T, db *gorm.DB) {
	t.Helper()

	dir := testutil.MigrationsDir(t)
	// --full-tree makes the pathspec repo-root-relative. Without it git resolves
	// it against dir, which is already the migrations directory, and the listing
	// comes back empty.
	listing := git(t, dir, "ls-tree", "--full-tree", "--name-only", pinnedCommit, pinnedMigrationPrefix)

	var names []string
	for _, line := range strings.Split(strings.TrimSpace(listing), "\n") {
		base := path.Base(strings.TrimSpace(line))
		if !strings.HasSuffix(base, ".up.sql") {
			continue
		}
		version, err := migrationVersion(base)
		if err != nil {
			t.Fatal(err)
		}
		if version <= pinnedThroughVersion {
			names = append(names, base)
		}
	}
	if len(names) == 0 {
		t.Fatalf("commit %s has no up-migrations under %s; the pin is wrong or the history was rewritten",
			pinnedCommit, pinnedMigrationPrefix)
	}
	sortByVersion(t, names)

	for _, name := range names {
		body := git(t, dir, "show", pinnedCommit+":"+pinnedMigrationPrefix+name)
		if err := db.Exec(body).Error; err != nil {
			t.Fatalf("apply pinned migration %s: %v", name, err)
		}
	}
	t.Logf("replayed %d pinned migrations from %s", len(names), pinnedCommit[:7])
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// Never skip. A missing pin means this test is not running, and a test
		// that is not running looks exactly like a test that passed.
		t.Fatalf("git %s in %s: %v: %s", strings.Join(args, " "), dir, err, stderr.String())
	}
	return stdout.String()
}

func migrationVersion(name string) (uint64, error) {
	prefix, _, ok := strings.Cut(name, "_")
	if !ok || prefix == "" {
		return 0, fmt.Errorf("migration %q must start with a numeric version followed by underscore", name)
	}
	version, err := strconv.ParseUint(prefix, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("migration %q has invalid numeric version: %w", name, err)
	}
	return version, nil
}

func sortByVersion(t *testing.T, names []string) {
	t.Helper()

	versions := make(map[string]uint64, len(names))
	for _, name := range names {
		version, err := migrationVersion(name)
		if err != nil {
			t.Fatal(err)
		}
		versions[name] = version
	}
	sort.Slice(names, func(i, j int) bool { return versions[names[i]] < versions[names[j]] })
}

func catalogRows(t *testing.T, db *gorm.DB, probe catalogProbe) []string {
	t.Helper()

	rows, err := db.Raw(probe.query).Rows()
	if err != nil {
		t.Fatalf("catalog probe %q: %v", probe.name, err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatalf("scan catalog probe %q: %v", probe.name, err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read catalog probe %q: %v", probe.name, err)
	}
	sort.Strings(out)
	return out
}

// reportDifference prints every row that is on exactly one side, with the side
// it is on. Multiplicity is preserved: a duplicated row is a difference too.
func reportDifference(t *testing.T, name string, fresh, upgraded []string) {
	t.Helper()

	counts := make(map[string]int, len(fresh)+len(upgraded))
	for _, row := range fresh {
		counts[row]++
	}
	for _, row := range upgraded {
		counts[row]--
	}

	var keys []string
	for row, delta := range counts {
		if delta != 0 {
			keys = append(keys, row)
		}
	}
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)

	const maxReported = 25
	t.Errorf("%s: pinned historical upgrade and fresh install differ in %d row(s)", name, len(keys))
	for i, row := range keys {
		if i == maxReported {
			t.Errorf("  ... and %d more", len(keys)-maxReported)
			break
		}
		side := "FRESH ONLY"
		if counts[row] < 0 {
			side = "UPGRADED ONLY"
		}
		t.Errorf("  %s: %s", side, elide(row))
	}
}

// elide keeps a failure readable. A whole plpgsql function body is several
// kilobytes on one line, and two of them buried the three one-line differences
// that mattered the first time this test failed for real.
func elide(row string) string {
	const limit = 300
	if len(row) <= limit {
		return row
	}
	return row[:limit] + fmt.Sprintf(" ... [%d more chars; diff the two definitions to see the change]", len(row)-limit)
}
