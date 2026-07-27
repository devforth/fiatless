package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestSweepFeeModelMigration34RoundTrip proves the surface applies and removes
// cleanly while only EVM plans exist.
func TestSweepFeeModelMigration34RoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 34)
	if migration34FeeModeAccepted(t, db, "tron_resource") {
		t.Fatal("tron_resource fee mode survived the migration 34 downgrade")
	}
	if !migration34FeeModeAccepted(t, db, "eip1559") {
		t.Fatal("the downgrade lost the eip1559 fee mode")
	}
	if migration34FunctionExists(t, db, "assert_sweep_chain_identity_pairing") {
		t.Fatal("the chain-identity pairing trigger survived the downgrade")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 34)
	for _, mode := range []string{"none", "legacy", "eip1559", "tron_resource"} {
		if !migration34FeeModeAccepted(t, db, mode) {
			t.Fatalf("fee mode %q missing after migration 34 reapply", mode)
		}
	}
	if !migration34FunctionExists(t, db, "assert_sweep_chain_identity_pairing") {
		t.Fatal("the chain-identity pairing trigger missing after reapply")
	}
}

// TestSweepFeeQuoteConstraintTracksTheFeeModeEnum is the regression that
// migration 23 set up. It re-enumerated the EVM fee modes independently of
// migration 20, so widening only one of them still refuses every non-EVM plan —
// and the error names the fee-quote TIMESTAMP, pointing the reader at entirely
// the wrong constraint.
func TestSweepFeeQuoteConstraintTracksTheFeeModeEnum(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	definition := migration34ConstraintDef(
		t, db, "evm_sweep_native_plans",
		"ck_evm_sweep_native_plans_fee_quote_started_at")
	if definition == "" {
		t.Fatal("the fee-quote constraint is missing")
	}
	// It must no longer name individual EVM modes: a negative predicate is what
	// stops the two lists drifting apart again.
	for _, mode := range []string{"legacy", "eip1559"} {
		if strings.Contains(definition, "'"+mode+"'") {
			t.Fatalf("fee-quote constraint still enumerates %q: %s", mode, definition)
		}
	}
}

// TestSweepAddressShapeAcceptsTronAndStillRejectsGarbage proves the address
// CHECKs became a union of accepted shapes rather than simply being dropped.
//
// Relaxing a format regex is the easy way to delete a burn-address exclusion by
// accident, because both live in the same CHECK expression.
func TestSweepAddressShapeAcceptsTronAndStillRejectsGarbage(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	definition := migration34ConstraintDef(
		t, db, "evm_sweep_items", "ck_evm_sweep_items_source_address_shape")
	if definition == "" {
		t.Fatal("the item source-address shape constraint is missing")
	}
	for _, required := range []string{
		"0x[0-9a-f]{40}",                             // the EVM shape survives
		"T[1-9A-HJ-NP-Za-km-z]{33}",                  // the Tron shape is accepted
		"0x0000000000000000000000000000000000000000", // EVM burn exclusion kept
		"T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb",         // Tron burn exclusion added
	} {
		if !strings.Contains(definition, required) {
			t.Fatalf("address shape lost %q: %s", required, definition)
		}
	}

	// The ERC-20 leg's from<>to rule lives in a SEPARATE named constraint and
	// must have survived untouched — it is the one a careless regex edit eats.
	if migration34ConstraintDef(
		t, db, "evm_sweep_erc20_plan_legs",
		"ck_evm_sweep_erc20_plan_legs_addresses") == "" {
		t.Fatal("the ERC-20 leg from<>to constraint was lost")
	}
}

// TestConservationIdentityIsUntouched pins the one constraint migration 34 was
// required NOT to modify.
//
// ck_..._outcome asserts balance_ceiling = retain + maximum_fee + amount, and
// its transfer arm keys on fee_mode <> 'none' — so a new fee mode satisfies it
// unchanged. Had migration 34 "helpfully" re-listed the EVM modes there, every
// Tron plan would have silently skipped conservation.
func TestConservationIdentityIsUntouched(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	definition := migration34ConstraintDef(
		t, db, "evm_sweep_native_plans", "ck_evm_sweep_native_plans_outcome")
	if definition == "" {
		t.Fatal("the outcome/conservation constraint is missing")
	}
	if !strings.Contains(definition, "retain_amount_atomic") ||
		!strings.Contains(definition, "maximum_fee_atomic") ||
		!strings.Contains(definition, "amount_atomic") {
		t.Fatalf("conservation identity no longer binds: %s", definition)
	}
	// The arm must remain a negative test, not a list of EVM modes.
	if strings.Contains(definition, "'eip1559'") {
		t.Fatalf("outcome constraint was narrowed to EVM modes: %s", definition)
	}
}

