package bitcoinoutbound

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

// count payouts like the fixture's due now; or, given held, sent and not yet settled, each holding held as its
// principal and its fee. Written with the guards off.
func (f *outboundFixture) copies(t *testing.T, count int, held string) {
	t.Helper()
	if held == "" {
		mustExec(t, f.db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
				fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
			) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount, 'address', destination_address,
			         'normal', 'queued', clock_timestamp(), 'bitcoin-queue', clock_timestamp(), clock_timestamp(),
			         gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, f.withdrawalID)
		return
	}
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, tx_hash, broadcast_at, attempt_count, requested_by, created_at, updated_at, external_id
			) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount, 'address', destination_address, 'normal',
			         'broadcast', NULL, md5(random()::text) || md5(random()::text), now(), 1, 'bitcoin-in-flight',
			         now(), now(), gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, f.withdrawalID)
	})
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
			       purpose, amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), holder.id, account.id, holder.blockchain_id, account.chain_asset_id,
			       hold.purpose, ?::numeric, 'active', 1, gen_random_uuid(), 'bitcoin-in-flight'
			  FROM withdrawals AS holder
			 CROSS JOIN (VALUES ('principal'), ('network_fee')) AS hold (purpose)
			  JOIN ledger_accounts AS account ON account.chain_asset_id = holder.chain_asset_id
			 WHERE holder.requested_by = 'bitcoin-in-flight'
			   AND NOT EXISTS (SELECT 1 FROM withdrawal_reservations AS held WHERE held.withdrawal_id = holder.id)`,
			held)
	})
}

// The gate reads each hold once per statement, not once per payout it walks: the claim and the mark naming why
// the payouts wait read no more holds behind 220 payouts the treasury's coins cannot fund than behind 20.
func TestTheBitcoinGateReadsTheHoldsOncePerStatementWhateverTheQueue(t *testing.T) {
	t.Parallel()
	const holders, small, large = 50, 20, 220
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 100_000)
	gate := feeGate{rate: 10, inputVBytes: f.worker(t, &stubNode{}, &stubFees{rate: 10}).inputVBytes}
	f.copies(t, holders, "0.00000001")
	f.copies(t, small-1, "")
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
				gate); !errors.Is(err, ErrNoWork) {
				t.Fatalf("the claim behind %d payouts the coins cannot fund = %v, want no work", queued, err)
			}
			if err := store.markHeldBack(context.Background(), networks, gate); err != nil {
				t.Fatalf("mark the payouts waiting: %v", err)
			}
			read = holdReads(t, tx) - before
			var marked int
			if err := tx.Raw(`SELECT count(*) FROM withdrawals WHERE status = 'queued' AND last_error = ?`,
				string(CodeTreasuryFundsInsufficient)).Scan(&marked).Error; err != nil || marked != queued {
				t.Fatalf("%d of %d payouts named as waiting on the treasury (%v)", marked, queued, err)
			}
			return errors.New("rolled back")
		})
		t.Logf("the claim and the mark behind %d payouts read %d holds", queued, read)
		return read
	}
	behindSmall := reads(small)
	f.copies(t, large-small, "")
	if grown := reads(large) - behindSmall; grown >= (large-small)*holders {
		t.Fatalf("200 more payouts read %d more holds: the gate reads every hold for each payout it walks", grown)
	}
}
