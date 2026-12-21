package evmoutbound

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

// The gate reads each hold once per statement, not once per payout it walks: the claim reads no more holds behind 220
// payouts the treasury cannot fund than behind 20.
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
			read = holdReads(t, tx) - before
			return errors.New("rolled back")
		})
		t.Logf("the claim behind %d payouts read %d holds", queued, read)
		return read
	}
	behindSmall := reads(small)
	copiesOf(t, fixture.db, template, large-small, "")
	if grown := reads(large) - behindSmall; grown >= (large-small)*holders {
		t.Fatalf("200 more payouts read %d more holds: the gate reads every hold for each payout it walks", grown)
	}
}

// count more sweeps like template, due now, each from an address of its own. Written with the guards off.
func sweepsLike(t *testing.T, db *gorm.DB, template uuid.UUID, count int) {
	t.Helper()
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address, max_fee_atomic, amount,
				destination_type, destination_address, fee_policy, status, next_attempt_at, max_attempts, requested_by)
			SELECT gen_random_uuid(), blockchain_id, chain_asset_id, kind, source_wallet_id,
			       '0x' || substr(encode(sha256(gen_random_uuid()::text::bytea), 'hex'), 1, 40), max_fee_atomic,
			       amount, destination_type, destination_address, fee_policy, status, next_attempt_at, max_attempts,
			       requested_by
			  FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, template)
	})
}

// The sweep gate reads the ledger's holds once per statement, not once per sweep it walks: the due read behind 220
// sweeps whose fee the ledger cannot hold reads no more holds than behind 20.
func TestTheEVMSweepGateReadsTheHoldsOncePerStatementWhateverTheQueue(t *testing.T) {
	t.Parallel()
	const holders, small, large = 50, 20, 220
	f := seedSweepFixture(t)
	// The fixture funds five ether: no ceiling of six is held.
	template := f.sweep(t, f.db, f.source(t, 70), f.nativeAssetID, "1", ether("6").String(), nil)
	sweepsLike(t, f.db, template, small-1)
	copiesOf(t, f.db, createPreparationWithdrawal(t, f.preparationFixture, f.nativeAssetID, "1.0"), holders,
		"0.000001")
	reads := func(queued int) int64 {
		var read int64
		_ = f.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			before := holdReads(t, tx)
			due, err := store.dueSweeps(context.Background(), []uuid.UUID{f.blockchainID}, testReorgDepth)
			if err != nil || len(due) != 0 {
				t.Fatalf("behind %d sweeps the ledger cannot hold the fee of, %d due (%v), want none", queued,
					len(due), err)
			}
			read = holdReads(t, tx) - before
			return errors.New("rolled back")
		})
		t.Logf("the due read behind %d sweeps read %d holds", queued, read)
		return read
	}
	behindSmall := reads(small)
	sweepsLike(t, f.db, template, large-small)
	if grown := reads(large) - behindSmall; grown >= (large-small)*holders {
		t.Fatalf("200 more sweeps read %d more holds: the gate reads every hold for each sweep it walks", grown)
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
			testutil.MustExec(t, db, state.sql)
		}
		if state.analyze != "" {
			testutil.MustExec(t, db, `ANALYZE `+state.analyze)
		}
		run(state.label)
	}
}

// 200,000 payouts the treasury cannot fund behind 2,000 in flight: the record names them all inside a second in every
// statistics state, writing none. It bounds the record, not the cycle: the claim's own walk is another bound's.
func TestTheEVMHeadroomRecordStaysInsideASecondBehindTwoHundredThousandPayouts(t *testing.T) {
	testutil.Budget(t)
	const queued, holders = 200_000, 2_000
	fixture := seedPreparationFixture(t)
	template := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1000")
	for _, table := range []string{"withdrawals", "withdrawal_reservations"} {
		testutil.MustExec(t, fixture.db, `ANALYZE `+table)
		testutil.MustExec(t, fixture.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	copiesOf(t, fixture.db, template, holders, "0.000001")
	copiesOf(t, fixture.db, template, queued-1, "")
	reading := treasuryReading{fixture.nativeAssetID: treasuryBalance{
		blockchainID: fixture.blockchainID, atomic: big.NewInt(oneEther / 2), maximumFee: big.NewInt(feeCeilingWei),
	}}
	statisticsStates(t, fixture.db, func(state string) {
		began := time.Now()
		if err := fixture.store.recordTreasuryHeadroom(t.Context(), reading); err != nil {
			t.Fatalf("the record on %s: %v", state, err)
		}
		took := time.Since(began)
		t.Logf("the record on %s took %s", state, took.Round(time.Millisecond))
		if took > time.Second {
			t.Errorf("the record on %s took %s, past 1s", state, took.Round(time.Millisecond))
		}
	})
	var named int64
	if err := fixture.db.Raw(`SELECT count(*) FROM withdrawals AS w WHERE w.status = 'queued' AND w.last_error IS NULL
		AND ` + sqlfrag.TreasuryShort("w")).Scan(&named).Error; err != nil || named != queued {
		t.Fatalf("%d payouts named and unwritten (%v), want %d", named, err, queued)
	}
}

// 200,000 queued native sweeps, each capped above what the native ledger can still hold, behind 2,000 payouts in flight
// holding 4,000 holds on that account: an idle sweep cycle reads the holdable once per statement, so it stays well
// inside its run in every statistics state.
func TestAnIdleEVMSweepCycleBehindTwoHundredThousandSweepsAndFourThousandHoldsStaysInsideItsRun(t *testing.T) {
	testutil.Budget(t)
	const queued, holders = 200_000, 2_000
	// The EVM lanes' task timeout (app/chains evmWithdrawalTasks): the lease, the broadcast and 10 s.
	const run = 2*time.Minute + 30*time.Second + 10*time.Second
	bound := run / 16
	f := seedSweepFixture(t)
	// The fixture funds five ether: no ceiling of six is held.
	template := f.sweep(t, f.db, f.source(t, 70), f.nativeAssetID, "1", ether("6").String(), nil)
	for _, table := range []string{"withdrawals", "withdrawal_reservations"} {
		testutil.MustExec(t, f.db, `ANALYZE `+table)
		testutil.MustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	sweepsLike(t, f.db, template, queued-1)
	copiesOf(t, f.db, createPreparationWithdrawal(t, f.preparationFixture, f.nativeAssetID, "1.0"), holders,
		"0.000001")
	f.asSweeper(t, sweepNode(big.NewInt(0), big.NewInt(0)), func(worker *Worker) {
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
	var waiting int64
	if err := f.db.Raw(`SELECT count(*) FROM withdrawals WHERE kind = 'sweep' AND status = 'queued'
		AND attempt_count = 0`).Scan(&waiting).Error; err != nil || waiting != queued {
		t.Fatalf("%d sweeps wait unclaimed (%v), want %d", waiting, err, queued)
	}
}
