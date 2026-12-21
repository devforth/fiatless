package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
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

// The gate reads each hold once per statement, not once per payout it walks: the claim reads no more holds behind
// 220 USDT payouts the treasury cannot fund than behind 20.
func TestTheTronGateReadsTheHoldsOncePerStatementWhateverTheQueue(t *testing.T) {
	t.Parallel()
	const holders, small, large = 50, 20, 220
	f := newAdoptionFixture(t)
	prices := pricedAt(100)
	token, _ := f.usdtPayout(t, &prices)
	f.inFlight(t, token.withdrawalID, holders)
	f.queueLike(t, token.withdrawalID, small-1)
	reading := TreasuryReading{Balances: map[uuid.UUID]*big.Int{
		f.assetID: big.NewInt(plentySun), token.assetID: big.NewInt(0),
	}}
	fee := big.NewInt(treasuryMaximumFeeSun)
	reads := func(queued int) int64 {
		var read int64
		_ = f.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			before := holdReads(t, tx)
			if _, err := store.claimFundable(context.Background(), "reads-probe", f.networks(), time.Minute, reading,
				fee); !errors.Is(err, ErrNoWork) {
				t.Fatalf("the claim behind %d USDT payouts the treasury cannot fund = %v, want no work", queued, err)
			}
			read = holdReads(t, tx) - before
			return errors.New("rolled back")
		})
		t.Logf("the claim behind %d payouts read %d holds", queued, read)
		return read
	}
	behindSmall := reads(small)
	f.queueLike(t, token.withdrawalID, large-small)
	if grown := reads(large) - behindSmall; grown >= (large-small)*holders {
		t.Fatalf("200 more payouts read %d more holds: the gate reads every hold for each payout it walks", grown)
	}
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
			before := holdReads(t, tx)
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("a sweep cycle behind %d sweeps: %v", queued, err)
			}
			read = holdReads(t, tx) - before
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

// Every table and index as if never analyzed.
const clearStatistics = `
	DO $$
	DECLARE
	    relation record;
	BEGIN
	    FOR relation IN
	        SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	         WHERE n.nspname = 'public' AND c.relkind IN ('r', 'i')
	    LOOP
	        PERFORM pg_clear_relation_stats('public', relation.relname);
	    END LOOP;
	    FOR relation IN
	        SELECT c.relname, a.attname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	          JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
	         WHERE n.nspname = 'public' AND c.relkind = 'r'
	    LOOP
	        PERFORM pg_clear_attribute_stats('public', relation.relname, relation.attname, false);
	    END LOOP;
	END $$`

// The statistics a scale test runs under in turn: from before its rows, none but one table's (autovacuum's first
// analyze after a clear takes one), none, and fresh.
func statisticsStates(t *testing.T, db *gorm.DB, run func(state string)) {
	t.Helper()
	for _, state := range []struct{ label, sql, analyze string }{
		{"statistics from before the queue", "", ""},
		{"no statistics but the withdrawals'", clearStatistics, "withdrawals"},
		{"no statistics but the holds'", clearStatistics, "withdrawal_reservations"},
		{"no statistics", clearStatistics, ""},
		{"fresh statistics", "VACUUM ANALYZE", ""},
	} {
		if state.sql != "" {
			mustExec(t, db, state.sql)
		}
		if state.analyze != "" {
			mustExec(t, db, `ANALYZE `+state.analyze)
		}
		run(state.label)
	}
}

// 200,000 USDT payouts the treasury cannot fund (it holds no USDT; the ledger covers each) wait while 2,000 payouts in
// flight each hold a principal and a fee. A TRX payout the treasury can fund, queued behind them, goes out in the first
// cycle on statistics from before them all; then in every statistics state an idle cycle, and the record alone, stay
// well inside the run. Each waiting payout is named, and none is written.
func TestAPayoutTheTreasuryCanFundGoesOutBehindTwoHundredThousandItCannotAndTwoThousandHolds(t *testing.T) {
	testutil.Budget(t)
	const queued, holders = 200_000, 2_000
	run := LeaseDuration + broadcastTimeout
	bound := run / 16
	f := newAdoptionFixture(t)
	prices := pricedAt(100)
	token, node := f.usdtPayout(t, &prices)
	node.tokens = 0
	for _, table := range []string{"withdrawals", "withdrawal_reservations"} {
		mustExec(t, f.db, `ANALYZE `+table)
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	f.queueLike(t, token.withdrawalID, queued-1)
	f.inFlight(t, token.withdrawalID, holders)
	fundable := f.seedPayout(t, f.assetID, "2.5")
	reading := TreasuryReading{Balances: map[uuid.UUID]*big.Int{
		f.assetID: big.NewInt(plentySun), token.assetID: big.NewInt(0),
	}}
	cycle := func(worker *Worker, label string) {
		ctx, cancel := context.WithTimeout(context.Background(), run)
		defer cancel()
		began := time.Now()
		err := worker.ProcessNext(ctx)
		took := time.Since(began)
		t.Logf("%s took %s of its %s run", label, took.Round(time.Millisecond), run)
		if err != nil {
			t.Fatalf("%s after %s: %v", label, took.Round(time.Millisecond), err)
		}
		if took > bound {
			t.Errorf("%s took %s, past its %s", label, took.Round(time.Millisecond), bound)
		}
	}
	f.shippedWorker(t, node, func(worker *Worker) {
		cycle(worker, "the first cycle")
		statisticsStates(t, f.db, func(state string) {
			cycle(worker, "an idle cycle on "+state)
			began := time.Now()
			if err := f.store.recordTreasuryHeadroom(context.Background(), reading,
				big.NewInt(treasuryMaximumFeeSun)); err != nil {
				t.Fatalf("the record on %s: %v", state, err)
			}
			took := time.Since(began)
			t.Logf("the record alone on %s took %s", state, took.Round(time.Millisecond))
			if took > time.Second {
				t.Errorf("the record alone on %s took %s, past 1s", state, took.Round(time.Millisecond))
			}
		})
	})
	if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		fundable); got != "broadcast/1" || node.sent != 1 {
		t.Fatalf("the TRX payout behind them is %s and sent %d times, want broadcast/1 and once", got, node.sent)
	}
	if got := f.scalar(t, `SELECT count(*) FROM withdrawals AS w WHERE w.chain_asset_id = ? AND w.status = 'queued'
		AND w.attempt_count = 0 AND w.last_error IS NULL AND `+sqlfrag.TreasuryShort("w"), token.assetID); got != queued {
		t.Fatalf("%d USDT payouts wait named and unspent, want %d", got, queued)
	}
}

