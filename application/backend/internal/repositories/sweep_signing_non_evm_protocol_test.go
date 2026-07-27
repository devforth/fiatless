package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// TestSweepSigningMigration35RoundTrip proves the surface applies and removes
// cleanly while only EVM signing evidence exists.
func TestSweepSigningMigration35RoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 35)
	if migration35ColumnIsNullable(t, db, "evm_sweep_nonce_allocations", "nonce") {
		t.Fatal("a nullable sweep nonce survived the migration 35 downgrade")
	}
	if migration35ProtocolAccepted(t, db, "tron") {
		t.Fatal("the tron intent protocol survived the downgrade")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 35)
	if !migration35ColumnIsNullable(t, db, "evm_sweep_nonce_allocations", "nonce") {
		t.Fatal("the sweep nonce is not nullable after migration 35")
	}
	for _, protocol := range []string{"evm", "tron"} {
		if !migration35ProtocolAccepted(t, db, protocol) {
			t.Fatalf("intent protocol %q missing after migration 35", protocol)
		}
	}
}

// TestSignedIntentAllocationStaysMandatory pins the hazard that would defeat a
// commit-time barrier without any error.
//
// assert_evm_sweep_broadcast_state_consistency reaches the signed intent through
// an INNER JOIN on evm_sweep_nonce_allocation_id and then does
// `IF NOT FOUND THEN RETURN`. Make that column nullable and the barrier exits
// SUCCESSFULLY having enforced nothing: not exactly-one-signed-intent, not the
// mandatory initial broadcast attempt, not the settled/confirmed pairing. A leg
// could reach 'settled' with no proof it ever reached a chain.
func TestSignedIntentAllocationStaysMandatory(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	if migration35ColumnIsNullable(
		t, db, "evm_sweep_signed_transaction_intents", "evm_sweep_nonce_allocation_id",
	) {
		t.Fatal("the signed intent's nonce allocation became nullable, defeating the broadcast barrier")
	}
}

// TestNonceRequiredExactlyWhenTheProtocolHasOne proves relaxing NOT NULL did not
// let an EVM allocation lose its replay fence. `nonce NUMERIC` merely being
// nullable would permit exactly that, silently.
func TestNonceRequiredExactlyWhenTheProtocolHasOne(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	definition := migration35ConstraintDef(
		t, db, "evm_sweep_nonce_allocations",
		"ck_evm_sweep_nonce_allocations_nonce_by_shape")
	if definition == "" {
		t.Fatal("the nonce-by-shape constraint is missing")
	}
	// Both directions must be asserted: an EVM address requires a nonce, and a
	// non-EVM address forbids one.
	if !strings.Contains(definition, "IS NOT NULL") ||
		!strings.Contains(definition, "IS NULL") {
		t.Fatalf("nonce-by-shape does not bind both directions: %s", definition)
	}
}

// TestSignedIntentGuardKeptItsStaleWorkerCheck is a regression on the migration
// itself.
//
// A CREATE OR REPLACE FUNCTION replaces the WHOLE body. Restating only the half
// that needed changing would silently delete the guard that refuses an intent
// created by a stale, expired or non-signing worker — the fence that stops a
// replaced replica from signing.
func TestSignedIntentGuardKeptItsStaleWorkerCheck(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration35FunctionBody(t, db, "validate_new_evm_sweep_signed_intent")
	if body == "" {
		t.Fatal("the signed-intent insert guard is missing")
	}
	for _, required := range []string{
		"lease_fencing_token",
		"lease_expires_at",
		"stale, expired, or non-signing worker",
		"FOR UPDATE",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("the signed-intent guard lost %q", required)
		}
	}
	// And it must now dispatch on protocol rather than assuming a nonce.
	for _, required := range []string{"ref_block_number", "expiration_ms"} {
		if !strings.Contains(body, required) {
			t.Fatalf("the signed-intent guard does not pin Tron replay data (%q)", required)
		}
	}
}

