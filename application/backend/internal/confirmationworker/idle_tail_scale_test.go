package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Round 22b's R22B-M3: listed-token dust to a counted EVM treasury, 9,000 transfers a multi-send, until 306,000
// posted effects (two multi-sends paying 9,000 customers, then 32 paying the treasury). The late claims and the custody
// check read that history every idle cycle, so each 4 s EVM run cut the custody evaluation and still reported success.
// Now an idle run reads only what changed, and the custody evaluation has its own task and budget. Every multi-send
// confirms and is read again on statistics taken before the first (a transaction's owned effects once planned every
// deposit wallet against its events: a 72 s read past the write lease), then on fresh ones; the worker runs as
// fiatless_runtime. A chunk of two small payments reads only their own rows on both (the treasury branch once read
// every movement at the treasury for a chunk of one).
func TestTheIdleTailStaysCheapAtThreeHundredThousandEffects(t *testing.T) {
	testutil.Budget(t)
	// 1.3 million rows: a server of its own, never a shared server's memory.
	testutil.StartOwnPostgres(t)
	const treasurySends, customerSends = 32, 2
	transfers := dustCount(9000)
	f := seedTreasuryNetwork(t, evmTreasury)
	mustExec(t, f.db, `
		WITH made AS (
		    INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		    SELECT gen_random_uuid(), '0xc' || lpad(to_hex(n), 39, '0'), ?, 1000 + n, 'm/44''/60''/0''/0/' || (1000 + n),
		           now(), now()
		      FROM generate_series(1, ?) AS n
		    RETURNING id, address)
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, requested_address_type,
		    actual_address_type, address, status, next_attempt_at, completed_at, requested_by)
		SELECT made.id, ?, made.id, 'scale-' || made.address, 'evm', 'evm', made.address, 'active', NULL, now(), 'scale'
		  FROM made`, f.metaID, transfers, f.blockchainID)
	// Counted, as a Count opens the gate: the dust posts at the treasury as it confirms.
	mustExec(t, f.db, `INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
		VALUES (?, ?, 50)`, f.blockchainID, f.assetID)

	// The worker as deployed; no parallel query, whose shared memory the test container's 64 MB /dev/shm refuses.
	runtimeDB, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)+
		" max_parallel_workers_per_gather=0"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open a runtime connection: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := runtimeDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	processor, err := NewProcessor(runtimeDB, "idle-tail-scale")
	if err != nil {
		t.Fatal(err)
	}

	// The multi-sends confirm in EVM runs, none of which may fail.
	confirm := func() {
		t.Helper()
		for run := 1; ; run++ {
			result, elapsed, err := f.evmRun(processor)
			if err != nil {
				t.Fatalf("confirmation run %d = %+v in %s, %v; want every run inside its budget", run, result, elapsed,
					err)
			}
			t.Logf("confirmation run %d: %+v in %s", run, result, elapsed.Round(time.Millisecond))
			if result.Disposition == DrainCaughtUp {
				return
			}
			if run == 100 {
				t.Fatal("the confirmations never caught up")
			}
		}
	}
	started := time.Now()
	// Analyzed with the customers, never after a multi-send.
	mustExec(t, f.db, `ANALYZE`)
	for _, table := range []string{"chain_transactions", "chain_events", "chain_effects", "project_asset_postings",
		"project_chain_transactions", "project_chain_transaction_roles", "late_work_transactions",
		"late_work_addresses"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	for index := range customerSends {
		f.scaleMultiSend(t, int64(100+index), transfers, true)
	}
	confirm()
	for index := range treasurySends {
		f.scaleMultiSend(t, int64(100+customerSends+index), transfers, false)
	}
	confirm()
	var posted int64
	if err := f.db.Raw(`SELECT count(*) FROM project_asset_postings WHERE blockchain_id = ?`, f.blockchainID).
		Row().Scan(&posted); err != nil || posted != int64((treasurySends+customerSends)*transfers) {
		t.Fatalf("postings = %d (%v), want every transfer to the treasury and the customers posted", posted, err)
	}
	t.Logf("confirmed and posted %d effects in %s", posted, time.Since(started).Round(time.Millisecond))
	// A customer's payment and the treasury's, one transfer each.
	small := []uuid.UUID{f.scaleMultiSend(t, 135, 1, true), f.scaleMultiSend(t, 136, 1, false)}
	confirm()
	smallChunk := func(phase string) {
		t.Helper()
		mustExec(t, f.db, `INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id)
			SELECT id, blockchain_id FROM chain_transactions WHERE id IN ? ON CONFLICT DO NOTHING`, small)
		// The chunk's window and lock, then its read of what it locked.
		var plans [3][]byte
		if err := runtimeDB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`SET LOCAL jit = off`).Error; err != nil {
				return err
			}
			var window lateWorkWindowRead
			if err := tx.Raw(lateWorkWindowSQL, f.blockchainID, time.Time{}, uuid.Nil, lateWorkWindow).
				Scan(&window).Error; err != nil {
				return err
			}
			if err := tx.Raw("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+lateWorkWindowSQL, f.blockchainID, time.Time{},
				uuid.Nil, lateWorkWindow).Row().Scan(&plans[0]); err != nil {
				return err
			}
			if err := tx.Raw("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+lateWorkLockSQL, f.blockchainID, time.Time{},
				uuid.Nil, window.QueuedAt, window.ID, skipArray(nil), len(small)).Row().Scan(&plans[1]); err != nil {
				return err
			}
			return tx.Raw("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+lateWorkSQL, f.blockchainID,
				lockedLateWork(t, tx, f.blockchainID, len(small)), f.blockchainID, false).Row().Scan(&plans[2])
		}); err != nil {
			t.Fatalf("%s: read the small payments' late work: %v", phase, err)
		}
		var buffers int64
		for _, plan := range plans {
			var explained []struct {
				Plan struct {
					Hit  int64 `json:"Shared Hit Blocks"`
					Read int64 `json:"Shared Read Blocks"`
				} `json:"Plan"`
			}
			if err := json.Unmarshal(plan, &explained); err != nil || len(explained) != 1 {
				t.Fatalf("%s: decode the plan: %v", phase, err)
			}
			buffers += explained[0].Plan.Hit + explained[0].Plan.Read
		}
		const most = 5000
		if buffers > most {
			t.Fatalf("%s: a chunk of the two small payments read %d buffers, want at most %d whatever the history\n%s\n%s",
				phase, buffers, most, plans[0], plans[1])
		}
		t.Logf("%s: a chunk of the two small payments read %d buffers", phase, buffers)
		// The reads materialisation shares with it (the owned arms, the branch and its incidents; rolled back) read
		// only the small payments' own rows too.
		var fetched int64
		rolledBack := errors.New("rolled back")
		const readsSQL = `SELECT COALESCE(sum(seq_tup_read + idx_tup_fetch), 0) FROM pg_stat_xact_user_tables
			WHERE relname IN ('chain_effects', 'chain_events')`
		err := runtimeDB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`SET LOCAL jit = off`).Error; err != nil {
				return err
			}
			// The counters also hold this backend's earlier reads not yet flushed to the shared stats, so count from here.
			var baseline int64
			if err := tx.Raw(readsSQL).Row().Scan(&baseline); err != nil {
				return err
			}
			for _, id := range small {
				var owned []uuid.UUID
				if err := tx.Raw(`SELECT effect_id FROM (`+ownedConfirmedEffectsQuery("event.chain_transaction_id = ?")+
					`) AS owned`, id).Scan(&owned).Error; err != nil {
					return err
				}
				if _, err := treasuryEffects(tx, id); err != nil {
					return err
				}
				if err := raiseTreasuryIncidents(tx, id); err != nil {
					return err
				}
			}
			if err := tx.Raw(readsSQL).Row().Scan(&fetched); err != nil {
				return err
			}
			fetched -= baseline
			return rolledBack
		})
		if !errors.Is(err, rolledBack) || fetched > most {
			t.Fatalf("%s: materialisation's shared reads of the two small payments = %v, %d effect and event rows; "+
				"want at most %d", phase, err, fetched, most)
		}
		t.Logf("%s: materialisation's shared reads of the two small payments read %d effect and event rows", phase,
			fetched)
	}
	mustExec(t, f.db, `INSERT INTO treasury_custody (blockchain_id, chain_asset_id, position, block_hash, source,
		treasury_balance) VALUES (?, ?, 990, ?, 'node', 1)`, f.blockchainID, f.assetID, f.blockHash(990))
	f.block(t, 990)

	// Settled inside the custody task's budget, whatever the queue holds.
	evaluate := func(phase string) {
		t.Helper()
		mustExec(t, f.db, `UPDATE treasury_custody SET evaluated_at = NULL, unsettled_reason = NULL,
			treasury_counted = NULL WHERE blockchain_id = ?`, f.blockchainID)
		ctx, cancel := context.WithTimeout(context.Background(), CustodyEvaluationInterval)
		started := time.Now()
		err := processor.EvaluateCustody(ctx, f.blockchainID)
		cancel()
		if got := f.evaluation(t, f.assetID); err != nil || !got.Evaluated || got.Reason != nil {
			t.Fatalf("%s: custody evaluation = %+v, %v after %s with %d transactions queued; want settled inside its "+
				"%s budget", phase, got, err, time.Since(started), f.queued(t), CustodyEvaluationInterval)
		}
		t.Logf("%s: custody evaluation with %d transactions queued: %s", phase, f.queued(t),
			time.Since(started).Round(time.Millisecond))
	}
	run := func(phase string) {
		t.Helper()
		// Each changed transaction is read once, by runs that never fail and never outlast the EVM budget.
		for attempt := 1; ; attempt++ {
			result, elapsed, err := f.evmRun(processor)
			if err != nil || elapsed > runtimeconfig.DefaultConfirmationTimeout+time.Second {
				t.Fatalf("%s: idle run %d over the queue = %+v in %s, %v; want no failure inside the run",
					phase, attempt, result, elapsed, err)
			}
			t.Logf("%s: idle run %d over the queue: %+v in %s", phase, attempt, result,
				elapsed.Round(time.Millisecond))
			if f.queued(t) == 0 && result.Disposition == DrainCaughtUp {
				break
			}
			if attempt == 20 {
				t.Fatalf("%s: %d transactions still queued after 20 idle runs", phase, f.queued(t))
			}
		}
		for attempt := 1; attempt <= 3; attempt++ {
			result, elapsed, err := f.evmRun(processor)
			if err != nil || result.Disposition != DrainCaughtUp || result.Processed != 0 || elapsed > time.Second {
				t.Fatalf("%s: idle run %d = %+v in %s, %v; want caught up at once, whatever the history",
					phase, attempt, result, elapsed, err)
			}
			t.Logf("%s: idle run %d: %s", phase, attempt, elapsed.Round(time.Millisecond))
		}
		evaluate(phase)
	}
	run("statistics from before every multi-send")
	smallChunk("statistics from before every multi-send")

	// One more multi-send costs its own transfers, not the history before it; while it confirms, the custody check
	// reads it whole and finds nothing at the treasury.
	f.scaleMultiSend(t, int64(100+treasurySends+customerSends), transfers, true)
	evaluate("a multi-send to the customers still confirming")
	confirm()
	run("one more multi-send")

	mustExec(t, f.db, `ANALYZE`)
	mustExec(t, f.db, `
		INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id)
		SELECT id, blockchain_id FROM chain_transactions WHERE blockchain_id = ?`, f.blockchainID)
	evaluate("fresh statistics, every transaction queued and none read yet")
	run("fresh statistics, every transaction queued again")
	smallChunk("fresh statistics")
}

