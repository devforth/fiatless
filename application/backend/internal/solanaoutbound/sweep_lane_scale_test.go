package solanaoutbound

import (
	"testing"
	"time"

	"fiatless/internal/testutil"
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
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		SELECT md5(? || ':wallet:' || n)::uuid, 'Scale' || lpad(n::text, 39, 'z'), meta.id, n + 1000, 'm/' || n, now(),
		       now()
		  FROM generate_series(1, ?) AS n, wallet_meta AS meta WHERE meta.blockchain_id = ?`,
		s.blockchainID.String(), count, s.blockchainID)
	mustExec(t, s.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, requested_address_type,
		       actual_address_type, address, status, history_sync_status, attempt_count, max_attempts,
		       next_attempt_at, completed_at, requested_by)
		SELECT wallet.id, ?, wallet.id, 'scale-' || wallet."index", 'seeded', 'seeded', wallet.address, 'active',
		       'pending', 1, 1, NULL, clock_timestamp(), 'solana-test'
		  FROM wallets AS wallet JOIN wallet_meta AS meta ON meta.id = wallet.meta_id
		 WHERE meta.blockchain_id = ? AND wallet."index" >= 1000`, s.blockchainID, s.blockchainID)
	mustExec(t, s.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
			max_fee_atomic, amount, raw_amount, destination_type, destination_address, fee_policy, status,
			max_attempts, next_attempt_at, requested_by, created_at, updated_at
		) SELECT gen_random_uuid(), state.blockchain_id, state.chain_asset_id, state.allowlist_revision, 'sweep',
		         deposit.id, deposit.address, ?, 1.5, '1.5', 'address', ?, 'normal', 'queued', 20,
		         clock_timestamp(), 'solana-test', clock_timestamp(), clock_timestamp()
		    FROM deposit_wallets AS deposit
		    JOIN chain_asset_states AS state ON state.chain_asset_id = ?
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
