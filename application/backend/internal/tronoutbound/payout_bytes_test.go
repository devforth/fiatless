package tronoutbound

import (
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The network runs the bytes, not the row: decoded, a payout's move its own asset and amount to its destination.
func TestATronPayoutsBytesPayWhatThePayoutSays(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token := f.seedTRC20Payout(t)
	f.asRuntime(t, &treasuryNode{trx: plentySun, tokens: plentySun}, func(_ *Store, worker *Worker) {
		f.cycle(t, worker, 2)
	})
	destination := f.text(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, f.withdrawalID)

	native := f.signed(t, f.withdrawalID, f.signer.Address()).Parameters()
	if native.ContractAddress != nil || native.DestinationAddress != destination || native.AmountSun != "2500000" {
		t.Fatalf("the TRX payout signed %+v, want 2.5 TRX to %s", native, destination)
	}
	paid := f.signed(t, token.withdrawalID, f.signer.Address()).Parameters()
	if paid.ContractAddress == nil || *paid.ContractAddress != token.contract ||
		paid.DestinationAddress != destination || paid.AmountSun != "7500000" {
		t.Fatalf("the token payout signed %+v, want 7.5 of %s to %s", paid, token.contract, destination)
	}
}

// The builder makes a TRX transfer of anything that is no TRC-20: 7.5 TRC-10 tokens would leave as 7.5 TRX.
func TestATRC10PayoutSignsNothing(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	f.park(t, f.withdrawalID)
	token := f.seedTRC20Payout(t)
	testutil.WithTriggersDisabled(t, f.db, "chain_assets", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE chain_assets SET standard = 'tron_trc10' WHERE id = ?`, token.assetID)
	})
	var err error
	f.asRuntime(t, stubNode{}, func(store *Store, _ *Worker) {
		var execution *Execution
		if execution, err = store.Claim(t.Context(), "tron-worker", f.networks(), time.Minute); err != nil {
			return
		}
		_, err = store.PrepareSignedTransaction(t.Context(), execution.Lease, f.signer, SigningRequest{
			Reference: ReferenceBlock{Number: 1, ID: make([]byte, 32)}, ExpirationAfter: time.Minute,
			MaximumFeeSun: big.NewInt(1_100_000), ProviderID: "tron-node",
		})
	})
	if signed := f.scalar(t, `SELECT count(*) FROM signed_transaction_intents`); signed != 0 {
		t.Fatalf("a TRC-10 payout signed %d transactions (the store answered %v), want none", signed, err)
	}
}
