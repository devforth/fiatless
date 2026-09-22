package schemaupgrade

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// This schema refuses in two ways and a test can pin either: a plpgsql RAISE,
// identified by the function and the line Postgres reports in the error's WHERE,
// and a named table constraint, identified by its name. Everything else a test
// can assert -- "err != nil", a bare SQLSTATE -- is satisfied by a typo.
//
// What this measures is REACH, not assertion: an arm counts here if the suite
// provoked it at all, whether or not the test then said which arm it expected.
// That is deliberately the weaker of the two numbers and it is the one that can
// be measured automatically. Its value is the complement -- an arm the suite
// never reaches cannot possibly be asserted, so the 399 unreached arms are
// provably unproven, and FIATLESS_REFUSAL_REPORT names every one of them.
//
// The stronger number -- of the refusals a test DOES observe, how many name the
// arm -- is what TestEveryRefusalAssertionNamesWhatRefused and its budget file
// hold. The two are complementary and neither substitutes for the other.
//
// It does not run inside an ordinary `go test ./...`: the log it reads is
// written by every OTHER package's test binary, and those are separate processes
// in an unspecified order. scripts/ci/refusal-arms.sh runs the suite first and
// this second.
//
// KNOWN BLIND SPOT, and it is not small. The observer is gorm's Logger.Trace,
// which gorm calls per STATEMENT. A DEFERRABLE INITIALLY DEFERRED trigger fires
// at COMMIT, and when a test uses db.Transaction(...) the commit error is
// returned by gorm's wrapper without ever passing through Trace. Those refusals
// are invisible here.
//
// Measured, not suspected: validate_project_asset_posting_reference is one such
// trigger, this instrument recorded 3 of its arms (110, 317, 352), and
// internal/repositories/outbound_execution_prerequisites_test.go demonstrably
// reaches six more by itself. So the figures below are a LOWER bound, and the
// bound is worst exactly where it matters -- the settlement guards are the
// deferred ones.
//
// Closing it means wrapping the gorm ConnPool so the TxCommitter records the
// commit error, roughly sixty lines, touching how all 69 packages open a
// database. Until then, read a low number as "at most this much is unreached",
// never as "this much is reached".
func TestRefusalArmCoverage(t *testing.T) {
	log := os.Getenv("FIATLESS_REFUSAL_RECONCILE")
	if log == "" {
		t.Skip("set FIATLESS_REFUSAL_RECONCILE to a log written by a full suite run " +
			"under FIATLESS_REFUSAL_LOG; scripts/ci/refusal-arms.sh does both")
	}

	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	inventory, constraints, schemaFunctions := schemaRefusalInventory(t, db)
	observedArms, observedConstraints := observedRefusals(t, log)

	// Before counting anything: an arm the suite raised in a function this
	// schema declares must exist in the inventory at that line. If it does not,
	// the line-numbering model is wrong and the coverage figure below is fiction
	// rather than low.
	//
	// An arm in a function the schema does NOT declare is a different thing: a
	// few tests CREATE a trigger function of their own to prove the machinery
	// around it. Those are counted and reported, never silently dropped.
	var misnumbered []string
	fixtureArms := 0
	for arm := range observedArms {
		if inventory[arm] {
			continue
		}
		if function, _, _ := strings.Cut(arm, ":"); !schemaFunctions[function] {
			fixtureArms++
			delete(observedArms, arm)
			continue
		}
		misnumbered = append(misnumbered, arm)
	}
	if len(misnumbered) > 0 {
		sort.Strings(misnumbered)
		t.Fatalf("the suite raised %d arms in schema functions that the inventory "+
			"places at other lines, so the inventory does not describe this "+
			"schema: %s", len(misnumbered),
			strings.Join(misnumbered[:min(5, len(misnumbered))], ", "))
	}

	coveredArms := len(observedArms)
	coveredConstraints := 0
	for name := range observedConstraints {
		if constraints[name] {
			coveredConstraints++
		}
	}

	t.Logf("RAISE arms reached: %d of %d. Named constraints reached: %d of %d. "+
		"(%d arms raised by functions the tests themselves created, not counted.)",
		coveredArms, len(inventory), coveredConstraints, len(constraints), fixtureArms)

	// Grow-only. A refactor that deletes a test is free to lower reach; it just
	// has to say so by editing this file, in a diff a reviewer sees.
	//
	// Measured 2026-09-22 under -p 4: 163 of 546 arms and 124 of 1195
	// constraints, up from 147/121 when the instrument landed -- the eighteen
	// arms added that day to the withdrawal asset guard and the ledger posting
	// guard moved it by sixteen. The floors sit under those because the suite has
	// timing-dependent paths -- a lease that expires, a contended claim -- whose
	// refusal is real but not guaranteed on every run. A floor AT the measured
	// value would go red on scheduling noise and be raised to make it green,
	// which is how a ratchet becomes a rubber stamp.
	const (
		armFloor        = 155
		constraintFloor = 118
	)
	if coveredArms < armFloor {
		t.Errorf("RAISE arms reached fell to %d, below the recorded %d",
			coveredArms, armFloor)
	}
	if coveredConstraints < constraintFloor {
		t.Errorf("constraints reached fell to %d, below the recorded %d",
			coveredConstraints, constraintFloor)
	}

	if report := os.Getenv("FIATLESS_REFUSAL_REPORT"); report != "" {
		writeUnprovenReport(t, report, inventory, observedArms, constraints, observedConstraints)
	}
}

