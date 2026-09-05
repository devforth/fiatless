package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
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

// TestZeroIsNotAValidReplayFence pins the eip155_chain_id CHECKs by insertion:
// zero is the value an unset int64 serialises to, and a zero fence would pair
// an observation with every EVM network at once. NULL stays legal because the
// non-EIP-155 families carry no fence at all (the pairing test above).
func TestZeroIsNotAValidReplayFence(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	// The pairing trigger runs first and needs the network's identity; with it
	// in place the only refusal left is the CHECK itself.
	testutil.MustExec(t, db, `
		INSERT INTO chain_runtime_identities (
			blockchain_id, namespace, reference, activated_at, created_by, change_reason
		) VALUES (?, 'eip155', '8453', now(), 'test', 'zero fence test')`, fixture.BlockchainID)
	err := db.Exec(`
		INSERT INTO evm_sweep_balance_observations (
			id, evm_sweep_item_id, blockchain_id, checkpoint_id,
			checkpoint_version, confirmation_policy_id, confirmation_policy_version,
			block_id, block_position, block_hash, source_address, eip155_chain_id,
			provider, confirmed_effects_balance_atomic, node_balance_atomic,
			observed_at
		) VALUES (?, ?, ?, ?, 1, ?, 1, ?, 1, ?, ?, 0, 'geth', 0, 0, now())
	`, uuid.New(), uuid.New(), fixture.BlockchainID, uuid.New(), uuid.New(),
		uuid.New(), "0x"+strings.Repeat("a", 64), "0x"+strings.Repeat("b", 40)).Error
	if postgresCode(err) != "23514" ||
		postgresConstraint(err) != "evm_sweep_balance_observations_eip155_chain_id_check" {
		t.Fatalf("zero fence error = %v (constraint %q), want 23514 on the eip155 CHECK",
			err, postgresConstraint(err))
	}
}
