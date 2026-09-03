package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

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