// raiseLine matches a RAISE that can actually fail: RAISE EXCEPTION, and the
// bare `RAISE;` re-raise inside an exception handler. RAISE NOTICE and friends
// never reach a client as an error and are not arms.
var raiseLine = regexp.MustCompile(`(?i)^\s*RAISE\s*(EXCEPTION\b|;)`)

// schemaRefusalInventory reads what this schema can refuse with, from the
// catalog rather than the migration text: CREATE OR REPLACE across 32
// migrations means the text says what was written and the catalog says what is
// live.
//
// Unique INDEXES are inventoried alongside pg_constraint rows. A partial unique
// index is not a constraint, but Postgres reports its violation as "unique
// constraint" and fills ConstraintName, so a test pinning one would otherwise
// count as an arm the inventory had never heard of.
func schemaRefusalInventory(t *testing.T, db *gorm.DB) (map[string]bool, map[string]bool, map[string]bool) {
	t.Helper()

	var functions []struct {
		Name string `gorm:"column:proname"`
		Body string `gorm:"column:prosrc"`
	}
	if err := db.Raw(`
		SELECT p.proname, p.prosrc
		  FROM pg_proc AS p
		  JOIN pg_namespace AS n ON n.oid = p.pronamespace
		  JOIN pg_language AS l ON l.oid = p.prolang
		 WHERE n.nspname = 'public' AND l.lanname = 'plpgsql'
	`).Scan(&functions).Error; err != nil {
		t.Fatalf("read the plpgsql function bodies: %v", err)
	}

	arms, schemaFunctions := map[string]bool{}, map[string]bool{}
	for _, function := range functions {
		schemaFunctions[function.Name] = true
		for index, line := range strings.Split(function.Body, "\n") {
			if raiseLine.MatchString(line) {
				// Postgres numbers a function body from 1 at the first line of
				// prosrc, which is the line after the opening dollar quote.
				arms[fmt.Sprintf("%s:%d", function.Name, index+1)] = true
			}
		}
	}

	var names []string
	if err := db.Raw(`
		SELECT c.conname AS name
		  FROM pg_constraint AS c
		  JOIN pg_namespace AS n ON n.oid = c.connamespace
		 WHERE n.nspname = 'public' AND c.contype IN ('c', 'u', 'f', 'x')
		UNION
		SELECT i.relname
		  FROM pg_index AS x
		  JOIN pg_class AS i ON i.oid = x.indexrelid
		  JOIN pg_class AS tbl ON tbl.oid = x.indrelid
		  JOIN pg_namespace AS n ON n.oid = tbl.relnamespace
		 WHERE n.nspname = 'public' AND x.indisunique
	`).Scan(&names).Error; err != nil {
		t.Fatalf("read the constraint inventory: %v", err)
	}
	constraints := map[string]bool{}
	for _, name := range names {
		constraints[name] = true
	}

	if len(arms) < 100 || len(constraints) < 100 {
		t.Fatalf("inventory holds %d RAISE arms and %d constraints; the catalog "+
			"query stopped seeing the schema, so any coverage figure is fiction",
			len(arms), len(constraints))
	}
	return arms, constraints, schemaFunctions
}

func observedRefusals(t *testing.T, path string) (map[string]bool, map[string]bool) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open the refusal log: %v", err)
	}
	defer file.Close()

	arms, constraints := map[string]bool{}, map[string]bool{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lines := 0
	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), "\t")
		if len(fields) < 4 {
			continue
		}
		lines++
		if name := fields[1]; name != "" {
			constraints[name] = true
		}
		if arm := armOf(fields[2]); arm != "" {
			arms[arm] = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read the refusal log: %v", err)
	}
	// An empty or truncated log reads exactly like a suite that provoked no
	// refusal, and the coverage figure would be a confident zero.
	if lines < 100 {
		t.Fatalf("the refusal log holds %d records; a full suite run provokes "+
			"hundreds, so this log is partial and its coverage figure is fiction",
			lines)
	}
	return arms, constraints
}

// whereArm parses what Postgres puts in a PgError's WHERE for a plpgsql RAISE:
// `PL/pgSQL function public.protect_x() line 8 at RAISE`, sometimes with a
// schema qualifier and argument types, sometimes several frames separated by
// newlines -- the FIRST frame is the one that raised.
var whereArm = regexp.MustCompile(`PL/pgSQL function ([^(]+)\([^)]*\) line (\d+) at RAISE`)

func armOf(where string) string {
	match := whereArm.FindStringSubmatch(where)
	if match == nil {
		return ""
	}
	name := match[1]
	if index := strings.LastIndex(name, "."); index >= 0 {
		name = name[index+1:]
	}
	line, err := strconv.Atoi(match[2])
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s:%d", name, line)
}

func writeUnprovenReport(
	t *testing.T, path string,
	inventory, arms, constraints, observedConstraints map[string]bool,
) {
	t.Helper()
	var lines []string
	for arm := range inventory {
		if !arms[arm] {
			lines = append(lines, "arm\t"+arm)
		}
	}
	for name := range constraints {
		if !observedConstraints[name] {
			lines = append(lines, "constraint\t"+name)
		}
	}
	sort.Strings(lines)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write the unproven report: %v", err)
	}
}
