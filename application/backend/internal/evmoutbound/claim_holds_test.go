package evmoutbound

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

// count payouts like template due now; or, given held, sent and not yet settled, each holding held as its principal
// and its fee. Written with the guards off.
func copiesOf(t *testing.T, db *gorm.DB, template uuid.UUID, count int, held string) {
	t.Helper()
	if held == "" {
		testutil.MustExec(t, db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
				fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
			) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount, 'address', destination_address,
			         'normal', 'queued', clock_timestamp(), 'evm-queue', clock_timestamp(), clock_timestamp(),
			         gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, template)
		return
	}
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, tx_hash, broadcast_at, attempt_count, requested_by, created_at, updated_at, external_id
			) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount, 'address', destination_address, 'normal',
			         'broadcast', NULL, '0x' || md5(random()::text) || md5(random()::text), now(), 1, 'evm-in-flight',
			         now(), now(), gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, template)
	})
	testutil.WithTriggersDisabled(t, db, "withdrawal_reservations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
			       purpose, amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), holder.id, account.id, holder.blockchain_id, account.chain_asset_id,
			       hold.purpose, ?::numeric, 'active', 1, gen_random_uuid(), 'evm-in-flight'
			  FROM withdrawals AS holder
			 CROSS JOIN (VALUES ('principal'), ('network_fee')) AS hold (purpose)
			  JOIN ledger_accounts AS account ON account.chain_asset_id = holder.chain_asset_id
			 WHERE holder.requested_by = 'evm-in-flight'
			   AND NOT EXISTS (SELECT 1 FROM withdrawal_reservations AS held WHERE held.withdrawal_id = holder.id)`,
			held)
	})
}

// The gate reads each hold once per statement, not once per payout it walks: the claim and the mark naming why
// the payouts wait read no more holds behind 220 payouts the treasury cannot fund than behind 20.
func TestTheEVMGateReadsTheHoldsOncePerStatementWhateverTheQueue(t *testing.T) {
	t.Parallel()
	const holders, small, large = 50, 20, 220
	fixture := seedPreparationFixture(t)
	template := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1000")
	copiesOf(t, fixture.db, template, holders, "0.000001")
	copiesOf(t, fixture.db, template, small-1, "")
	networks := []uuid.UUID{fixture.blockchainID}
	reading := treasuryReading{fixture.nativeAssetID: treasuryBalance{
		blockchainID: fixture.blockchainID, atomic: big.NewInt(0), maximumFee: big.NewInt(feeCeilingWei),
	}}
	reads := func(queued int) int64 {
		var read int64
		// Rolled back, so each queue is marked from scratch.
		_ = fixture.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			before := holdReads(t, tx)
			if _, err := store.claimFundable(context.Background(), "reads-probe", time.Minute, networks,
				reading); !errors.Is(err, ErrNoWithdrawal) {
				t.Fatalf("the claim behind %d payouts the treasury cannot fund = %v, want none", queued, err)
			}
			if err := store.markTreasuryHeldBack(context.Background(), reading); err != nil {
				t.Fatalf("mark the payouts waiting: %v", err)
			}
			read = holdReads(t, tx) - before
			var marked int
			if err := tx.Raw(`SELECT count(*) FROM withdrawals WHERE status = 'queued' AND last_error = ?`,
				treasuryHeldBackCode).Scan(&marked).Error; err != nil || marked != queued {
				t.Fatalf("%d of %d payouts named as waiting on the treasury (%v)", marked, queued, err)
			}
			return errors.New("rolled back")
		})
		t.Logf("the claim and the mark behind %d payouts read %d holds", queued, read)
		return read
	}
	behindSmall := reads(small)
	copiesOf(t, fixture.db, template, large-small, "")
	if grown := reads(large) - behindSmall; grown >= (large-small)*holders {
		t.Fatalf("200 more payouts read %d more holds: the gate reads every hold for each payout it walks", grown)
	}
}
