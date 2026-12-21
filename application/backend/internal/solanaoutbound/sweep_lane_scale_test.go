package solanaoutbound

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const scaleSweeps = 10_000

// count deposit wallets, each with a queued native sweep to the treasury; no statistics are gathered.
func (s *sweepFixture) manyQueuedSweeps(t *testing.T, count int) {
	t.Helper()
	// Unanalyzed until the cleanup's ANALYZE: autovacuum's next visit would rescue a plan only statistics rescue.
	for _, table := range []string{"wallets", "deposit_wallets", "withdrawals"} {
		mustExec(t, s.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	mustExec(t, s.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		SELECT md5(? || ':wallet:' || n)::uuid, 'Scale' || lpad(n::text, 39, 'z'), meta.id, n + 1000, 'm/' || n, now(),
		       now()
		  FROM generate_series(1, ?) AS n, wallet_meta AS meta WHERE meta.blockchain_id = ?`,
		s.blockchainID.String(), count, s.blockchainID)
	mustExec(t, s.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		       actual_address_type, address, status, history_sync_status, requested_by)
		SELECT wallet.id, ?, wallet.id, 'scale-' || wallet.derivation_index, 'seeded', wallet.address, 'active',
		       'pending', 'solana-test'
		  FROM wallets AS wallet JOIN wallet_meta AS meta ON meta.id = wallet.meta_id
		 WHERE meta.blockchain_id = ? AND wallet.derivation_index >= 1000`, s.blockchainID, s.blockchainID)
	mustExec(t, s.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
			max_fee_atomic, amount, destination_type, destination_address, fee_policy, status,
			max_attempts, next_attempt_at, requested_by, created_at, updated_at
		) SELECT gen_random_uuid(), asset.blockchain_id, asset.id, 'sweep',
		         deposit.id, deposit.address, ?, 1.5, 'address', ?, 'normal', 'queued', 20,
		         clock_timestamp(), 'solana-test', clock_timestamp(), clock_timestamp()
		    FROM deposit_wallets AS deposit
		    JOIN chain_assets AS asset ON asset.id = ?
		   WHERE deposit.blockchain_id = ? AND deposit.external_id LIKE 'scale-%'`,
		sweepFee, s.treasury.Address(), s.nativeAssetID, s.blockchainID)
	t.Cleanup(func() { mustExec(t, s.db, `ANALYZE`) })
}

// Attacker-chosen scale: a planner pass can queue a sweep per deposit wallet, and while the fee payer cannot carry
// them each cycle reads every one. The first cycle names each waiting, the next names none, both inside the poll.
func TestTenThousandSweepsWaitingOnTheFeePayerStayInsideTheCycle(t *testing.T) {
	testutil.Budget(t)
	s := newSweepFixture(t)
	s.manyQueuedSweeps(t, scaleSweeps)
	s.node.treasury.Lamports = treasuryRentExemptLamports + sweepFee - 1

	began := time.Now()
	s.run(t, 1)
	first := time.Since(began)
	if named := s.scalar(t, `SELECT count(*)::text FROM withdrawals WHERE kind = 'sweep' AND status = 'queued'
		   AND attempt_count = 0 AND last_error = ?`, treasuryHeldBackCode); named != "10000" {
		t.Fatalf("%s of %d sweeps named waiting on the fee payer, all unclaimed", named, scaleSweeps)
	}
	began = time.Now()
	s.run(t, 1)
	again := time.Since(began)
	t.Logf("the first cycle %s, the next %s over %d waiting sweeps", first, again, scaleSweeps)
	if first > 10*time.Second || again > 10*time.Second {
		t.Fatalf("the cycles took %s and %s, budget 10s each inside the 15s poll", first, again)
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

// 200,000 queued native sweeps the fee payer cannot carry, behind 2,000 payouts in flight holding 4,000 holds: the
// claim reads the held lamports once per statement. The first idle cycle names every sweep waiting inside its run; each
// later one writes nothing and stays well inside it, in every statistics state.
func TestAnIdleSolanaSweepCycleBehindTwoHundredThousandSweepsAndFourThousandHoldsStaysInsideItsRun(t *testing.T) {
	testutil.Budget(t)
	const queued, holders = 200_000, 2_000
	run := LeaseDuration
	s := newSweepFixture(t)
	for _, table := range []string{"withdrawals", "withdrawal_reservations"} {
		mustExec(t, s.db, `ANALYZE `+table)
	}
	// manyQueuedSweeps turns it off on withdrawals.
	mustExec(t, s.db, `ALTER TABLE withdrawal_reservations SET (autovacuum_enabled = false)`)
	s.manyQueuedSweeps(t, queued)
	s.copies(t, s.seedWithdrawal(t, s.nativeAssetID, destinationPubkey), holders, "0.000001")
	s.node.treasury.Lamports = treasuryRentExemptLamports + sweepFee - 1
	cycle := func(label string, bound time.Duration) {
		t.Helper()
		s.withWorker(t, func(worker *SweepWorker) {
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
				t.Errorf("%s took %s, past %s", label, took.Round(time.Millisecond), bound)
			}
		})
	}
	cycle("the first idle cycle, naming every sweep", run)
	for _, state := range []struct{ label, sql, analyze string }{
		{"statistics from before the queue", "", ""},
		{"no statistics but the withdrawals'", clearStatistics, "withdrawals"},
		{"no statistics but the holds'", clearStatistics, "withdrawal_reservations"},
		{"no statistics", clearStatistics, ""},
		{"fresh statistics", "VACUUM ANALYZE", ""},
	} {
		if state.sql != "" {
			mustExec(t, s.db, state.sql)
		}
		if state.analyze != "" {
			mustExec(t, s.db, `ANALYZE `+state.analyze)
		}
		cycle("an idle cycle on "+state.label, run/16)
	}
	if named := s.scalar(t, `SELECT count(*)::text FROM withdrawals WHERE kind = 'sweep' AND status = 'queued'
		   AND attempt_count = 0 AND last_error = ?`, treasuryHeldBackCode); named != "200000" {
		t.Fatalf("%s of %d sweeps wait unclaimed and named for the fee payer", named, queued)
	}
}
