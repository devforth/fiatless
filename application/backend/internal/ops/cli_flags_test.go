package ops

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Every command the usage lists, as an operator reads it there.
func usageCommands(t *testing.T) []string {
	t.Helper()
	var commands []string
	for _, match := range regexp.MustCompile(`(?m)^  ([a-z]+(?:-[a-z]+)+|[a-z]+)(?:\s|$)`).FindAllStringSubmatch(
		Usage, -1) {
		commands = append(commands, match[1])
	}
	if len(commands) < 10 {
		t.Fatalf("read %d commands from the usage text; its layout moved", len(commands))
	}
	return commands
}

// Flag parsing stops at a stray word, so an unquoted -reason kept its first word and a flag after it was dropped.
func TestEveryCommandRefusesAStrayWord(t *testing.T) {
	for _, command := range usageCommands(t) {
		// main answers migrate before the configuration; its words after the flags are golang-migrate's.
		if command == "migrate" {
			continue
		}
		var out strings.Builder
		err := Run(context.Background(), nil, Dependencies{}, &out, []string{command, "twice"})
		if err == nil || !strings.Contains(err.Error(), command+` takes flags only, and "twice" follows them`) {
			t.Errorf("%s with a stray word returned %v", command, err)
		}
	}
}

// Flag names come from each command's own -h output; Parse answers it, so the nil database is never touched.
func TestEveryFlagIsInTheUsageText(t *testing.T) {
	found := 0
	for _, command := range usageCommands(t) {
		if command == "migrate" {
			continue
		}
		var out strings.Builder
		_ = Run(context.Background(), nil, Dependencies{}, &out, []string{command, "-h"})
		// PrintDefaults writes "  -name type" for a flag and indents its description with a tab.
		for _, flag := range regexp.MustCompile(`(?m)^  -(\S+)`).FindAllStringSubmatch(out.String(), -1) {
			found++
			// Whole words: a bare name would let -nonce match -old-evm-nonce. A bool flag ends its line.
			if !strings.Contains(Usage, " -"+flag[1]+" ") && !strings.Contains(Usage, " -"+flag[1]+"\n") {
				t.Errorf("%s -%s is not in the usage text, so an operator cannot discover it", command, flag[1])
			}
		}
	}
	if found < 25 {
		t.Fatalf("read %d flags; the -h probe stopped working", found)
	}
}

func TestAnUnquotedReasonWritesNothing(t *testing.T) {
	db := testutilDB(t)
	_, err := cliAs(t, db, "recovery-begin", "-recovery-point", "2026-01-01T00:00:00Z", "-operator", "alice",
		"-reason", "checked", "the", "chain", "twice")
	if err == nil || !strings.Contains(err.Error(), `"the" follows them`) {
		t.Fatalf("recovery-begin with an unquoted reason returned %v", err)
	}
	var recoveries, audits int64
	if err := db.Raw(`SELECT (SELECT count(*) FROM recovery_holds), (SELECT count(*) FROM audit_events)`).
		Row().Scan(&recoveries, &audits); err != nil {
		t.Fatal(err)
	}
	if recoveries != 0 || audits != 0 {
		t.Fatalf("the refused command wrote %d recoveries and %d audit rows", recoveries, audits)
	}
}

// A console key's identity is "operator:<key>"; a terminal's operator never records as one.
func TestATerminalOperatorNeverRecordsAsAConsoleKey(t *testing.T) {
	db := testutilDB(t)
	const key = "operator:key-1"
	for _, args := range [][]string{
		{"recovery-begin", "-recovery-point", time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)},
	} {
		if out, err := cliAs(t, db, append(args, "-operator", key, "-reason", "checked on the explorer")...); err != nil {
			t.Fatalf("%s: %v\n%s", args[0], err, out)
		}
	}
	var actors []string
	if err := db.Raw(`SELECT actor_id FROM audit_events ORDER BY actor_id`).Scan(&actors).Error; err != nil {
		t.Fatal(err)
	}
	if len(actors) < 1 {
		t.Fatalf("the commands wrote %d audit rows, want one each", len(actors))
	}
	for _, actor := range actors {
		if actor != "cli:"+key {
			t.Errorf("an audit row records %q, want the terminal's cli:%s", actor, key)
		}
	}
}

func cliAs(t *testing.T, db *gorm.DB, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = Run(context.Background(), runtime, Dependencies{}, &out, args)
	})
	return out.String(), err
}