// 20,000 payouts in flight beside 200,000 the treasury cannot fund: the record reads each kind of hold a fixed number
// of times per statement, so it stays inside a second in every statistics state; the claim beside it is measured.
func TestTheTronHeadroomRecordStaysInsideASecondBesideTwentyThousandInFlight(t *testing.T) {
	testutil.Budget(t)
	const queued, holders = 200_000, 20_000
	f := newAdoptionFixture(t)
	prices := pricedAt(100)
	token, _ := f.usdtPayout(t, &prices)
	for _, table := range []string{"withdrawals", "withdrawal_reservations"} {
		mustExec(t, f.db, `ANALYZE `+table)
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	f.queueLike(t, token.withdrawalID, queued-1)
	f.inFlight(t, token.withdrawalID, holders)
	reading := TreasuryReading{Balances: map[uuid.UUID]*big.Int{
		f.assetID: big.NewInt(plentySun), token.assetID: big.NewInt(0),
	}}
	fee := big.NewInt(treasuryMaximumFeeSun)
	statisticsStates(t, f.db, func(state string) {
		began := time.Now()
		if err := f.store.recordTreasuryHeadroom(context.Background(), reading, fee); err != nil {
			t.Fatalf("the record on %s: %v", state, err)
		}
		took := time.Since(began)
		began = time.Now()
		_, err := f.store.claimFundable(context.Background(), "scale-probe", f.networks(), time.Minute, reading, fee)
		claimed := time.Since(began)
		t.Logf("on %s: the record took %s, the idle claim %s", state, took.Round(time.Millisecond),
			claimed.Round(time.Millisecond))
		if !errors.Is(err, ErrNoWork) {
			t.Fatalf("the claim on %s = %v, want no work", state, err)
		}
		if took > time.Second {
			t.Errorf("the record on %s took %s, past 1s", state, took.Round(time.Millisecond))
		}
	})
	if got := f.scalar(t, `SELECT count(*) FROM withdrawals AS w WHERE w.chain_asset_id = ? AND w.status = 'queued'
		AND `+sqlfrag.TreasuryShort("w"), token.assetID); got != queued {
		t.Fatalf("%d USDT payouts named, want %d", got, queued)
	}
}

// 200,000 queued native sweeps, each capped above what the native ledger can still hold, behind 2,000 payouts in flight
// holding 4,000 holds on that account: an idle sweep cycle reads the holdable once per statement, so it stays well
// inside its run in every statistics state.
func TestAnIdleTronSweepCycleBehindTwoHundredThousandSweepsAndFourThousandHoldsStaysInsideItsRun(t *testing.T) {
	testutil.Budget(t)
	const queued, holders = 200_000, 2_000
	run := LeaseDuration + broadcastTimeout
	bound := run / 16
	f := newSweepFixture(t)
	wallet, deposit := f.depositWallet(t, 8)
	template := f.sweep(t, f.db, sweepRow{asset: f.assetID, wallet: wallet, address: deposit, amount: "4.68",
		maxFee: nativeSweepCapSun})
	f.setLedger(t, f.assetID, "0.319999")
	for _, table := range []string{"withdrawals", "withdrawal_reservations"} {
		mustExec(t, f.db, `ANALYZE `+table)
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	f.sweepsLike(t, template, queued-1)
	f.inFlight(t, f.withdrawalID, holders)
	f.sweepAsRuntime(t, &sweepNode{}, func(worker *SweepWorker) {
		statisticsStates(t, f.db, func(state string) {
			ctx, cancel := context.WithTimeout(context.Background(), run)
			defer cancel()
			began := time.Now()
			err := worker.ProcessNext(ctx)
			took := time.Since(began)
			t.Logf("an idle sweep cycle on %s took %s of its %s run", state, took.Round(time.Millisecond), run)
			if err != nil {
				t.Fatalf("the sweep cycle on %s after %s: %v", state, took.Round(time.Millisecond), err)
			}
			if took > bound {
				t.Errorf("the sweep cycle on %s took %s, past %s", state, took.Round(time.Millisecond), bound)
			}
		})
	})
	if got := f.scalar(t, `SELECT count(*) FROM withdrawals WHERE kind = 'sweep' AND status = 'queued'
		AND attempt_count = 0`); got != queued {
		t.Fatalf("%d sweeps wait unclaimed, want %d", got, queued)
	}
}
