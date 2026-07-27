package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestNonceStateAcceptsTronAddresses is the regression test for the most
// fundamental blocker found in the Tron sweep lane.
//
// evm_account_nonce_states is the PARENT of evm_sweep_nonce_allocations, and
// upsertPreparationNonceState writes it first on the signing path. Migration 35
// widened the CHILD's address shape for base58check and left this one on
// migration 8's `^0x[0-9a-f]{40}$`, so every Tron sweep signature was refused
// with 23514 on its very first insert -- inside the transaction that had
// already resolved a signing key.
//
// Both arms are asserted, because a fix that merely loosened the CHECK to
// something permissive would let one account hold two nonce states under two
// spellings, which is the split the UNIQUE (blockchain_id, address) exists to
// prevent.
func TestNonceStateAcceptsTronAddresses(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	// The chain CODE matters: migration 35 added a trigger requiring the network
	// to be a supported EVM or Tron chain, and seedConfirmationBlockchain builds
	// the code as "<prefix>-chain-<uuid>". A "tron" prefix therefore matches
	// ^tron-[a-z0-9-]+$ and gets past that guard, so what this test exercises is
	// the ADDRESS shape rather than the network one.
	blockchainID := seedConfirmationBlockchain(t, db, "tron", "testnet")

	accepted := map[string]string{
		"an EVM address": "0x52908400098527886e0f7030069857d2e4169ee7",
		"a Tron address": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		"another Tron":   "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf",
	}
	for name, address := range accepted {
		if err := insertNonceState(db, blockchainID, address); err != nil {
			t.Fatalf("%s was refused by the nonce-state cursor: %v", name, err)
		}
	}

	refused := map[string]string{
		// The burn addresses. A nonce cursor for an unspendable address is
		// evidence something derived a destination it should never sign for.
		"the EVM burn address":  "0x0000000000000000000000000000000000000000",
		"the Tron burn address": "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb",
		// Case folding is not an alternative spelling on base58check.
		"a lowercased Tron address": strings.ToLower("TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"),
		"a checksummed EVM address": "0x52908400098527886E0F7030069857D2E4169EE7",
		"an empty address":          "",
		"a truncated Tron address":  "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6",
	}
	for name, address := range refused {
		err := insertNonceState(db, blockchainID, address)
		if err == nil {
			t.Fatalf("%s was accepted by the nonce-state cursor", name)
		}
		// It must be refused by the ADDRESS check, not by something incidental.
		// A negative test that passes on an unrelated constraint proves nothing.
		if !strings.Contains(err.Error(), "ck_evm_account_nonce_states_address") {
			t.Fatalf("%s was refused for an unrelated reason: %v", name, err)
		}
	}
}

func insertNonceState(db *gorm.DB, blockchainID uuid.UUID, address string) error {
	return db.Exec(`
		INSERT INTO evm_account_nonce_states (
			id, blockchain_id, address, next_nonce, observed_pending_nonce,
			observed_at, version, created_at, updated_at
		) VALUES (?, ?, ?, 0, 0, now(), 1, now(), now())
	`, uuid.New(), blockchainID, address).Error
}