// One EVM confirmation run, with its budget.
func (f *treasuryFixture) evmRun(processor *Processor) (DrainResult, time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), runtimeconfig.DefaultConfirmationTimeout)
	defer cancel()
	started := time.Now()
	result, err := Drain(ctx, processor, f.blockchainID, f.stream, runtimeconfig.DefaultConfirmationDrainMaxTransactions)
	return result, time.Since(started), err
}

func (f *treasuryFixture) queued(t *testing.T) int64 {
	t.Helper()
	var queued int64
	if err := f.db.Raw(`SELECT count(*) FROM late_work_transactions WHERE blockchain_id = ?`, f.blockchainID).
		Row().Scan(&queued); err != nil {
		t.Fatal(err)
	}
	return queued
}

// A detected multi-send of transfers at position, sent by a stranger: each pays the treasury, or one of the customers
// by name, from the stranger, as ERC-20 logs do (one event, two effects).
func (f *treasuryFixture) scaleMultiSend(t *testing.T, position int64, transfers int, customers bool) uuid.UUID {
	t.Helper()
	blockID := f.block(t, position)
	var transactionID uuid.UUID
	if err := f.db.Raw(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, confirmation_calculated_at, scanner_stale, processed_position,
			scanner_lag, sender_address, created_at, updated_at
		) VALUES (gen_random_uuid(), ?, ?, ?, ?, ?, 'detected', true, ?, ?, 'count', ?, 0, ?, 0,
		         now(), false, NULL, 0, ?, now(), now())
		RETURNING id`,
		f.blockchainID, fmt.Sprintf("0x%064x", 0xd057000+position), blockID, position, f.blockHash(position),
		f.policyID, f.policyVersion, f.required, f.required, f.network.foreign).Row().Scan(&transactionID); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
		SELECT gen_random_uuid(), ?, ?, ?, ?, tx.id, 'scale:' || tx.tx_hash || ':' || n, tx.tx_hash, 'k', 'node',
		       'observed', 'provisional', 1, now()
		  FROM chain_transactions tx, generate_series(1, ?) AS n WHERE tx.id = ?`,
		f.blockchainID, blockID, position, f.blockHash(position), transfers, transactionID)
	mustExec(t, f.db, `
		WITH event AS (
		    SELECT event.id, (split_part(event.event_key, ':', 3))::int AS n
		      FROM chain_events event WHERE event.chain_transaction_id = ?),
		customer AS (
		    SELECT wallet_id, address, row_number() OVER (ORDER BY wallet_id) AS slot
		      FROM deposit_wallets WHERE blockchain_id = ?)
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), ?, event.id, sides.key, sides.index, ?, sides.wallet_id, sides.address,
		       sides.amount, sides.raw, 'balance_delta'
		  FROM event
		  LEFT JOIN customer ON ? AND customer.slot = event.n
		 CROSS JOIN LATERAL (VALUES
		     ('from', 0, NULL::uuid, ?::text, -0.000000000000000001, '-1'),
		     ('to', 1, customer.wallet_id, COALESCE(customer.address, ?), 0.000000000000000001, '1')
		 ) AS sides(key, index, wallet_id, address, amount, raw)`,
		transactionID, f.blockchainID, f.blockchainID, f.assetID, customers, f.network.foreign, f.network.treasury)
	if customers {
		mustExec(t, f.db, `
			INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
			VALUES (?, ?, 'deposit')`, transactionID, f.blockchainID)
	}
	return transactionID
}
