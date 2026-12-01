package xrploutbound

import (
	"fmt"
	"testing"
	"time"

	"fiatless/internal/testutil"
)

const scaleSweeps = 10_000

// count deposit wallets, each with a queued sweep of its XRP to the treasury, newer than every sweep before them; no
// statistics are gathered.
func (s *sweepFixture) manyQueuedSweeps(t *testing.T, count int) {
	t.Helper()
	// Unanalyzed until the cleanup's ANALYZE: autovacuum's next visit would rescue a plan only statistics rescue.
	for _, table := range []string{"wallets", "deposit_wallets", "withdrawals"} {
		mustExec(t, s.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	// Base58 on the ripple alphabet: no 0 in it.
	mustExec(t, s.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		SELECT md5(? || ':wallet:' || n)::uuid, 'rSweep' || translate(lpad(n::text, 20, 'z'), '0', 'Z'), ?, n + 1000,
		       'm/' || n, now(), now()
		  FROM generate_series(1, ?) AS n`, s.blockchainID.String(), s.meta, count)
	mustExec(t, s.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, requested_address_type,
		       actual_address_type, address, status, history_sync_status, attempt_count, max_attempts,
		       next_attempt_at, completed_at, requested_by)
		SELECT wallet.id, ?, wallet.id, 'scale-' || wallet."index", 'seeded', 'seeded', wallet.address, 'active',
		       'pending', 1, 1, NULL, clock_timestamp(), 'xrpl-test'
		  FROM wallets AS wallet WHERE wallet.meta_id = ? AND wallet."index" >= 1000`, s.blockchainID, s.meta)
	mustExec(t, s.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
			max_fee_atomic, amount, raw_amount, destination_type, destination_address, fee_policy, status,
			max_attempts, next_attempt_at, requested_by, created_at, updated_at
		) SELECT gen_random_uuid(), state.blockchain_id, state.chain_asset_id, state.allowlist_revision, 'sweep',
		         deposit.id, deposit.address, ?, ?::numeric, ?, 'address', ?, 'normal', 'queued', 20,
		         clock_timestamp(), 'xrpl-test', clock_timestamp(), clock_timestamp()
		    FROM deposit_wallets AS deposit
		    JOIN chain_asset_states AS state ON state.chain_asset_id = ?
		   WHERE deposit.blockchain_id = ? AND deposit.external_id LIKE 'scale-%'`,
		sweepFeeDrops, sweepAmount, sweepAmount, treasuryAddress, s.assetID, s.blockchainID)
	t.Cleanup(func() { mustExec(t, s.db, `ANALYZE`) })
}

// Attacker-chosen scale: a planner pass can queue a sweep per deposit wallet. While the treasury refuses them, one
// cycle names each waiting and the next names none; once it takes them, a cycle claims the oldest and sends it, each
// inside the poll.
func TestTenThousandXRPLSweepsStayInsideTheCycle(t *testing.T) {
	testutil.Budget(t)
	s := newSweepFixture(t)
	oldest := s.sweep(t, sweepAmount, sweepFeeDrops)
	s.manyQueuedSweeps(t, scaleSweeps)
	treasury := s.node.accounts[treasuryAddress]
	refusing := treasury
	refusing.Flags = lsfRequireDestTag
	s.node.accounts[treasuryAddress] = refusing
	timed := func() time.Duration {
		began := time.Now()
		s.run(t)
		return time.Since(began)
	}

	first := timed()
	if named := s.scalar(t, `SELECT count(*)::text FROM withdrawals WHERE kind = 'sweep' AND status = 'queued'
		   AND attempt_count = 0 AND last_error = ?`, TreasuryNeedsTag); named != fmt.Sprint(scaleSweeps+1) {
		t.Fatalf("%s of %d sweeps named waiting on the treasury, all unclaimed", named, scaleSweeps+1)
	}
	named := s.scalar(t, `SELECT max(updated_at)::text FROM withdrawals WHERE kind = 'sweep'`)
	again := timed()
	if rewritten := s.scalar(t, `SELECT count(*)::text FROM withdrawals
		WHERE kind = 'sweep' AND updated_at > ?::timestamptz`, named); rewritten != "0" {
		t.Fatalf("the next cycle wrote %s sweeps again, want none: each already names why it waits", rewritten)
	}
	s.node.accounts[treasuryAddress] = treasury
	claimed := timed()
	t.Logf("named %s, again %s, claimed %s over %d queued sweeps", first, again, claimed, scaleSweeps+1)
	// Its last wait stays its last_error: status, attempts and intents tell the claim.
	if got := s.state(t, oldest); got != "broadcast/1/"+TreasuryNeedsTag+"/1" || len(s.node.sent) != 1 {
		t.Fatalf("the oldest sweep is %s with %d sent, want it alone claimed and sent", got, len(s.node.sent))
	}
	if first > 10*time.Second || again > 10*time.Second || claimed > 10*time.Second {
		t.Fatalf("the cycles took %s, %s and %s, budget 10s each inside the 15s poll", first, again, claimed)
	}
}
