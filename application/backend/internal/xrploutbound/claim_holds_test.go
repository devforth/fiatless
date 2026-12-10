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

// The withdrawal_reservations rows the transaction has read, by any scan.
func holdReads(t *testing.T, tx *gorm.DB) int64 {
	t.Helper()
	var reads int64
	if err := tx.Raw(`
		SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
		 WHERE relname = 'withdrawal_reservations'`).Row().Scan(&reads); err != nil {
		t.Fatalf("count the transaction's hold reads: %v", err)
	}
	return reads
}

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
// the payouts wait read no more holds behind 220 issued payouts the treasury's line cannot fund than behind 20.
func TestTheXRPLGateReadsTheHoldsOncePerStatementWhateverTheQueue(t *testing.T) {
	t.Parallel()
	const holders, small, large = 50, 20, 220
	f := newIssuedFixture(t, false)
	f.payable(t)
	// One on the line, two a payout: XRP pays every fee, the line none of them.
	f.trustLine(t, treasuryAddress, exactIssuedAmount, "1", false, false, true)
	f.idle(t)
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour' WHERE id = ?`,
		f.withdrawalID)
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
			before := holdReads(t, tx)
			if _, err := store.claimFundable(context.Background(), "reads-probe", networks, time.Minute,
				testFeeDrops, false); !errors.Is(err, ErrNoWork) {
				t.Fatalf("the claim behind %d issued payouts the line cannot fund = %v, want no work", queued, err)
			}
			if err := store.markHeldBack(context.Background(), networks, testFeeDrops, false); err != nil {
				t.Fatalf("mark the payouts waiting: %v", err)
			}
			read = holdReads(t, tx) - before
			var marked int
			if err := tx.Raw(`SELECT count(*) FROM withdrawals WHERE chain_asset_id = ? AND last_error = ?`,
				f.issuedAssetID, fundsHeldBackCode).Scan(&marked).Error; err != nil || marked != queued {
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
// so the treasury that funds it alone still funds it, at the gate and at the fence. One unit less does not.
func TestAnXRPLPayoutsOwnHoldsNeverComeOffItsOwnHeadroom(t *testing.T) {
	t.Parallel()
	t.Run("XRP", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.holding(t, f.withdrawalID, "12.5", "0.000012")
		f.fundsItAlone(t, f.withdrawalID, ErrReserveUnmet, func(exactly bool) {
			if exactly {
				f.spendable(t, payoutDrops+testFeeDrops)
			} else {
				f.spendable(t, payoutDrops+testFeeDrops-1)
			}
		})
	})
	t.Run("issued", func(t *testing.T) {
		t.Parallel()
		f := newIssuedFixture(t, false)
		f.payable(t)
		f.idle(t)
		f.holding(t, f.withdrawalID, exactIssuedAmount, "0.000012")
		f.fundsItAlone(t, f.withdrawalID, ErrIssuedFundsUnmet, func(exactly bool) {
			if exactly {
				f.trustLine(t, treasuryAddress, exactIssuedAmount, exactIssuedAmount, false, false, true)
			} else {
				f.trustLine(t, treasuryAddress, exactIssuedAmount, "9999999999999998", false, false, true)
			}
		})
	})
}

// An issued payout of amount, created age ago.
func (f *issuedFixture) issuedPayout(t *testing.T, amount string, age time.Duration) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
			max_attempts, next_attempt_at, requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, ?::numeric, 'address', ?, 'normal', 'queued', 10, now(), 'xrpl-test',
			now() - make_interval(secs => ?), now() - make_interval(secs => ?), gen_random_uuid()::text)`,
		id, f.blockchainID, f.issuedAssetID, amount, destinationAddress, age.Seconds(), age.Seconds())
	return id
}

// A rejected send requeues with its line holds; once its window has closed they can never spend, so they hold back no
// other issued payout. Either 3 USD fits the 5 on the line alone; both do not.
func TestTwoRejectedIssuedPayoutsDoNotHoldEachOtherBackForever(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	f.payable(t)
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour' WHERE id IN (?, ?)`,
		f.withdrawalID, f.fixture.withdrawalID)
	first, second := f.issuedPayout(t, "3", 2*time.Hour), f.issuedPayout(t, "3", time.Hour)
	ctx, networks := context.Background(), []uuid.UUID{f.blockchainID}
	var sends []PreparedTransaction
	for _, want := range []uuid.UUID{first, second} {
		execution, err := f.store.Claim(ctx, "issued-worker", networks, 5*time.Minute)
		if err != nil || execution.Lease.WithdrawalID != want {
			t.Fatalf("claimed %+v, %v; want %s", execution, err, want)
		}
		prepared, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, f.request(7, 1000))
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		sends = append(sends, prepared)
	}
	for _, prepared := range sends {
		if _, err := f.store.Broadcast(ctx, prepared, 0, func(context.Context, string) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("tefBAD_AUTH")
		}); err != nil {
			t.Fatalf("broadcast: %v", err)
		}
	}
	f.trustLine(t, treasuryAddress, exactIssuedAmount, "5", false, false, true)
	// While the windows are open a rejected send could still land, so its holds count.
	if _, err := f.store.claimFundable(ctx, "issued-worker", networks, time.Minute, testFeeDrops, false); !errors.Is(err,
		ErrNoWork) {
		t.Fatalf("the claim while both windows are open = %v, want no work", err)
	}
	f.ingestThrough(t, closedAfter(1020))
	execution, err := f.store.claimFundable(ctx, "issued-worker", networks, time.Minute, testFeeDrops, false)
	if err != nil || execution.Lease.WithdrawalID != first {
		t.Fatalf("the claim once both sends are provably absent = %+v, %v; want the older payout", execution, err)
	}
}

// fund sets the treasury to exactly the payout's amount and fee, or one unit less.
func (f *fixture) fundsItAlone(t *testing.T, withdrawalID uuid.UUID, refusal error, fund func(exactly bool)) {
	t.Helper()
	ctx, networks := context.Background(), []uuid.UUID{f.blockchainID}
	fund(false)
	if _, err := f.store.claimFundable(ctx, "own-holds", networks, time.Minute, testFeeDrops, false); !errors.Is(err,
		ErrNoWork) {
		t.Fatalf("the claim one unit short = %v, want no work", err)
	}
	fund(true)
	execution, err := f.store.claimFundable(ctx, "own-holds", networks, time.Minute, testFeeDrops, false)
	if err != nil || execution.Lease.WithdrawalID != withdrawalID {
		t.Fatalf("the claim at exactly its amount and fee = %+v, %v; want the payout", execution, err)
	}
	if err := checkReserve(f.db, *execution, testFeeDrops); err != nil {
		t.Fatalf("the fence at exactly its amount and fee: %v", err)
	}
	fund(false)
	if err := checkReserve(f.db, *execution, testFeeDrops); !errors.Is(err, refusal) {
		t.Fatalf("the fence one unit short = %v, want %v", err, refusal)
	}
}
