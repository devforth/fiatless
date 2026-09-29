package schemaupgrade

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const consolidationReleaseSlug = "_a_consolidation_that_can_never_land_releases_its_coins."

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestConsolidationReleaseRollbackRestoresEachPriorDefinition(t *testing.T) {
	name := func(direction string) string {
		matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t),
			"*"+consolidationReleaseSlug+direction+".sql"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("the consolidation release %s migration: %v %v", direction, matches, err)
		}
		return filepath.Base(matches[0])
	}
	up, down := name("up"), name("down")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	upText, downText := migrationText(t, up), migrationText(t, down)
	earlier := upMigrationsBefore(t, version)
	prior := func(find func(string) string) string {
		for index := len(earlier) - 1; index >= 0; index-- {
			if found := find(migrationText(t, earlier[index])); found != "" {
				return found
			}
		}
		return ""
	}

	const guard = "reject_release_of_signed_bitcoin_reservation"
	before := prior(func(text string) string { return functionDefinition(t, text, guard) })
	if before == "" {
		t.Fatalf("no migration before %s defines public.%s", up, guard)
	}
	if functionDefinition(t, upText, guard) == before {
		t.Errorf("%s restates public.%s without changing it", up, guard)
	}
	if restored := functionDefinition(t, downText, guard); restored != before {
		t.Errorf("the rollback does not restore public.%s as it was:\n%s", guard, restored)
	}

	for _, statement := range []*regexp.Regexp{
		regexp.MustCompile(`(?m)^\s*ADD CONSTRAINT uq_bitcoin_sweep_broadcast_attempts_intent UNIQUE \(sweep_intent_id\);`),
		regexp.MustCompile(`(?m)^COMMENT ON TABLE public\.bitcoin_sweep_broadcast_attempts IS '[^']*';`),
	} {
		was := prior(func(text string) string { return collapseSpace(statement.FindString(text)) })
		if was == "" {
			t.Fatalf("no migration before %s holds %s", up, statement)
		}
		if strings.Contains(collapseSpace(upText), was) {
			t.Errorf("%s leaves %q in place", up, was)
		}
		if !strings.Contains(collapseSpace(downText), was) {
			t.Errorf("the rollback does not restore %q", was)
		}
	}
	for _, dropped := range []string{
		"DROP INDEX public.uq_bitcoin_sweep_broadcast_attempts_open;",
		"DROP INDEX public.idx_bitcoin_sweep_broadcast_attempts_intent;",
	} {
		if !strings.Contains(downText, dropped) {
			t.Errorf("the rollback leaves behind what %q drops", dropped)
		}
	}
}
