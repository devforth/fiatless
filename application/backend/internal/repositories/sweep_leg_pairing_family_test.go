package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// TestLegPairingIsFamilyAware proves migration 39 landed and that the pairing no
// longer folds case unconditionally.
//
// The bug it replaced was invisible in the ordinary way: lower() on BOTH sides is
// symmetric, so every valid pairing still matched and every test passed. What it
// silently changed was the MEANING -- a case-insensitive comparison over an
// address space where case is significant. This asserts the shape of the fix
// rather than a behaviour, because the behaviour it prevents needs two valid
// base58check addresses differing only in case, which is not constructible.
func TestLegPairingIsFamilyAware(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := expiredUnsentFunctionBody(t, db, "validate_new_evm_sweep_leg_execution")
	if body == "" {
		t.Fatal("the leg execution validator is missing")
	}
	if !strings.Contains(body, "folds_case") {
		t.Fatalf("the pairing does not branch on the family:\n%s", body)
	}
	// Both families must be named, and an unknown one must be refused rather
	// than defaulted -- defaulting to the EVM fold is the original bug.
	for _, needle := range []string{"'eip155'", "'tron'", "does not support namespace"} {
		if !strings.Contains(body, needle) {
			t.Fatalf("the validator does not handle %s", needle)
		}
	}
	// The plan addresses must be read UNFOLDED. Reading them folded is what made
	// the comparison lossy no matter how the other side was written.
	if strings.Contains(body, "SELECT lower(plan.source_address)") {
		t.Fatal("the plan addresses are still read case-folded")
	}
	// Every surviving lower() must be inside a CASE guarded by folds_case. A bare
	// one would be the same bug in a new place.
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.Contains(trimmed, "lower(") || strings.HasPrefix(trimmed, "--") {
			continue
		}
		if !strings.Contains(trimmed, "CASE WHEN folds_case") {
			t.Fatalf("an unguarded case fold survives: %s", trimmed)
		}
	}
}

// TestLegPairingStillEnforcesBothDirections is the guard on the restatement.
//
// CREATE OR REPLACE swaps the WHOLE function body, so a migration that restates
// half of it silently deletes the other half. Migration 39 exists only to change
// four comparisons; everything else must survive verbatim, and the ordering rule
// below is the one whose loss would be most expensive -- without it a token
// transfer can be created before its gas top-up settles, so it reverts with the
// fee spent and nothing swept.
func TestLegPairingStillEnforcesBothDirections(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	body := expiredUnsentFunctionBody(t, db, "validate_new_evm_sweep_leg_execution")

	for name, needle := range map[string]string{
		"the token transfer direction": "must run from the planned source to the planned treasury",
		"the gas top-up direction":     "must run from the planned treasury to the planned source",
		"the settled-top-up ordering":  "requires its gas top-up to be settled first",
		"the two-leg requirement":      "gas top-up requires a two-leg plan",
		"the unowned-start guard":      "must start queued and unowned",
		"the active-plan pairing":      "must match its active exact reserved plan",
		"the missing-plan guard":       "references no ERC-20 plan",
	} {
		if !strings.Contains(body, needle) {
			t.Fatalf("migration 39 dropped %s", name)
		}
	}
	// The settled-top-up count must still be an equality against exactly one.
	// `>= 1` would admit a duplicate top-up, and `<> 0` would admit any number.
	if !strings.Contains(body, "settled_top_up_count <> 1") {
		t.Fatalf("the settled top-up count is no longer exactly one:\n%s", body)
	}
}
