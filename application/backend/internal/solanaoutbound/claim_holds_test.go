package solanaoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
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

// count payouts like template due now; or, given held, sent and not yet settled, each holding held of its asset and
// a fee of it in SOL. Written with the guards off.
func (f *fixture) copies(t *testing.T, template uuid.UUID, count int, held string) {
	t.Helper()
	if held == "" {
		mustExec(t, f.db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
				fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
			) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount, destination_type, destination_address,
			         'normal', 'queued', clock_timestamp(), 'solana-queue', clock_timestamp(), clock_timestamp(),
			         gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, template)
		return
	}
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, tx_hash, broadcast_at, attempt_count, requested_by, created_at, updated_at, external_id
			) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount, destination_type, destination_address,
			         'normal', 'broadcast', NULL, md5(random()::text) || md5(random()::text), now(), 1,
			         'solana-in-flight', now(), now(), gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, template)
	})
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
			       purpose, amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), holder.id, account.id, holder.blockchain_id, account.chain_asset_id,
			       hold.purpose, ?::numeric, 'active', 1, gen_random_uuid(), 'solana-in-flight'
			  FROM withdrawals AS holder
			 CROSS JOIN (VALUES ('principal'), ('network_fee')) AS hold (purpose)
			  JOIN ledger_accounts AS account
			    ON account.chain_asset_id = CASE hold.purpose WHEN 'principal' THEN holder.chain_asset_id ELSE ? END
			 WHERE holder.requested_by = 'solana-in-flight'
			   AND NOT EXISTS (SELECT 1 FROM withdrawal_reservations AS held WHERE held.withdrawal_id = holder.id)`,
			held, f.nativeAssetID)
	})
}

// The gate reads each hold once per statement, not once per payout it walks: the claim and the mark naming why
// the payouts wait read no more holds behind 220 token payouts the treasury cannot fund than behind 20.
func TestTheSolanaGateReadsTheHoldsOncePerStatementWhateverTheQueue(t *testing.T) {
	t.Parallel()
	const holders, small, large = 50, 20, 220
	f := newSPLFixture(t)
	f.copies(t, f.withdrawalID, holders, "0.000001")
	f.copies(t, f.withdrawalID, small-1, "")
	treasury := fundedTreasury
	treasury.Tokens = map[uuid.UUID]uint64{f.assetID: 0}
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
			if _, err := store.claimFundable(context.Background(), "reads-probe", networks, time.Minute, treasury,
				testFee); !errors.Is(err, ErrNoWork) {
				t.Fatalf("the claim behind %d token payouts the treasury cannot fund = %v, want no work", queued, err)
			}
			if err := store.markHeldBack(context.Background(), networks, treasury, testFee); err != nil {
				t.Fatalf("mark the payouts waiting: %v", err)
			}
			read = holdReads(t, tx) - before
			var marked int
			if err := tx.Raw(`SELECT count(*) FROM withdrawals WHERE chain_asset_id = ? AND last_error = ?`,
				f.assetID, fundsHeldBackCode).Scan(&marked).Error; err != nil || marked != queued {
				t.Fatalf("%d of %d payouts named as waiting on the treasury (%v)", marked, queued, err)
			}
			return errors.New("rolled back")
		})
		t.Logf("the claim and the mark behind %d payouts read %d holds", queued, read)
		return read
	}
	behindSmall := reads(small)
	f.copies(t, f.withdrawalID, large-small, "")
	if grown := reads(large) - behindSmall; grown >= (large-small)*holders {
		t.Fatalf("200 more payouts read %d more holds: the gate reads every hold for each payout it walks", grown)
	}
}

// The sweep gate reads the sends' holds once per statement, not once per sweep it walks: the claim and the mark naming
// why the sweeps wait read no more holds behind 220 sweeps the treasury cannot carry than behind 20.
func TestTheSolanaSweepGateReadsTheHoldsOncePerStatementWhateverTheQueue(t *testing.T) {
	t.Parallel()
	const holders, small, large = 50, 20, 220
	s := newSweepFixture(t)
	template := s.sweep(t, s.nativeAssetID, "1", sweepFee)
	sweepsLike := func(count int) {
		testutil.WithTriggersDisabled(t, s.db, "withdrawals", func(tx *gorm.DB) {
			mustExec(t, tx, `
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address, max_fee_atomic, amount,
					destination_type, destination_address, fee_policy, status, max_attempts, next_attempt_at,
					requested_by, created_at, updated_at)
				SELECT gen_random_uuid(), blockchain_id, chain_asset_id, kind, source_wallet_id,
				       encode(sha256(gen_random_uuid()::text::bytea), 'hex'), max_fee_atomic, amount, destination_type,
				       destination_address, fee_policy, status, max_attempts, next_attempt_at, requested_by,
				       clock_timestamp(), clock_timestamp()
				  FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, template)
		})
	}
	sweepsLike(small - 1)
	s.copies(t, s.seedWithdrawal(t, s.nativeAssetID, destinationPubkey), holders, "0.000001")
	mustExec(t, s.db, `UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp()
		 WHERE blockchain_id = ?`, s.blockchainID)
	networks := []uuid.UUID{s.blockchainID}
	// A treasury holding nothing carries no sweep.
	payer := feePayer{fee: sweepFee, rent: map[uuid.UUID]int64{}}
	reads := func(queued int) int64 {
		var read int64
		// Rolled back, so each queue is marked from scratch.
		_ = s.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			before := holdReads(t, tx)
			if _, err := store.claimSweep(context.Background(), WorkerConfig{
				Owner: SweepOwner, NetworkIDs: networks, LeaseDuration: time.Minute,
			}, payer); !errors.Is(err, ErrNoWork) {
				t.Fatalf("the claim behind %d sweeps the treasury cannot carry = %v, want no work", queued, err)
			}
			if err := store.markWaiting(context.Background(), networks, payer.heldBackReason(),
				outbound.ClaimedKinds("candidate", true)); err != nil {
				t.Fatalf("mark the sweeps waiting: %v", err)
			}
			read = holdReads(t, tx) - before
			var marked int
			if err := tx.Raw(`SELECT count(*) FROM withdrawals WHERE kind = 'sweep' AND last_error = ?`,
				treasuryHeldBackCode).Scan(&marked).Error; err != nil || marked != queued {
				t.Fatalf("%d of %d sweeps named as waiting on the treasury (%v)", marked, queued, err)
			}
			return errors.New("rolled back")
		})
		t.Logf("the claim and the mark behind %d sweeps read %d holds", queued, read)
		return read
	}
	behindSmall := reads(small)
	sweepsLike(large - small)
	if grown := reads(large) - behindSmall; grown >= (large-small)*holders {
		t.Fatalf("200 more sweeps read %d more holds: the gate reads every hold for each sweep it walks", grown)
	}
}

