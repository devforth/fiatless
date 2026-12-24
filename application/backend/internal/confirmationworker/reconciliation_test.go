package confirmationworker

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// A spend that names no wallet: the ledger counts the 10 paid to T1, which holds 5.5. The effects sum to what the node
// holds, yet the reconciliation raises the ledger above the chain by what the ledger itself counts.
func TestTheReconciliationRaisesWhatTheLedgerCountsAboveTheChain(t *testing.T) {
	t.Parallel()
	f := seedTronArrivals(t)
	t1 := f.addresses["t1"]
	f.confirm(t, 100, f.stranger, trxTransfer(t1, "10000000"))
	spend := trxTransfer(f.stranger, "4000000")
	spend.FeeSun = "500000"
	f.write(t, 101, t1, spend)
	testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE chain_effects SET wallet_id = NULL WHERE amount < 0`)
	})
	f.drain(t, 101)
	if ledgerNet, held := f.trxAt(t, "t1"); ledgerNet != "10" || held != "5.5" {
		t.Fatalf("premise: the ledger nets %s TRX at T1, which holds %s; want 10 and 5.5", ledgerNet, held)
	}

	read := func(_ context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
		var readings []depositrecon.Reading
		for _, wallet := range wallets {
			for _, asset := range wallet.Assets {
				answer := "0"
				if wallet.DepositWalletID == f.customers["t1"] && asset.ID == f.native {
					answer = "5.5"
				}
				balance, err := ledger.ParseExactAmount(answer)
				if err != nil {
					return nil, err
				}
				readings = append(readings, depositrecon.Reading{DepositWalletID: wallet.DepositWalletID,
					ChainAssetID: asset.ID, From: 101, To: 101, Balance: balance})
			}
		}
		return readings, nil
	}
	for _, age := range []string{"1 day", "2 minutes"} {
		mustExec(t, f.db, `UPDATE deposit_balance_readings SET read_at = read_at - ?::interval`, age)
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			if err := depositrecon.Run(t.Context(), runtime, f.blockchainID, read); err != nil &&
				!errors.Is(err, depositrecon.ErrNotRead) {
				t.Fatalf("reconcile: %v", err)
			}
		})
	}
	if got := f.scalarText(t, `
		SELECT COALESCE(string_agg(kind || ' ' || trim_scale(chain_balance)::text || ' ' ||
		                           trim_scale(ledger_balance)::text || ' ' || trim_scale(delta)::text, ', '), 'none')
		  FROM deposit_gap_incidents WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'open'`,
		f.customers["t1"], f.native); got != "ledger_above_chain 5.5 10 -4.5" {
		t.Fatalf("T1's open TRX incident is %q, want ledger_above_chain 5.5 10 -4.5", got)
	}
}
