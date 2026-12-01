package sweeps

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const scaleWallets = 10_000

// count fresh wallets requesting the native asset, each holding a confirmed dust credit at its minimum; no statistics
// are gathered, and the node shows each one what the ledger does.
func (f *plannerFixture) manyDustWallets(t *testing.T, node *plannerEVMNode, count int) {
	t.Helper()
	seed := f.network.String()
	// Unanalyzed until the cleanup's ANALYZE: autovacuum's next visit would rescue a plan only statistics rescue.
	for _, table := range []string{"wallets", "deposit_wallets", "deposit_wallet_requested_assets", "chain_transactions",
		"chain_events", "chain_effects"} {
		testutil.MustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		SELECT md5(? || ':wallet:' || n)::uuid, '0x' || lpad(to_hex(n + 1000000), 40, '0'), ?, n + 1000, 'm/' || n,
		       now(), now()
		  FROM generate_series(1, ?) AS n`, seed, f.meta, count)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, requested_address_type,
		       actual_address_type, address, status, history_sync_status, history_sync_completed_at, max_attempts,
		       next_attempt_at, requested_by, completed_at, created_at, updated_at)
		SELECT gen_random_uuid(), ?, wallet.id, 'scale-' || wallet.address, 'seeded', 'seeded', wallet.address, 'active',
		       'completed', now(), 10, NULL, 'planner-test', now(), now() - interval '1 minute', now()
		  FROM wallets AS wallet WHERE wallet.meta_id = ? AND wallet."index" >= 1000`, f.network, f.meta)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id,
		       allowlist_revision, created_at)
		SELECT deposit.id, deposit.blockchain_id, ?, 1, now() - interval '1 minute'
		  FROM deposit_wallets AS deposit WHERE deposit.blockchain_id = ?`, f.native, f.network)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
		       inclusion_block_hash, state, effective_policy_id, effective_policy_version, confirmation_mode,
		       required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
		       confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at)
		SELECT md5(? || ':tx:' || n)::uuid, ?, '0x' || lpad(to_hex(7000000 + n), 64, '0'), ?, 1, ?, 'confirmed', ?, 1,
		       'count', 1, 1, 0, 100, now(), now(), false, now(), now()
		  FROM generate_series(1, ?) AS n`, seed, f.network, f.blockID, f.blockHash, f.policyID, count)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, event_key, tx_id, event_kind,
		       source, status, finality, allowlist_revision, event_time, created_at, updated_at, chain_transaction_id)
		SELECT md5(? || ':event:' || n)::uuid, ?, ?, 1, ?, 'dust:' || n, 'dust:' || n, 'transfer', 'node', 'canonical',
		       'finalized', 1, now(), now(), now(), md5(? || ':tx:' || n)::uuid
		  FROM generate_series(1, ?) AS n`, seed, f.network, f.blockID, f.blockHash, seed, count)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id,
		       address, amount, raw_amount, kind, created_at)
		SELECT gen_random_uuid(), ?, md5(? || ':event:' || n)::uuid, 'dust:' || n || ':0', 0, ?,
		       md5(? || ':wallet:' || n)::uuid, '0x' || lpad(to_hex(n + 1000000), 40, '0'), 0.000001, '0.000001',
		       'balance_delta', now()
		  FROM generate_series(1, ?) AS n`, f.network, seed, f.native, seed, count)
	for n := 1; n <= count; n++ {
		node.native[common.HexToAddress(fmt.Sprintf("0x%040x", n+1000000))] = units(1e12)
	}
	// Before the database's own invariant checks, which read the whole history: on these statistics, minutes.
	t.Cleanup(func() { testutil.MustExec(t, f.db, `ANALYZE`) })
}

