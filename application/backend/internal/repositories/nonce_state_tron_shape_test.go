package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Refusals matter too: a loose CHECK would let one account hold two nonce states under two spellings.
func TestNonceStateAcceptsTronAddresses(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	// A Tron identity gets past the network-family trigger, so only the address shape is under test.
	blockchainID := seedConfirmationBlockchain(t, db, "tron", "testnet")
	seedRuntimeIdentity(t, db, blockchainID, "tron", blockchainID.String()[:8])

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
		// A nonce cursor for a burn address means something derived a destination it must never sign for.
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