// The payout holds principal of its asset and fee in SOL, as a send not yet proven absent leaves it back in the
// queue. Written with the hold guard off.
func (f *fixture) holding(t *testing.T, principal, fee string) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
			       purpose, amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), payout.id, account.id, payout.blockchain_id, account.chain_asset_id,
			       hold.purpose, hold.amount, 'active', 1, gen_random_uuid(), 'solana-holding'
			  FROM withdrawals AS payout
			 CROSS JOIN (VALUES ('principal', ?::numeric), ('network_fee', ?::numeric)) AS hold (purpose, amount)
			  JOIN ledger_accounts AS account
			    ON account.chain_asset_id = CASE hold.purpose WHEN 'principal' THEN payout.chain_asset_id ELSE ? END
			 WHERE payout.id = ?`, principal, fee, f.nativeAssetID, f.withdrawalID)
	})
}

// A payout back in the queue with the holds of a send not yet proven absent: they are its own, never another payout's
// in flight, so the treasury that funds it alone still funds it, at the gate and at the fence. One unit less does not.
func TestASolanaPayoutsOwnHoldsNeverComeOffItsOwnHeadroom(t *testing.T) {
	t.Parallel()
	t.Run("SOL", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.holding(t, "2.5", "0.000005")
		exactly, short := fundedTreasury, fundedTreasury
		exactly.Lamports = payoutLamports + testFee + treasuryKeeps
		short.Lamports = exactly.Lamports - 1
		f.fundsItAlone(t, exactly, short, ErrTreasuryRentFloor)
	})
	t.Run("SPL", func(t *testing.T) {
		t.Parallel()
		f := newSPLFixture(t)
		f.holding(t, "2.5", "0.000005")
		exactly, short := fundedTreasury, fundedTreasury
		exactly.Tokens = map[uuid.UUID]uint64{f.assetID: 2_500_000}
		short.Tokens = map[uuid.UUID]uint64{f.assetID: 2_499_999}
		f.fundsItAlone(t, exactly, short, ErrTreasuryTokensShort)
	})
}

func (f *fixture) fundsItAlone(t *testing.T, exactly, short TreasuryBalance, refusal error) {
	t.Helper()
	ctx, networks := context.Background(), []uuid.UUID{f.blockchainID}
	if _, err := f.store.claimFundable(ctx, "own-holds", networks, time.Minute, short, testFee); !errors.Is(err,
		ErrNoWork) {
		t.Fatalf("the claim one unit short = %v, want no work", err)
	}
	execution, err := f.store.claimFundable(ctx, "own-holds", networks, time.Minute, exactly, testFee)
	if err != nil || execution.Lease.WithdrawalID != f.withdrawalID {
		t.Fatalf("the claim at exactly its amount and fee = %+v, %v; want the payout", execution, err)
	}
	if err := checkTreasuryFloor(f.db, execution.Lease, exactly, testFee); err != nil {
		t.Fatalf("the fence at exactly its amount and fee: %v", err)
	}
	if err := checkTreasuryFloor(f.db, execution.Lease, short, testFee); !errors.Is(err, refusal) {
		t.Fatalf("the fence one unit short = %v, want %v", err, refusal)
	}
}