// DES-161, the unswept list and owner answer 8 at scale: the first pass over 10,000 wallets at their minimum reads and
// answers each once, and each answer settles its wallet's dust credit; the next pass reads none, every wallet held by
// its verdict and found by index; a wallet whose sweep goes stale every pass leaves one failed row a quiet period.
func TestTenThousandStillWalletsCostOnePassThenNone(t *testing.T) {
	testutil.Budget(t)
	ctx := context.Background()
	f := newPlannerFixture(t, evmPlannerSeed())
	node := newPlannerEVMNode(f.seed.treasury)
	f.manyDustWallets(t, node, scaleWallets)
	owed := func() int64 {
		return f.count(t, `SELECT count(*) FROM unswept_deposit_credits WHERE chain_asset_id = ?`, f.native)
	}
	if before := owed(); before != scaleWallets {
		t.Fatalf("premise: %d dust credits owed a sweep, want %d", before, scaleWallets)
	}
	planner := f.planner(t, f.evmFamily(node))

	began := time.Now()
	if err := planner.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	first := time.Since(began)
	if verdicts := f.count(t, `SELECT count(*) FROM sweep_verdicts WHERE verdict = 'below_threshold'`); node.reads !=
		scaleWallets || verdicts != scaleWallets || owed() != 0 {
		t.Fatalf("the first pass read %d wallets, answered %d below the minimum and left %d credits owed; want %d, "+
			"%d and 0", node.reads, verdicts, owed(), scaleWallets, scaleWallets)
	}
	began = time.Now()
	if err := planner.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	still := time.Since(began)
	t.Logf("first pass %s, still pass %s over %d wallets", first, still, scaleWallets)
	if node.reads != scaleWallets {
		t.Fatalf("a pass over still wallets read %d of them", node.reads-scaleWallets)
	}
	// Measured 6.7-8.4 s and 0.11-0.13 s alone; a flat join of the balance read took 57 s, a whole-CTE rescan 5.6 s.
	if first > 30*time.Second || still > 2*time.Second {
		t.Fatalf("the first pass took %s (budget 30s), the still one %s (budget 2s)", first, still)
	}

	// Three passes, each finding the wallet's sweep gone stale: one failed row for the quiet period.
	wallet, address := f.wallet(t, f.native)
	f.credit(t, wallet, f.native, "25")
	node.native[common.HexToAddress(address)] = ether(25)
	for range 3 {
		if err := planner.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		for _, sweep := range rowsFrom(f.rows(t), wallet, "sweep") {
			if sweep.Status == "queued" {
				f.fail(t, sweep.ID, "sweep_stale")
			}
		}
	}
	if failed := f.count(t, `SELECT count(*) FROM withdrawals WHERE source_wallet_id = ? AND status = 'failed'`,
		wallet); failed != 1 {
		t.Fatalf("three passes over a wallet whose sweep goes stale left %d failed rows, want 1", failed)
	}
}

// PG-120 as a plan, whatever the statistics: a pass reads each effect's event and transaction by its key alone. With
// nested loops priced out, a flattened join would scan or hash either table instead.
func TestAPassReadsEachEffectsEventAndTransactionByKey(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, evmPlannerSeed())
	wallet, _ := f.wallet(t, f.native)
	f.credit(t, wallet, f.native, "2")
	planner := f.planner(t, f.evmFamily(newPlannerEVMNode(f.seed.treasury)))
	network := plannedNetwork{ID: f.network, profile: mustProfile(t, f.seed.namespace)}
	byKey := regexp.MustCompile(`^\(id = \w+\.(event_id|chain_transaction_id)\)$`)
	for _, manual := range []bool{false, true} {
		query, args := planner.enrolQuery(network, plannedAsset{ID: f.native}, plannedBlock{Position: 1}, uuid.Nil,
			manual)
		var plan string
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			testutil.MustExec(t, tx, `SET LOCAL enable_nestloop = off`)
			return tx.Raw(`EXPLAIN (FORMAT JSON) `+query, args).Row().Scan(&plan)
		}); err != nil {
			t.Fatal(err)
		}
		var explained []struct {
			Plan planNode `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
			t.Fatalf("read the plan: %v", err)
		}
		reads := map[string]int{}
		var walk func(node planNode)
		walk = func(node planNode) {
			if node.Relation == "chain_events" || node.Relation == "chain_transactions" {
				if node.Type != "Index Scan" && node.Type != "Index Only Scan" || !byKey.MatchString(node.Cond) {
					t.Errorf("the pass (manual %t) reads %s by %s %q, not by its key", manual, node.Relation,
						node.Type, node.Cond)
				}
				reads[node.Relation]++
			}
			for _, child := range node.Plans {
				walk(child)
			}
		}
		walk(explained[0].Plan)
		// The verdict's news and the balance each read both.
		if reads["chain_events"] != 2 || reads["chain_transactions"] != 2 {
			t.Fatalf("the pass (manual %t) reads events and transactions %v times, want twice each", manual, reads)
		}
	}
}

type planNode struct {
	Type     string     `json:"Node Type"`
	Relation string     `json:"Relation Name"`
	Cond     string     `json:"Index Cond"`
	Plans    []planNode `json:"Plans"`
}
