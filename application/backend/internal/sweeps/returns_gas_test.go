package sweeps

import (
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// What the treasury sends the address for the token's gas in the rows queued since, and the token's fee cap.
func (f *plannerFixture) gasOf(t *testing.T, address string, wallet uuid.UUID) (gas, fee *big.Int) {
	t.Helper()
	gas = new(big.Int)
	for _, row := range f.rows(t) {
		switch {
		case row.Status != "queued":
		case row.Kind == "gas_top_up" && row.Destination == address:
			gas.SetString(row.Atomic, 10)
		case row.Asset == f.token && *row.Wallet == wallet:
			fee, _ = new(big.Int).SetString(*row.MaxFee, 10)
		}
	}
	if fee == nil {
		t.Fatalf("the pass queued no transfer of the token: %+v", f.rows(t))
	}
	return gas, fee
}

// With HOLD_PAYMENTS on a token's transfer, a sweep or a send, counts as gas only coin the ledger has confirmed at its
// address: the rest may be a payment that is held once it confirms. Its own top-up is confirmed coin, so after a sweep
// that failed behind one the treasury pays no second. With the setting off the node's coin is gas, as before the hold.
func TestATokensGasIsCoinTheLedgerConfirmed(t *testing.T) {
	for _, seed := range []plannerSeed{evmPlannerSeed(), tronPlannerSeed()} {
		for name, sent := range map[string]bool{"swept": false, "sent": true} {
			for _, held := range []bool{true, false} {
				t.Run(seed.name+" "+name+map[bool]string{true: "", false: " with the setting off"}[held], func(t *testing.T) {
					outbound.HoldPayments.Store(held)
					t.Cleanup(func() { outbound.HoldPayments.Store(false) })
					f := newPlannerFixture(t, seed)
					f.sweepOnly(t, f.token)
					shop, _ := f.shops()
					wallet, address := f.wallet(t)
					if sent {
						f.sendTo(t, f.heldPayment(t, wallet, f.token, "9"), shop)
					} else {
						f.credit(t, wallet, f.token, "9")
					}
					coin, tokens := map[string]*big.Int{address: f.atomic(f.native, 100), seed.treasury: f.atomic(f.native, 100)},
						map[string]*big.Int{address: f.atomic(f.token, 9)}
					f.tick(t, f.family(coin, tokens))
					gas, fee := f.gasOf(t, address, wallet)
					if !held {
						if gas.Sign() != 0 {
							t.Fatalf("the treasury sends %s of gas beside the coin the node shows, want none", gas)
						}
						return
					}
					if gas.Cmp(fee) != 0 {
						t.Fatalf("beside coin the ledger has not confirmed the treasury sends %s of gas, want the whole %s", gas, fee)
					}

					// The top-up landed and is confirmed, its transfer failed: the next pass finds that gas there, above the
					// block it reads balances at too, as once the network's confirmations were raised.
					rows := f.rows(t)
					topUp := f.credit(t, wallet, f.native, new(big.Rat).SetFrac(gas, f.atomic(f.native, 1)).FloatString(seed.nativeDecimals))
					for _, settled := range []string{`UPDATE chain_events SET block_position = 2 WHERE chain_transaction_id = ?`,
						`DELETE FROM late_work_transactions WHERE chain_transaction_id = ?`} {
						testutil.MustExec(t, f.db, settled, topUp)
					}
					for _, row := range rows {
						f.fail(t, row.ID, "sweep_stale")
					}
					time.Sleep(2 * time.Millisecond)
					f.tick(t, f.family(coin, tokens), WithQuietPeriod(time.Millisecond))
					if gas, fee := f.gasOf(t, address, wallet); gas.Sign() != 0 {
						t.Fatalf("beside its own gas of %s the address gets %s more, want none", fee, gas)
					}
				})
			}
		}
	}
}
