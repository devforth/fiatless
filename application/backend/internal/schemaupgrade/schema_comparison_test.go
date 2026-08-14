package schemaupgrade

import (
	"bytes"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// pinnedMigrationPrefix is the repository path the pinned files live under.
const pinnedMigrationPrefix = "application/backend/migrations/"

func startPostgres(t *testing.T) func() {
	t.Helper()

	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start shared postgres: %v", err)
	}
	return cleanup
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
// The parameters are named for the two databases the only caller actually passes,
// in that order. They used to be `fresh, upgraded`, from a time when a second
// equivalence test called this too — and by then the labels had drifted into being
// exactly inverted: the caller passes the AUDITED replay first, which printed as
// "FRESH ONLY", and the freshly installed compact baseline second, which printed as
// "UPGRADED ONLY". The rows were right and the names sent you to the wrong database.
func reportDifference(t *testing.T, name string, audited, compact []string) {
	t.Helper()

	counts := make(map[string]int, len(audited)+len(compact))
	for _, row := range audited {
		counts[row]++
	}
	for _, row := range compact {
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
	t.Errorf("%s: the audited stream and the frozen compact baseline differ in %d row(s)", name, len(keys))
	for i, row := range keys {
		if i == maxReported {
			t.Errorf("  ... and %d more", len(keys)-maxReported)
			break
		}
		side := "AUDITED ONLY"
		if counts[row] < 0 {
			side = "COMPACT ONLY"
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