// TestChainIdentityPairingFailsClosedBothWays is the guard that replaces
// NOT NULL. CHECK (eip155_chain_id > 0) is SATISFIED by NULL, so dropping
// NOT NULL alone would let an EVM plan silently lose the cross-chain replay
// fence the signing boundary hands to the signer.
func TestChainIdentityPairingFailsClosedBothWays(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)

	// The fixture's blockchain has NO runtime identity, which two earlier drafts
	// of this test assumed it did. One gave it a namespace here so the pairing
	// rule is actually reachable — and the trigger's own "no runtime identity"
	// arm is exercised separately, in migration 37's lane-lock test.
	//
	// Each direction needs its OWN network: chain_runtime_identities rows are
	// immutable, so one blockchain cannot be re-pointed from eip155 to tron.
	insertObservation := func(blockchainID uuid.UUID, namespace, reference string, fence any) error {
		if err := db.Exec(`
			INSERT INTO chain_runtime_identities (
				blockchain_id, namespace, reference, activated_at, created_by,
				change_reason
			) VALUES (?, ?, ?, now(), 'test', 'chain identity pairing test')
		`, blockchainID, namespace, reference).Error; err != nil {
			t.Fatalf("seed a %s runtime identity: %v", namespace, err)
		}
		// The foreign keys are deliberately bogus. assert_sweep_chain_identity_pairing
		// is a BEFORE ROW trigger, and those fire ahead of foreign key validation,
		// so the trigger is reached without building an item, checkpoint, policy
		// and block first.
		return db.Exec(`
			INSERT INTO evm_sweep_balance_observations (
				id, evm_sweep_item_id, blockchain_id, checkpoint_id,
				checkpoint_version, confirmation_policy_id, confirmation_policy_version,
				block_id, block_position, block_hash, source_address, eip155_chain_id,
				provider, confirmed_effects_balance_atomic, node_balance_atomic,
				observed_at
			) VALUES (?, ?, ?, ?, 1, ?, 1, ?, 1, ?, ?, ?, 'geth', 0, 0, now())
		`, uuid.New(), uuid.New(), blockchainID, uuid.New(), uuid.New(),
			uuid.New(), "0x"+strings.Repeat("a", 64),
			"0x"+strings.Repeat("b", 40), fence).Error
	}

	// Direction one: an eip155 network MUST carry a fence.
	err := insertObservation(fixture.BlockchainID, "eip155", "8453", nil)
	if err == nil {
		t.Fatal("an eip155 sweep observation was accepted with no EIP-155 chain id")
	}
	if !strings.Contains(err.Error(), "EIP-155 chain id") {
		t.Fatalf("refused for the wrong reason, so the pairing rule was never reached: %v", err)
	}

	// Direction two — the half the test's name promised and no earlier draft
	// tested. A non-eip155 network must NOT carry a fence. Without this arm,
	// dropping NOT NULL would look safe while still letting a Tron row claim an
	// EIP-155 replay commitment it cannot honour.
	// A bare blockchain is enough: the pairing trigger reads only the runtime
	// identity, and seedOutboundAssetFixture cannot run twice because its chain
	// code is fixed.
	tronBlockchainID := seedConfirmationBlockchain(t, db, "tronpair", "testnet")
	err = insertObservation(tronBlockchainID, "tron", "0x2b6653dc", 8453)
	if err == nil {
		t.Fatal("a tron sweep observation was accepted carrying an EIP-155 chain id")
	}
	if !strings.Contains(err.Error(), "must not carry an EIP-155 chain id") {
		t.Fatalf("the non-eip155 direction refused for the wrong reason: %v", err)
	}
}

