package xrploutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// count payouts like template of amount due now; or, given held, sent and not yet settled, each holding held of its
// asset and a fee of it in XRP. Written with the guards off.
func (f *fixture) copies(t *testing.T, template uuid.UUID, count int, amount, held string) {
	t.Helper()
	if held == "" {
		mustExec(t, f.db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
				fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
			) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, ?::numeric, 'address', destination_address,
			         'normal', 'queued', clock_timestamp(), 'xrpl-queue', clock_timestamp(), clock_timestamp(),
			         gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, amount, count, template)
		return
	}
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, tx_hash, broadcast_at, attempt_count, requested_by, created_at, updated_at, external_id
			) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, ?::numeric, 'address', destination_address,
			         'normal', 'broadcast', NULL, upper(md5(random()::text) || md5(random()::text)), now(), 1,
			         'xrpl-in-flight', now(), now(), gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, amount, count, template)
	})
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
			       purpose, amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), holder.id, account.id, holder.blockchain_id, account.chain_asset_id,
			       hold.purpose, ?::numeric, 'active', 1, gen_random_uuid(), 'xrpl-in-flight'
			  FROM withdrawals AS holder
			 CROSS JOIN (VALUES ('principal'), ('network_fee')) AS hold (purpose)
			  JOIN ledger_accounts AS account
			    ON account.chain_asset_id = CASE hold.purpose WHEN 'principal' THEN holder.chain_asset_id ELSE ? END
			 WHERE holder.requested_by = 'xrpl-in-flight'
			   AND NOT EXISTS (SELECT 1 FROM withdrawal_reservations AS held WHERE held.withdrawal_id = holder.id)`,
			held, f.assetID)
	})
}

// The gate reads each hold once per statement, not once per payout it walks: the claim and the mark naming why
// the payouts wait read no more holds behind 220 payouts the treasury cannot fund than behind 20.
func TestTheXRPLGateReadsTheHoldsOncePerStatementWhateverTheQueue(t *testing.T) {
	t.Parallel()
	const holders, small, large = 50, 20, 220
	f := newFixture(t)
	// One XRP above the reserve, two a payout.
	f.spendable(t, 1_000_000)
	f.idle(t)
	f.copies(t, f.withdrawalID, holders, "2", "0.000012")
	f.copies(t, f.withdrawalID, small, "2", "")
	networks := []uuid.UUID{f.blockchainID}
	reads := func(queued int) int64 {
		var read int64
		// Rolled back, so each queue is marked from scratch.
		_ = f.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			before := testutil.RowsRead(t, tx, "withdrawal_reservations")
			if _, err := store.claimFundable(context.Background(), "reads-probe", networks, time.Minute,
				testFeeDrops, false); !errors.Is(err, ErrNoWork) {
				t.Fatalf("the claim behind %d payouts the treasury cannot fund = %v, want no work", queued, err)
			}
			if err := store.markHeldBack(context.Background(), networks, testFeeDrops, false); err != nil {
				t.Fatalf("mark the payouts waiting: %v", err)
			}
			read = testutil.RowsRead(t, tx, "withdrawal_reservations") - before
			var marked int
			if err := tx.Raw(`SELECT count(*) FROM withdrawals WHERE requested_by = 'xrpl-queue' AND last_error = ?`,
				reserveHeldBackCode).Scan(&marked).Error; err != nil || marked != queued {
				t.Fatalf("%d of %d payouts named as waiting on the treasury (%v)", marked, queued, err)
			}
			return errors.New("rolled back")
		})
		t.Logf("the claim and the mark behind %d payouts read %d holds", queued, read)
		return read
	}
	behindSmall := reads(small)
	f.copies(t, f.withdrawalID, large-small, "2", "")
	if grown := reads(large) - behindSmall; grown >= (large-small)*holders {
		t.Fatalf("200 more payouts read %d more holds: the gate reads every hold for each payout it walks", grown)
	}
}

// The withdrawal holds principal of its asset and fee in XRP, as a rejected send leaves it back in the queue. Written
// with the hold guard off.
func (f *fixture) holding(t *testing.T, withdrawalID uuid.UUID, principal, fee string) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
			       purpose, amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), payout.id, account.id, payout.blockchain_id, account.chain_asset_id,
			       hold.purpose, hold.amount, 'active', 1, gen_random_uuid(), 'xrpl-holding'
			  FROM withdrawals AS payout
			 CROSS JOIN (VALUES ('principal', ?::numeric), ('network_fee', ?::numeric)) AS hold (purpose, amount)
			  JOIN ledger_accounts AS account
			    ON account.chain_asset_id = CASE hold.purpose WHEN 'principal' THEN payout.chain_asset_id ELSE ? END
			 WHERE payout.id = ?`, principal, fee, f.assetID, withdrawalID)
	})
}

// The treasury's XRP above its reserve: base 10 XRP, no owner count.
func (f *fixture) spendable(t *testing.T, drops int64) {
	t.Helper()
	if err := f.store.RecordReserve(context.Background(), ReserveObservation{
		BlockchainID: f.blockchainID, Address: treasuryAddress, BalanceDrops: reserveBaseDrops + drops,
		BaseDrops: reserveBaseDrops, IncrementDrops: 2_000_000, ObservedLedger: 1000,
	}); err != nil {
		t.Fatalf("record the treasury's reserve: %v", err)
	}
}

// A payout back in the queue with the holds of its rejected send: they are its own, never another payout's in flight,
// so the treasury that funds it alone still funds it, at the gate and at the fence. One drop less does not.
func TestAnXRPLPayoutsOwnHoldsNeverComeOffItsOwnHeadroom(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.holding(t, f.withdrawalID, "12.5", "0.000012")
	ctx, networks := context.Background(), []uuid.UUID{f.blockchainID}
	f.spendable(t, payoutDrops+testFeeDrops-1)
	if _, err := f.store.claimFundable(ctx, "own-holds", networks, time.Minute, testFeeDrops, false); !errors.Is(err,
		ErrNoWork) {
		t.Fatalf("the claim one drop short = %v, want no work", err)
	}
	f.spendable(t, payoutDrops+testFeeDrops)
	execution, err := f.store.claimFundable(ctx, "own-holds", networks, time.Minute, testFeeDrops, false)
	if err != nil || execution.Lease.WithdrawalID != f.withdrawalID {
		t.Fatalf("the claim at exactly its amount and fee = %+v, %v; want the payout", execution, err)
	}
	if err := checkReserve(f.db, *execution, testFeeDrops); err != nil {
		t.Fatalf("the fence at exactly its amount and fee: %v", err)
	}
	f.spendable(t, payoutDrops+testFeeDrops-1)
	if err := checkReserve(f.db, *execution, testFeeDrops); !errors.Is(err, ErrReserveUnmet) {
		t.Fatalf("the fence one drop short = %v, want %v", err, ErrReserveUnmet)
	}
}
