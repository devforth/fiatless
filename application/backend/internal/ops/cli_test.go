package ops

import (
	"context"
	"strings"
	"testing"
)

// TestEveryOperatorActionIsReachableFromATerminal.
//
// An audited action that exists only as callable Go is not an operator
// control: nobody can run it. Every action this package exposes must be
// dispatchable by name and must appear in the usage text, so a new one cannot
// be added and left unreachable — which is exactly how approve-xrpl-issuer
// arrived.
func TestEveryOperatorActionIsReachableFromATerminal(t *testing.T) {
	for _, command := range []string{
		"clear-halt",
		"resolve-case",
		"admit-asset",
		"enable-asset",
		"approve-xrpl-issuer",
		"history",
		"history-resume",
		"create-api-key",
		"list-api-keys",
		"revoke-api-key",
		"rotate-api-key",
		"set-rate-limit",
	} {
		if !strings.Contains(Usage, command) {
			t.Errorf("%q is not in the usage text, so an operator cannot discover it", command)
		}
		// Dispatch it with no arguments. An unrecognised command prints the
		// whole usage banner and errors with "unknown command"; a dispatched
		// one fails on its own flags or inputs instead. The error text is the
		// discriminator, because both paths return an error and both write to
		// the output.
		var out strings.Builder
		err := Run(context.Background(), nil, &out, []string{command})
		if err != nil && strings.Contains(err.Error(), "unknown command") {
			t.Errorf("%q has no dispatch arm: %v", command, err)
		}
	}
}

// TestEveryFlagIsInTheUsageText.
//
// Usage is hand-written, and each subcommand declares its flags in its own
// function-local FlagSet, so the two drift silently — and had: the -wallet
// line said "the deposit wallet id printed by history" while the flag itself
// also accepts a main wallet's id. An operator reads Usage, not the source, so
// a flag that never reaches Usage is a control nobody can find.
//
// The flag names come from each subcommand's own -h output, which is the only
// way to reach a FlagSet built inside a run function. That is the same nil-db
// dispatch the test above already relies on: -h is handled during Parse, so no
// runner touches the database.
func TestEveryFlagIsInTheUsageText(t *testing.T) {
	// "history" is absent deliberately: it takes no flags and no FlagSet.
	for _, command := range []string{
		"clear-halt",
		"resolve-case",
		"admit-asset",
		"enable-asset",
		"approve-xrpl-issuer",
		"history-resume",
		"create-api-key",
		"list-api-keys",
		"revoke-api-key",
		"rotate-api-key",
		"set-rate-limit",
	} {
		var out strings.Builder
		_ = Run(context.Background(), nil, &out, []string{command, "-h"})

		found := 0
		for _, line := range strings.Split(out.String(), "\n") {
			// PrintDefaults writes "  -name type" for a flag and indents its
			// description further, with a tab; only the former starts "  -".
			if !strings.HasPrefix(line, "  -") {
				continue
			}
			name := strings.TrimPrefix(strings.TrimSpace(line), "-")
			if cut := strings.IndexByte(name, ' '); cut >= 0 {
				name = name[:cut]
			}
			found++
			// A bool flag's entry ends the line, so accept either terminator;
			// matching the bare name would let -project be satisfied by
			// -project-name.
			if !strings.Contains(Usage, "-"+name+" ") && !strings.Contains(Usage, "-"+name+"\n") {
				t.Errorf("%s -%s is not in the usage text, so an operator cannot discover it", command, name)
			}
		}
		if found == 0 {
			t.Errorf("%s reported no flags; the -h probe stopped working, so this test proved nothing", command)
		}
	}
}