// TestZeroIsNotAValidReplayFence pins the schema fact that forced the Go models
// to carry *int64 rather than int64.
//
// Migration 34 dropped NOT NULL from eip155_chain_id and KEPT `> 0`. So there are
// three distinguishable values and only two are legal: a positive fence, or NULL.
// ZERO IS REFUSED — which matters because zero is the natural Go zero value and
// was exactly what the observation insert would have written for a chain with no
// fence.
//
// It evaluates the table's ACTUAL CHECK expression rather than attempting an
// INSERT. The first draft of this test did attempt one, and passed for entirely
// the wrong reason: it misspelled a column, so PostgreSQL raised 42703 before it
// ever reached the constraint. A test that would pass even if zero were accepted
// is worse than no test, so this one reads the constraint the table really
// carries and asks PostgreSQL to evaluate it.
func TestZeroIsNotAValidReplayFence(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for _, table := range []string{
		"evm_sweep_balance_observations",
		"evm_sweep_erc20_balance_observations",
		"evm_sweep_native_plans",
		"evm_sweep_erc20_plans",
	} {
		expression := migration34FenceCheckExpression(t, db, table)
		if expression == "" {
			t.Fatalf("%s has no CHECK on eip155_chain_id", table)
		}
		// Zero must be rejected. The helper returns whether the expression is
		// FALSE for the value, so the assertion is that it IS -- the first draft
		// of this test had the condition inverted, which made it fail on a
		// perfectly correct constraint and taught nothing about the schema.
		if !migration34FenceRejects(t, db, expression, "0") {
			t.Fatalf("%s accepts a zero EIP-155 chain id: %s", table, expression)
		}
		// NULL must not make it false. A CHECK is satisfied when it evaluates to
		// NULL, which is exactly what makes "not applicable is NULL" expressible
		// — and what makes zero the wrong choice.
		if migration34FenceRejects(t, db, expression, "NULL::bigint") {
			t.Fatalf("%s rejects a NULL EIP-155 chain id: %s", table, expression)
		}
		// And a real chain id must pass, or the constraint is simply broken.
		if migration34FenceRejects(t, db, expression, "56") {
			t.Fatalf("%s rejects a valid chain id: %s", table, expression)
		}
	}
}

// migration34FenceCheckExpression returns the table's CHECK on eip155_chain_id
// with the column replaced by a placeholder, ready to evaluate.
func migration34FenceCheckExpression(t *testing.T, db *gorm.DB, table string) string {
	t.Helper()
	var definitions []string
	if err := db.Raw(`
		SELECT pg_get_constraintdef(constraint_row.oid)
		  FROM pg_constraint AS constraint_row
		  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
		  JOIN pg_namespace AS schema_row ON schema_row.oid = relation.relnamespace
		 WHERE schema_row.nspname = 'public'
		   AND relation.relname = ?
		   AND constraint_row.contype = 'c'
		   AND pg_get_constraintdef(constraint_row.oid) LIKE '%eip155_chain_id%'
		 ORDER BY constraint_row.conname
	`, table).Scan(&definitions).Error; err != nil {
		t.Fatalf("read %s fence CHECK: %v", table, err)
	}
	if len(definitions) != 1 {
		t.Fatalf("%s has %d CHECKs mentioning eip155_chain_id, want 1: %v",
			table, len(definitions), definitions)
	}
	// `CHECK ((eip155_chain_id > 0))` -> `((eip155_chain_id > 0))`
	definition := strings.TrimSpace(definitions[0])
	definition = strings.TrimPrefix(definition, "CHECK ")
	return definition
}

// migration34FenceRejects reports whether the CHECK expression evaluates to
// FALSE for the given value, i.e. whether the database would reject it.
//
// NULL and TRUE both SATISFY a CHECK, so only an explicit false is a rejection.
// That asymmetry is the whole subtlety: it is what lets "not applicable" be
// expressed as NULL, and it is why zero -- which evaluates the expression to a
// definite false -- is not a usable stand-in.
func migration34FenceRejects(
	t *testing.T, db *gorm.DB, expression, value string,
) bool {
	t.Helper()
	var rejected bool
	query := "SELECT COALESCE(NOT (" +
		strings.ReplaceAll(expression, "eip155_chain_id", value) + "), FALSE)"
	if err := db.Raw(query).Scan(&rejected).Error; err != nil {
		t.Fatalf("evaluate %s: %v", query, err)
	}
	return rejected
}

func migration34FeeModeAccepted(t *testing.T, db *gorm.DB, mode string) bool {
	t.Helper()
	var accepted bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM pg_constraint AS constraint_row
			  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
			 WHERE relation.relname = 'evm_sweep_native_plans'
			   AND constraint_row.contype = 'c'
			   AND pg_get_constraintdef(constraint_row.oid) LIKE '%fee_mode%'
			   AND pg_get_constraintdef(constraint_row.oid) NOT LIKE '%gas_limit%'
			   AND pg_get_constraintdef(constraint_row.oid) NOT LIKE '%quote%'
			   AND pg_get_constraintdef(constraint_row.oid) NOT LIKE '%outcome%'
			   AND pg_get_constraintdef(constraint_row.oid) LIKE ?
		)
	`, "%'"+mode+"'%").Scan(&accepted).Error; err != nil {
		t.Fatalf("inspect fee_mode domain: %v", err)
	}
	return accepted
}

func migration34FunctionExists(t *testing.T, db *gorm.DB, name string) bool {
	t.Helper()
	var exists bool
	if err := db.Raw(
		`SELECT EXISTS (SELECT 1 FROM pg_proc WHERE proname = ?)`, name,
	).Scan(&exists).Error; err != nil {
		t.Fatalf("inspect function %s: %v", name, err)
	}
	return exists
}

func migration34ConstraintDef(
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
