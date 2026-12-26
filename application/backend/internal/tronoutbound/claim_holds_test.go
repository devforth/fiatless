package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// count more payouts like template, due now and newer than every row before them.
func (f adoptionFixture) queueLike(t *testing.T, template uuid.UUID, count int) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type,
			destination_address, fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
		) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount, 'address',
		         destination_address, 'normal', 'queued', now(), 'tron-treasury-test', clock_timestamp(),
		         clock_timestamp(), gen_random_uuid()::text
		    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, template)
}

// count payouts like template sent and not yet settled, each holding its principal and a fee on TRX as signing left
// them. Written with the guards off.
func (f adoptionFixture) inFlight(t *testing.T, template uuid.UUID, count int) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, tx_hash, broadcast_at, attempt_count, requested_by, created_at, updated_at, external_id
			) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount, 'address', destination_address, 'normal',
			         'broadcast', NULL, md5(random()::text) || md5(random()::text), now(), 1, 'tron-in-flight', now(),
			         now(), gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, template)
	})
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
			       purpose, amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), holder.id, account.id, holder.blockchain_id, account.chain_asset_id,
			       hold.purpose, 0.000001, 'active', 1, gen_random_uuid(), 'tron-in-flight'
			  FROM withdrawals AS holder
			  JOIN chain_assets AS native ON native.blockchain_id = holder.blockchain_id AND native.standard = 'native'
			 CROSS JOIN (VALUES ('principal'), ('network_fee')) AS hold (purpose)
			  JOIN ledger_accounts AS account
			    ON account.chain_asset_id = CASE hold.purpose WHEN 'principal' THEN holder.chain_asset_id ELSE native.id END
			 WHERE holder.requested_by = 'tron-in-flight'
			   AND NOT EXISTS (SELECT 1 FROM withdrawal_reservations AS held WHERE held.withdrawal_id = holder.id)`)
	})
}

// count more sweeps like template, due now, each from an address of its own. Written with the guards off.
func (f sweepFixture) sweepsLike(t *testing.T, template uuid.UUID, count int) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address, max_fee_atomic, amount,
				destination_type, destination_address, fee_policy, status, next_attempt_at, max_attempts, requested_by,
				created_at, updated_at)
			SELECT gen_random_uuid(), blockchain_id, chain_asset_id, kind, source_wallet_id,
			       'T' || substr(encode(sha256(gen_random_uuid()::text::bytea), 'hex'), 1, 33), max_fee_atomic, amount,
			       destination_type, destination_address, fee_policy, status, next_attempt_at, max_attempts,
			       requested_by, clock_timestamp(), clock_timestamp()
			  FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, template)
	})
}

// The sweep gate reads the ledger's holds once per statement, not once per sweep it walks: a claim behind 220 sweeps
// whose fee the ledger cannot hold reads no more holds than behind 20.
func TestTheTronSweepGateReadsTheHoldsOncePerStatementWhateverTheQueue(t *testing.T) {
	t.Parallel()
	const holders, small, large = 50, 20, 220
	f := newSweepFixture(t)
	wallet, deposit := f.depositWallet(t, 8)
	template := f.sweep(t, f.db, sweepRow{asset: f.assetID, wallet: wallet, address: deposit, amount: "4.68",
		maxFee: nativeSweepCapSun})
	f.setLedger(t, f.assetID, "0.319999")
	f.sweepsLike(t, template, small-1)
	f.inFlight(t, f.withdrawalID, holders)
	reads := func(queued int) int64 {
		var read int64
		_ = f.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			worker := f.sweepWorker(t, store, &sweepNode{}, agreeingTronscan{}, ExpirationWindow)
			before := testutil.RowsRead(t, tx, "withdrawal_reservations")
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("a sweep cycle behind %d sweeps: %v", queued, err)
			}
			read = testutil.RowsRead(t, tx, "withdrawal_reservations") - before
			var claimed int
			if err := tx.Raw(`SELECT count(*) FROM withdrawals WHERE kind = 'sweep' AND status <> 'queued'`).
				Scan(&claimed).Error; err != nil || claimed != 0 {
				t.Fatalf("%d of %d sweeps claimed (%v), want none", claimed, queued, err)
			}
			return errors.New("rolled back")
		})
		t.Logf("the claim behind %d sweeps read %d holds", queued, read)
		return read
	}
	behindSmall := reads(small)
	f.sweepsLike(t, template, large-small)
	if grown := reads(large) - behindSmall; grown >= (large-small)*holders {
		t.Fatalf("200 more sweeps read %d more holds: the gate reads every hold for each sweep it walks", grown)
	}
}

// An active hold of amount for purpose on the asset's account, written with the hold guard off.
func (f adoptionFixture) hold(t *testing.T, withdrawalID, assetID uuid.UUID, purpose, amount string) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
			       purpose, amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), ?, account.id, account.blockchain_id, account.chain_asset_id, ?, ?::numeric,
			       'active', 1, gen_random_uuid(), 'tron-own-holds'
			  FROM ledger_accounts AS account WHERE account.chain_asset_id = ?`, withdrawalID, purpose, amount, assetID)
	})
}

// A payout back in the queue with the holds of a send not yet proven absent: they are its own, never another payout's
// in flight, so the treasury that funds it alone still funds it, at the gate and at the fence. One sun less does not.
func TestATronPayoutsOwnHoldsNeverComeOffItsOwnHeadroom(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	f.hold(t, f.withdrawalID, f.assetID, "principal", "2.5")
	f.hold(t, f.withdrawalID, f.assetID, "network_fee", "1.1")
	fee := big.NewInt(treasuryMaximumFeeSun)
	funds := func(sun int64) TreasuryReading {
		return TreasuryReading{Balances: map[uuid.UUID]*big.Int{f.assetID: big.NewInt(sun)}}
	}
	exactly := funds(nativePayoutSun + treasuryMaximumFeeSun)
	short := funds(nativePayoutSun + treasuryMaximumFeeSun - 1)
	ctx := context.Background()
	if _, err := f.store.claimFundable(ctx, "own-holds", f.networks(), time.Minute, short, fee); !errors.Is(err,
		ErrNoWork) {
		t.Fatalf("the claim one sun short = %v, want no work", err)
	}
	execution, err := f.store.claimFundable(ctx, "own-holds", f.networks(), time.Minute, exactly, fee)
	if err != nil || execution.Lease.WithdrawalID != f.withdrawalID {
		t.Fatalf("the claim at exactly its amount and fee = %+v, %v; want the payout", execution, err)
	}
	if err := checkTreasury(f.db, execution.Lease, exactly, fee); err != nil {
		t.Fatalf("the fence at exactly its amount and fee: %v", err)
	}
	if err := checkTreasury(f.db, execution.Lease, short, fee); !errors.Is(err, ErrTreasuryUnderfunded) {
		t.Fatalf("the fence one sun short = %v, want ErrTreasuryUnderfunded", err)
	}
}
