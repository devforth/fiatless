package ops

import (
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The backup holds a queued sweep of 7 that the lost database had sent. The accepted recovery leaves it queued, and the
// next 7 at the address wait for the shop: the sweep's claim ends it unsigned.
func TestAnAcceptedRecoverysQueuedSweepTakesNoHeldPayment(t *testing.T) {
	t.Parallel()
	f := newRecoveryFixture(t)
	wallet, sweep := uuid.New(), uuid.New()
	const address = "TJRabPrwbZy45sbavfcjinPJC18kjpRTv8"
	testutil.MustExec(t, f.db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT ?, ?, id, 1, 'm/1' FROM wallet_meta WHERE blockchain_id = ?`, wallet, address, f.network)
	testutil.MustExec(t, f.db, `INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		actual_address_type, address, status, history_sync_status, requested_by)
		VALUES (?, ?, ?, 'holds', 'default', ?, 'active', 'pending', 'holds-test')`, wallet, f.network, wallet, address)
	testutil.MustExec(t, f.db, `INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount,
		retain_amount, changed_by, change_reason) VALUES (?, ?, 1, 0, 'holds-test', 'test')`, f.native, f.network)
	testutil.MustExec(t, f.db, `INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, source_wallet_id,
		source_address, max_fee_atomic, amount, destination_type, destination_address, fee_policy, status, next_attempt_at,
		max_attempts, requested_by) VALUES (?, ?, ?, 'sweep', ?, ?, 1100000, 7, 'address', ?, 'normal', 'queued', now(), 20,
		'holds-test')`, sweep, f.network, f.native, wallet, address, f.family.treasury)
	f.begin(t)
	f.scanned(t)
	if _, err := f.accept(t); err != nil {
		t.Fatal(err)
	}
	state := func() string {
		return f.scalar(t, `SELECT status || '/' || COALESCE(failure_code, '-') FROM withdrawals WHERE id = ?`, sweep)
	}
	if got := state(); got != "queued/-" {
		t.Fatalf("premise: the accepted recovery leaves the sweep %s, want it queued", got)
	}
	testutil.HoldPayment(t, f.db, testutil.SeedCustomerPayment(t, f.db, wallet, f.native, "7"), wallet, f.native)
	_, err := f.lane.Claim(t.Context(), "holds-test", []uuid.UUID{f.network}, time.Minute,
		outbound.ClaimOptions{Sweeps: true}, func(tx *gorm.DB, lease outbound.Lease) error {
			var amount []string
			if err := tx.Raw(`SELECT withdrawal.amount::text`+outbound.ExecutionSource(""),
				outbound.ExecutionArgs(lease)...).Scan(&amount).Error; err != nil || len(amount) == 1 {
				return err
			}
			return outbound.ErrNotAdmitted
		})
	if got := state(); !errors.Is(err, outbound.ErrNoWork) || got != "failed/"+outbound.SweepNotAdmittedCode {
		t.Fatalf("the claim of the restored sweep = %v, the sweep %s, want it ended unsigned", err, got)
	}
}
