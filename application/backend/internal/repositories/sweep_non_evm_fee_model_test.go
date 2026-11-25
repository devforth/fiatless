package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// CHECK (eip155_chain_id > 0) passes on NULL, so this pairing trigger is what keeps an EVM replay fence.
func TestChainIdentityPairingFailsClosedBothWays(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)

	// Each direction needs its own network: runtime identity rows are immutable.
	insertObservation := func(blockchainID uuid.UUID, namespace, reference string, fence any) error {
		if err := db.Exec(`
			INSERT INTO chain_runtime_identities (
				blockchain_id, namespace, reference, activated_at, created_by,
				change_reason
			) VALUES (?, ?, ?, now(), 'test', 'chain identity pairing test')
		`, blockchainID, namespace, reference).Error; err != nil {
			t.Fatalf("seed a %s runtime identity: %v", namespace, err)
		}
		// Bogus FKs on purpose: the BEFORE ROW trigger fires ahead of FK validation.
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

	err := insertObservation(fixture.BlockchainID, "eip155", "8453", nil)
	if err == nil {
		t.Fatal("an eip155 sweep observation was accepted with no EIP-155 chain id")
	}
	if !strings.Contains(err.Error(), "EIP-155 chain id") {
		t.Fatalf("refused for the wrong reason, so the pairing rule was never reached: %v", err)
	}

	tronBlockchainID := seedConfirmationBlockchain(t, db, "tronpair", "testnet")
	err = insertObservation(tronBlockchainID, "tron", "0x2b6653dc", 8453)
	if err == nil {
		t.Fatal("a tron sweep observation was accepted carrying an EIP-155 chain id")
	}
	if !strings.Contains(err.Error(), "must not carry an EIP-155 chain id") {
		t.Fatalf("the non-eip155 direction refused for the wrong reason: %v", err)
	}
}

// Zero is what an unset int64 serialises to; as a fence it would pair with every EVM network.
func TestZeroIsNotAValidReplayFence(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	// With the identity in place the pairing trigger passes, leaving the CHECK as the only refusal.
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
