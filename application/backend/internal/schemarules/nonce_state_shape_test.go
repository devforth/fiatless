package schemarules

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A nonce cursor is an EVM address's: the old sweep engine's Tron rows left with it, and a loose CHECK would let one
// account hold two cursors under two spellings.
func TestANonceStateIsAnEVMAddressOnAnEVMNetwork(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	evm := testutil.SeedConfirmationBlockchain(t, db, "evm", "testnet")
	testutil.SeedRuntimeIdentity(t, db, evm, "eip155", "11155111")
	if err := insertNonceState(db, evm, "0x52908400098527886e0f7030069857d2e4169ee7"); err != nil {
		t.Fatalf("an EVM address was refused by the nonce-state cursor: %v", err)
	}

	refused := map[string]string{
		// A nonce cursor for a burn address means something derived a destination it must never sign for.
		"the EVM burn address": "0x0000000000000000000000000000000000000000",
		// The account-chain ceremony's spelling: nothing writes it any more.
		"a Tron address":            "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		"a checksummed EVM address": "0x52908400098527886E0F7030069857D2E4169EE7",
		"an empty address":          "",
		"a truncated EVM address":   "0x52908400098527886e0f7030069857d2e4169ee",
	}
	for name, address := range refused {
		testutil.RequireRefusal(t, insertNonceState(db, evm, address), "23514", "ck_evm_account_nonce_states_address",
			name)
	}

	// An EVM spelling on another family's network is refused by the network, not the shape.
	tron := testutil.SeedConfirmationBlockchain(t, db, "tron", "testnet")
	testutil.SeedRuntimeIdentity(t, db, tron, "tron", tron.String()[:8])
	testutil.RequireRefusal(t, insertNonceState(db, tron, "0x52908400098527886e0f7030069857d2e4169ee8"), "23514",
		"account nonce state requires an EVM network", "an EVM address on a Tron network")
}

func insertNonceState(db *gorm.DB, blockchainID uuid.UUID, address string) error {
	return db.Exec(`
		INSERT INTO evm_account_nonce_states (id, blockchain_id, address, next_nonce, version, created_at, updated_at)
		VALUES (?, ?, ?, 0, 1, now(), now())
	`, uuid.New(), blockchainID, address).Error
}
