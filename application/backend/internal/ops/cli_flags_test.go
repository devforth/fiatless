package ops

import (
	"context"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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
	if len(commands) < 20 {
		t.Fatalf("read %d commands from the usage text; its layout moved", len(commands))
	}
	return commands
}

// F22: flag parsing stops at a stray word, so an unquoted -reason kept its first word and a flag after it was dropped.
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

// The commands that took -chain take -network, as a new one does, and an old script's -chain is refused with the new
// name.
func TestAnOldChainFlagIsRefusedWithItsNewName(t *testing.T) {
	renamed := []string{"approve-xrpl-issuer", "reanchor", "evm-untraceable-pass", "solana-unreadable-check",
		"recovery-record-outflow", "recovery-index-floor", "raise-deposit-index"}
	for _, command := range usageCommands(t) {
		if command == "migrate" {
			continue
		}
		want := "flag provided but not defined: -chain"
		if slices.Contains(renamed, command) {
			want = command + " takes -network, the network's id, where it took -chain; nothing was changed"
		}
		err := Run(context.Background(), nil, Dependencies{}, io.Discard, []string{command, "-chain", uuid.NewString()})
		if err == nil || err.Error() != want {
			t.Errorf("%s -chain returned %v, want %q", command, err, want)
		}
	}
	if strings.Contains(Usage, "-chain") || strings.Count(Usage, "-network <uuid>") != len(renamed) {
		t.Errorf("the usage names -chain, or -network on other than the %d renamed commands", len(renamed))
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

// F23: a console key's identity is "operator:<key>"; a terminal's operator never records as one.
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