// TestAllocatorKeptEveryMoneyGuard is the same regression for the allocator. The
// nonce assignment changed; none of the guards around it were allowed to.
func TestAllocatorKeptEveryMoneyGuard(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration35FunctionBody(t, db, "allocate_evm_sweep_account_nonce")
	if body == "" {
		t.Fatal("the sweep nonce allocator is missing")
	}
	for _, required := range []string{
		"stale, expired, or non-signing worker", // lease fence
		"differs from its execution source",     // address equality
		"requires its active fee reservation",   // the hold
		"no longer owns its address lane",       // the mutex
		"FOR UPDATE",                            // the nonce-state row lock
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("the allocator lost %q", required)
		}
	}
	// The version fence must still advance on every chain, or the second
	// allocation on an address collides with the terminalised first one.
	if !strings.Contains(body, "version = current_version + 1") {
		t.Fatal("the allocator no longer advances the nonce-state version fence")
	}
}

// TestAddressLaneStopsFoldingCaseSensitiveAddresses proves the mutex works for a
// chain whose addresses are case-sensitive.
//
// Only the withdrawal-signing arm folded, because EVM addresses compare
// case-insensitively. lower() on base58check yields a string that is not a valid
// address and that no sweep arm could ever equal — so the lane would not merely
// fail to match, the mutex would SILENTLY NOT MUTEX, letting a withdrawal and a
// sweep sign from the same treasury at once.
func TestAddressLaneStopsFoldingCaseSensitiveAddresses(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	var definition string
	if err := db.Raw(
		`SELECT pg_get_viewdef('public.active_evm_address_lanes'::regclass, true)`,
	).Scan(&definition).Error; err != nil {
		t.Fatalf("read the address lane view: %v", err)
	}
	if definition == "" {
		t.Fatal("the address lane view is missing")
	}
	if !strings.Contains(definition, "eip155") {
		t.Fatalf("the lane view still folds unconditionally: %s", definition)
	}
	// The EVM behaviour must be unchanged: it still folds for eip155.
	if !strings.Contains(definition, "lower(") {
		t.Fatalf("the lane view no longer folds EVM addresses: %s", definition)
	}
}

func migration35ColumnIsNullable(
	t *testing.T, db *gorm.DB, table, column string,
) bool {
	t.Helper()
	var nullable string
	if err := db.Raw(`
		SELECT is_nullable FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = ? AND column_name = ?
	`, table, column).Scan(&nullable).Error; err != nil {
		t.Fatalf("inspect %s.%s nullability: %v", table, column, err)
	}
	if nullable == "" {
		t.Fatalf("%s.%s does not exist", table, column)
	}
	return nullable == "YES"
}

func migration35ProtocolAccepted(t *testing.T, db *gorm.DB, protocol string) bool {
	t.Helper()
	var accepted bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM pg_constraint AS constraint_row
			  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
			 WHERE relation.relname = 'evm_sweep_signed_transaction_intents'
			   AND constraint_row.contype = 'c'
			   AND pg_get_constraintdef(constraint_row.oid) LIKE '%protocol%'
			   AND pg_get_constraintdef(constraint_row.oid) LIKE ?
		)
	`, "%'"+protocol+"'%").Scan(&accepted).Error; err != nil {
		t.Fatalf("inspect intent protocol domain: %v", err)
	}
	return accepted
}

func migration35FunctionBody(t *testing.T, db *gorm.DB, name string) string {
	t.Helper()
	var body string
	if err := db.Raw(
		`SELECT COALESCE(prosrc, '') FROM pg_proc WHERE proname = ? LIMIT 1`, name,
	).Scan(&body).Error; err != nil {
		t.Fatalf("read function %s: %v", name, err)
	}
	return body
}

func migration35ConstraintDef(
	t *testing.T, db *gorm.DB, table, constraint string,
) string {
	t.Helper()
	var definition string
	if err := db.Raw(`
		SELECT COALESCE(pg_get_constraintdef(constraint_row.oid), '')
		  FROM pg_constraint AS constraint_row
		  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
		 WHERE relation.relname = ? AND constraint_row.conname = ?
	`, table, constraint).Scan(&definition).Error; err != nil {
		t.Fatalf("inspect %s.%s: %v", table, constraint, err)
	}
	return definition
}
