package bitcoinutxo

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// OP_DUP OP_HASH160 [20] OP_EQUALVERIFY OP_CHECKSIG: a legacy coin, whose signature would commit to no amount.
func p2pkhScript(seed byte) []byte {
	return append(append([]byte{0x76, 0xa9, 0x14}, bytes.Repeat([]byte{seed}, 20)...), 0x88, 0xac)
}

// The signer refuses a legacy coin, so selection never takes one: the largest coin here is passed over, and a set of
// legacy coins alone funds nothing.
func TestALegacyCoinIsNeverSelected(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	legacy := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status
		) VALUES (?, ?, ?, 0, 'mrtqBgZxsCKR6iq1XATsMG9B7zy8p4imXV', ?, 5000000, ?, 1, ?, 'available')`,
		legacy, f.blockchainID, strings.Repeat("ee", 32), p2pkhScript(0x44), f.blockID, f.chainTxID)

	if _, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-1")); !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("legacy coins alone = %v, want ErrInsufficientFunds", err)
	}
	witness := f.addCoin(t, "aa", 0, 900_000)
	reservation, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if len(reservation.Coins) != 1 || reservation.Coins[0].ID != witness {
		t.Fatalf("reserved %+v, want the witness coin alone", reservation.Coins)
	}
	if status, pointer := f.coinStatus(t, legacy); status != "available" || pointer != nil {
		t.Fatalf("the legacy coin became %s pointing at %v", status, pointer)
	}
}
