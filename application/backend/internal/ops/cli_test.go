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
