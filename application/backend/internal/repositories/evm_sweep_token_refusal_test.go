package repositories_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"fiatless/internal/quarantine"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"
)

// Mainnet's answer to a transfer from a holder its issuer blacklisted, recorded for Ethereum USDT (a bare revert) and
// USDC (with its reason), at the deposit address alone: the treasury may send, so the token is not held, every
// charged attempt names the token's refusal, and the last sets the wallet aside by it.
func TestAnERC20TheIssuerFrozeAtTheDepositAddressIsSetAsideByName(t *testing.T) {
	t.Parallel()
	for _, recorded := range []string{
		"ethereum-mainnet-usdt-call-from-blacklisted.json", "ethereum-mainnet-usdc-call-from-blacklisted.json",
	} {
		t.Run(recorded, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			ctx := context.Background()
			f.planAll(t)
			f.world.refuseTransfers(refusedSender(*f.tokenWallet.Address, testutil.RecordedEthCallError(t, recorded)))

			var item struct {
				Attempts int    `gorm:"column:attempt_count"`
				Status   string `gorm:"column:status"`
				Failure  string `gorm:"column:failure_code"`
				Skip     string `gorm:"column:skip_reason_code"`
			}
			read := func() {
				if err := f.db.Raw(`
					SELECT attempt_count, status, COALESCE(failure_code, '') AS failure_code,
					       COALESCE(skip_reason_code, '') AS skip_reason_code
					  FROM evm_sweep_items WHERE deposit_wallet_id = ? AND chain_asset_id = ?`,
					f.tokenWallet.ID, f.asset.TokenAssetID).Scan(&item).Error; err != nil {
					t.Fatal(err)
				}
			}
			for tick := 0; tick < 100 && item.Attempts < quarantine.Threshold; tick++ {
				_ = f.sweeps.ReserveNext(ctx)
				read()
				if item.Attempts > 0 && item.Failure != treasurycustody.TokenRefusesTransfer {
					t.Fatalf("attempt %d recorded %q, want the token's refusal by name", item.Attempts, item.Failure)
				}
				time.Sleep(25 * time.Millisecond)
			}
			if item.Attempts != quarantine.Threshold || item.Status != "skipped" ||
				item.Skip != "reservation_attempts_exhausted" {
				t.Fatalf("the frozen wallet's item = %+v, want skipped after %d named attempts", item, quarantine.Threshold)
			}
			if got, want := testutil.SetAsideState(t, f.db, quarantine.SweepItem, f.tokenWallet.ID),
				fmt.Sprintf("operator_attention/%d/%s", quarantine.Threshold, treasurycustody.TokenRefusesTransfer); got != want {
				t.Fatalf("the frozen wallet's case is %s, want %s", got, want)
			}
			if len(f.treasuryProbes()) == 0 || f.held(t) {
				t.Fatal("the treasury, which may send, was not probed or holds the token: one wallet's freeze is not the token's")
			}
		})
	}
}
