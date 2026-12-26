package guards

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

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Measures reach, not assertion. Blind spot: a deferred trigger's refusal returned at COMMIT by
// db.Transaction never passes gorm's Logger.Trace, so the figures are a lower bound.
func TestRefusalArmCoverage(t *testing.T) {
	log := os.Getenv("FIATLESS_REFUSAL_RECONCILE")
	if log == "" {
		t.Skip("set FIATLESS_REFUSAL_RECONCILE to a log written by a full suite run " +
			"under FIATLESS_REFUSAL_LOG; scripts/ci/refusal-arms.sh does both")
	}

	db := testutil.NewPostgresDB(t)

	inventory, constraints, schemaFunctions := schemaRefusalInventory(t, db)
	observedArms, observedConstraints := observedRefusals(t, log)

	// An arm raised but not inventoried means the line model is wrong; test-made functions are skipped.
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

	// Grow-only floors, set below the measured reach because some refusals depend on timing; lowered only when what
	// the suite reached left with its code (the old sweep engine's tests, W10f; the payout reorg cases' writers, W50;
	// the family guards' five single-send arms, now one, W52B; the nonce proof retirements, the label guards of the
	// signed intents and the version of a ledger account, migrations 236, 238 and 240; the 28 arms of the guards that
	// became reject_mutation's triggers, now its one, W53).
	const (
		armFloor        = 128
		constraintFloor = 95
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

// RAISE EXCEPTION and the bare re-raise; RAISE NOTICE never reaches a client as an error.
var raiseLine = regexp.MustCompile(`(?i)^\s*RAISE\s*(EXCEPTION\b|;)`)

// Unique indexes count too: Postgres reports a partial unique index's violation as a named constraint.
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
				// Postgres numbers from 1 at prosrc's first line, the one after the opening dollar quote.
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
	if lines < 100 {
		t.Fatalf("the refusal log holds %d records; a full suite run provokes "+
			"hundreds, so this log is partial and its coverage figure is fiction",
			lines)
	}
	return arms, constraints
}

// e.g. `PL/pgSQL function public.protect_x() line 8 at RAISE`; with several frames the first raised.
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
