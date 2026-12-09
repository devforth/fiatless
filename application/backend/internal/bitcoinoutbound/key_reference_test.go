package bitcoinoutbound

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
)

// A payout spends treasury coins, which the intent names by the network's signer binding.
func TestAPayoutIntentNamesTheTreasuryBinding(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	execution := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request()); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if got, want := f.scalar(t, `SELECT signer_key_reference FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		f.withdrawalID), outbound.TreasuryKeyReference(f.blockchainID); got != want {
		t.Fatalf("the intent names %q, want %q", got, want)
	}
}
