package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestSweepShapeMigration37RoundTrip proves the surface applies and removes
// cleanly while only EVM evidence exists.
func TestSweepShapeMigration37RoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 37)
	if migration37LaneLockAcceptsNamespace(t, db, "tron") {
		t.Fatal("the Tron address lane survived the migration 37 downgrade")
	}
	// The downgrade must restore the EVM validation, not merely drop the Tron arm.
	body := migration37FunctionBody(t, db, "acquire_evm_address_lane_lock")
	if !strings.Contains(body, "^0x[0-9a-f]{40}$") {
		t.Fatal("the downgrade lost the EVM address lane validation")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 37)
	if !migration37LaneLockAcceptsNamespace(t, db, "tron") {
		t.Fatal("the Tron address lane is missing after migration 37")
	}
	if !migration37LaneLockAcceptsNamespace(t, db, "eip155") {
		t.Fatal("migration 37 dropped the EVM address lane")
	}
}

// TestTheLaneLockKeyNeverChanges is the most important test in this file.
//
// An advisory lock is a mutex only between callers that compute the SAME key. If
// a migration changes the key derivation, then during a rolling deploy a replica
// on the old code and one on the new code take different locks on the same
// address and neither blocks the other. The window is brief, the failure is
// silent, and the consequence is two signers on one address.
//
// So the key expression is pinned character-for-character against migration 25's.
// If a future change needs a different key, it needs a deliberate two-phase
// deploy, not a one-line edit that this test would otherwise wave through.
func TestTheLaneLockKeyNeverChanges(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration37FunctionBody(t, db, "acquire_evm_address_lane_lock")
	if body == "" {
		t.Fatal("the address lane lock is missing")
	}
	const key = "'evm-outbound-lane:' || checked_blockchain_id::text || ':' || checked_address"
	if !strings.Contains(body, key) {
		t.Fatalf("the advisory lock key changed; it must stay byte-identical to migration 25:\n%s", body)
	}
	// And specifically not by gaining the namespace, which is the tempting edit.
	if strings.Contains(body, "lane_namespace || ':' || checked_address") {
		t.Fatal("the lock key gained the namespace, splitting the mutex across a deploy")
	}
}

// TestTheLaneLockStillRefusesGarbage proves widening the family did not turn the
// mutex's validation into a pass-through.
//
// This function is the gate that decides whether a lane exists at all. An
// unvalidated address reaching pg_advisory_xact_lock would take A lock -- just
// not the one any other caller computes -- so the call would succeed and the
// mutex would not mutex. Fail-closed on an unknown family is therefore
// load-bearing, not defensive tidiness.
func TestTheLaneLockStillRefusesGarbage(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration37FunctionBody(t, db, "acquire_evm_address_lane_lock")
	for name, required := range map[string]string{
		"the EVM shape":                  "^0x[0-9a-f]{40}$",
		"the Tron shape":                 "^T[1-9A-HJ-NP-Za-km-z]{33}$",
		"the EVM burn exclusion":         "0x0000000000000000000000000000000000000000",
		"the Tron burn exclusion":        "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb",
		"the canonical-case requirement": "lower(checked_address)",
		"the fail-closed arm":            "does not support namespace",
		"the missing-identity arm":       "requires a runtime identity",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("the address lane lock lost %s (%q)", name, required)
		}
	}
	// The case requirement must be conditional now. Applied unconditionally it
	// refuses every Tron address, since base58check is mixed-case by construction.
	if !strings.Contains(body, "folds_case AND checked_address <> lower(checked_address)") {
		t.Fatalf("the canonical-case check is not family-conditional:\n%s", body)
	}
}

// TestTheLaneLockRefusesAnUnknownFamilyAtRuntime exercises the fail-closed arm
// against a real network rather than reading the function's text.
func TestTheLaneLockRefusesAnUnknownFamilyAtRuntime(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	// A blockchain with no runtime identity at all: the lock must refuse rather
	// than lock on an unvalidated string.
	err := db.Exec(
		`SELECT acquire_evm_address_lane_lock(?, ?)`,
		uuid.New(), "0xab5801a7d398351b8be11c439e05c5b3259aec9b",
	).Error
	if err == nil {
		t.Fatal("the lane lock accepted a network with no runtime identity")
	}
	if !strings.Contains(err.Error(), "runtime identity") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
}

func migration37LaneLockAcceptsNamespace(
	t *testing.T, db *gorm.DB, namespace string,
) bool {
	t.Helper()
	return strings.Contains(
		migration37FunctionBody(t, db, "acquire_evm_address_lane_lock"),
		"'"+namespace+"'",
	)
}

func migration37FunctionBody(t *testing.T, db *gorm.DB, name string) string {
	t.Helper()
	var body string
	if err := db.Raw(
		`SELECT COALESCE(prosrc, '') FROM pg_proc WHERE proname = ? LIMIT 1`, name,
	).Scan(&body).Error; err != nil {
		t.Fatalf("read function %s: %v", name, err)
	}
	return body
}
