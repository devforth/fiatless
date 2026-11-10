package ops

import (
	"context"
	"strings"
	"testing"
)

// A restart keeps the old environment, so a changed credential never reaches the api.
func TestTheUsageSaysACredentialChangeRecreatesTheAPI(t *testing.T) {
	if usage := strings.Join(strings.Fields(Usage), " "); !strings.Contains(usage,
		"editing that variable and recreating the api with the new environment") {
		t.Fatal("the usage text does not say a credential change needs the api recreated")
	}
}

func TestEveryOperatorActionIsReachableFromATerminal(t *testing.T) {
	for _, command := range []string{
		"clear-halt",
		"resolve-case",
		"supersede-reorg-case",
		"settle-payout",
		"fail-payout",
		"fail-spent-payout",
		"settle-spent-payout",
		"resolve-arrival",
		"payment-arrivals",
		"resolve-payment-arrivals",
		"admit-asset",
		"enable-asset",
		"enable-asset-deposit",
		"enable-asset-withdraw",
		"bind-treasury",
		"set-sweep-policy",
		"remove-sweep-policy",
		"approve-xrpl-issuer",
		"history",
		"history-resume",
		"recovery-begin",
		"recovery-status",
		"recovery-match-payout",
		"recovery-record-outflow",
		"recovery-index-floor",
		"recovery-accept",
		"reanchor",
	} {
		if !strings.Contains(Usage, command) {
			t.Errorf("%q is not in the usage text, so an operator cannot discover it", command)
		}
		// The error text discriminates: an unknown command says "unknown command", a dispatched one fails on its flags.
		var out strings.Builder
		err := Run(context.Background(), nil, nil, &out, []string{command})
		if err != nil && strings.Contains(err.Error(), "unknown command") {
			t.Errorf("%q has no dispatch arm: %v", command, err)
		}
	}
}

// Flag names come from each subcommand's -h output; Parse handles -h, so the nil db is never touched.
func TestEveryFlagIsInTheUsageText(t *testing.T) {
	// "history" is absent deliberately: it takes no flags and no FlagSet.
	for _, command := range []string{
		"clear-halt",
		"resolve-case",
		"supersede-reorg-case",
		"settle-payout",
		"fail-payout",
		"fail-spent-payout",
		"settle-spent-payout",
		"resolve-arrival",
		"payment-arrivals",
		"resolve-payment-arrivals",
		"admit-asset",
		"enable-asset",
		"enable-asset-deposit",
		"enable-asset-withdraw",
		"bind-treasury",
		"set-sweep-policy",
		"remove-sweep-policy",
		"approve-xrpl-issuer",
		"history-resume",
		"recovery-begin",
		"recovery-match-payout",
		"recovery-record-outflow",
		"recovery-index-floor",
		"recovery-accept",
		"reanchor",
	} {
		var out strings.Builder
		_ = Run(context.Background(), nil, nil, &out, []string{command, "-h"})

		found := 0
		for _, line := range strings.Split(out.String(), "\n") {
			// PrintDefaults writes "  -name type" for a flag and indents its description with a tab.
			if !strings.HasPrefix(line, "  -") {
				continue
			}
			name := strings.TrimPrefix(strings.TrimSpace(line), "-")
			if cut := strings.IndexByte(name, ' '); cut >= 0 {
				name = name[:cut]
			}
			found++
			// Either terminator (a bool flag ends the line); a bare name would let -project match -project-name.
			if !strings.Contains(Usage, "-"+name+" ") && !strings.Contains(Usage, "-"+name+"\n") {
				t.Errorf("%s -%s is not in the usage text, so an operator cannot discover it", command, name)
			}
		}
		if found == 0 {
			t.Errorf("%s reported no flags; the -h probe stopped working, so this test proved nothing", command)
		}
	}
}
