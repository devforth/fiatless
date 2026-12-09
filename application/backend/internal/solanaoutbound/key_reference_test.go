package solanaoutbound

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
)

// A payout is signed by the treasury, which the intent names by the network's signer binding.
func TestAPayoutIntentNamesTheTreasuryBinding(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(100_000, 100_100)); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if got, want := f.scalar(t, `SELECT signer_key_reference FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		f.withdrawalID), outbound.TreasuryKeyReference(f.blockchainID); got != want {
		t.Fatalf("the intent names %q, want %q", got, want)
	}
}
