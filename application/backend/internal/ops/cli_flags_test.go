package ops

import (
	"context"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Every command the usage lists, as an operator reads it there.
func usageCommands(t *testing.T) []string {
	t.Helper()
	var commands []string
	for _, match := range regexp.MustCompile(`(?m)^  ([a-z]+(?:-[a-z]+)+|[a-z]+)(?:\s|$)`).FindAllStringSubmatch(
		Usage, -1) {
		commands = append(commands, match[1])
	}
	if len(commands) < 33 {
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

// The commands that took -chain take -network, and an old script's -chain is refused with the new name.
func TestAnOldChainFlagIsRefusedWithItsNewName(t *testing.T) {
	renamed := []string{"admit-asset", "approve-xrpl-issuer", "enable-asset", "bind-treasury", "reanchor",
		"evm-untraceable-pass", "solana-unreadable-check", "recovery-record-outflow", "recovery-index-floor"}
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
	_, err := cliAs(t, db, "hold-payout-sends", "-operator", "alice", "-reason", "checked", "the", "chain", "twice")
	if err == nil || !strings.Contains(err.Error(), `"the" follows them`) {
		t.Fatalf("hold-payout-sends with an unquoted reason returned %v", err)
	}
	var holds, audits int64
	if err := db.Raw(`SELECT (SELECT count(*) FROM payout_send_holds), (SELECT count(*) FROM audit_events)`).
		Row().Scan(&holds, &audits); err != nil {
		t.Fatal(err)
	}
	if holds != 0 || audits != 0 {
		t.Fatalf("the refused command wrote %d holds and %d audit rows", holds, audits)
	}
}

// F23: a console key's identity is "operator:<key>"; a terminal's operator never records as one.
func TestATerminalOperatorNeverRecordsAsAConsoleKey(t *testing.T) {
	db := testutilDB(t)
	const key = "operator:key-1"
	checkpoint, _ := haltedCheckpoint(t, db)
	network, asset := seedTronNetwork(t, db)
	payout := seedQueuedPayout(t, db, network, asset, 2*PayoutOverdueAfter)
	attention := seedAttentionCase(t, db)
	for _, args := range [][]string{
		{"clear-halt", "-checkpoint", checkpoint.String()},
		{"fail-payout", "-withdrawal", payout.String()},
		{"resolve-case", "-case", attention.CaseID.String(), "-outcome", CaseResolved, "-code", "confirmed_on_chain"},
	} {
		if out, err := cliAs(t, db, append(args, "-operator", key, "-reason", "checked on the explorer")...); err != nil {
			t.Fatalf("%s: %v\n%s", args[0], err, out)
		}
	}
	var actors []string
	if err := db.Raw(`SELECT actor_id FROM audit_events ORDER BY actor_id`).Scan(&actors).Error; err != nil {
		t.Fatal(err)
	}
	if len(actors) < 3 {
		t.Fatalf("the doors wrote %d audit rows, want one each", len(actors))
	}
	for _, actor := range actors {
		if actor != "cli:"+key {
			t.Errorf("an audit row records %q, want the terminal's cli:%s", actor, key)
		}
	}
}
