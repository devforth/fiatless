package bitcoinoutbound

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A block the scanner read, holding nothing of ours, mined this long after the recovery opened.
func (f *outboundFixture) quietBlock(t *testing.T, position int64, afterOpening string) {
	t.Helper()
	testutil.RecoveryPastItsMargin(t, f.db)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		SELECT ?, ?, ?, ?, ?, hold.opened_at + ?::interval, 'canonical' FROM recovery_holds AS hold WHERE hold.accepted_at IS NULL`,
		uuid.New(), f.blockchainID, position, fmt.Sprintf("%062x%02x", 0xb7, position),
		strings.Repeat("b8", 32), afterOpening)
}

// Before: the reading became due only once the UTXO ingester's cursor passed a block of the recovery's first minutes, and
// the cursor moves only with transactions of ours, so on a quiet network a restored payout the old database never sent
// could be neither accepted nor failed. Now the scanner passing those minutes is enough when nothing of ours was mined
// in them; one that was, confirmed or not yet, must be in the coin set first.
func TestTheRecoveryMempoolReadingRunsOnAQuietNetwork(t *testing.T) {
	const unconfirmed = "one of ours mined in the first minutes and not yet confirmed"
	for _, mode := range []string{"quiet", "one of ours mined in the first minutes", unconfirmed} {
		t.Run(mode, func(t *testing.T) {
			mined := mode != "quiet"
			f := newOutboundFixture(t)
			f.treasuryCoins(t, 3)
			f.treasuryWalk(t, "completed")
			if _, err := ops.BeginRecovery(context.Background(), f.db, ops.BeginRecoveryRequest{
				RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
				t.Fatal(err)
			}
			f.ingest(t)
			mustExec(t, f.db, `UPDATE chain_blocks SET block_time = now() - interval '1 hour' WHERE blockchain_id = ?`,
				f.blockchainID)
			cursor := f.scalar(t, `SELECT next_position::text FROM bitcoin_utxo_ingestion_cursors WHERE blockchain_id = ?`,
				f.blockchainID)
			for position, after := range map[int64]string{6: "1 minute", 8: "3 minutes", 9: "4 minutes"} {
				f.quietBlock(t, position, after)
			}
			pending := uuid.New()
			switch mode {
			case "quiet":
				f.quietBlock(t, 7, "2 minutes")
			case unconfirmed:
				f.quietBlock(t, 7, "2 minutes")
				mustExec(t, f.db, `
					INSERT INTO chain_transactions (
						id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
						effective_policy_id, effective_policy_version, required_confirmation_count,
						current_confirmation_count, remaining_confirmation_count, progress_percent,
						confirmation_calculated_at, scanner_stale)
					SELECT ?, model.blockchain_id, ?, block.id, block.position, block.block_hash, 'detected',
					       model.effective_policy_id, model.effective_policy_version, 1, 0, 1, 0, now(), false
					  FROM chain_transactions AS model
					  JOIN chain_blocks AS block ON block.blockchain_id = model.blockchain_id AND block.position = 7
					 WHERE model.id = ?`, pending, strings.Repeat("c8", 32), f.chainTxID)
			default:
				f.historyPage(t, strings.Repeat("c7", 32), 7, 50_000)
				mustExec(t, f.db, `UPDATE chain_blocks SET block_time = (SELECT opened_at FROM recovery_holds) +
					interval '2 minutes' WHERE blockchain_id = ? AND position = 7`, f.blockchainID)
			}
			node := &mempoolNode{}
			if spender, err := f.readAsRuntime(t, node, nil); err != nil || spender != "" || node.asked != 0 ||
				f.readings(t) != "0" {
				t.Fatalf("scanned inside the first minutes: %q (%v) after %d coins, %s readings", spender, err,
					node.asked, f.readings(t))
			}
			f.quietBlock(t, 10, "5 minutes 1 second")
			if mined {
				if spender, err := f.readAsRuntime(t, node, nil); err != nil || node.asked != 0 || f.readings(t) != "0" {
					t.Fatalf("with ours mined in the first minutes and not in the coin set: %q (%v) after %d coins, "+
						"%s readings", spender, err, node.asked, f.readings(t))
				}
				mustExec(t, f.db, `
					UPDATE chain_transactions SET state = 'confirmed', current_confirmation_count = 1,
					       remaining_confirmation_count = 0, progress_percent = 100, confirmed_at = now()
					 WHERE id = ?`, pending)
				f.ingest(t)
			}
			if spender, err := f.readAsRuntime(t, node, nil); err != nil || spender != "" || f.readings(t) != "1" {
				t.Fatalf("scanned past the first minutes: %q (%v) after %d coins, %s readings", spender, err,
					node.asked, f.readings(t))
			}
			held := f.scalar(t, `SELECT count(*)::text FROM bitcoin_utxos WHERE address = ?`, f.treasury)
			if fmt.Sprint(node.asked) != held {
				t.Fatalf("asked about %d coins, the treasury holds %s", node.asked, held)
			}
			if after := f.scalar(t, `SELECT next_position::text FROM bitcoin_utxo_ingestion_cursors
				WHERE blockchain_id = ?`, f.blockchainID); !mined && after != cursor {
				t.Fatalf("the cursor moved from %s to %s on a quiet network", cursor, after)
			}
			if status := f.recoveryStatus(t); strings.Contains(status, "has not yet read the node's mempool") {
				t.Fatalf("recovery-status still waits for the reading:\n%s", status)
			}
		})
	}
}

// A miner may stamp a block ahead of the database clock: one stamped past the recovery's first minutes a moment after
// the opening makes the reading due only once the database clock has passed them too.
func TestTheRecoveryMempoolReadingWaitsTheFirstMinutesByTheDatabaseClockToo(t *testing.T) {
	f := newOutboundFixture(t)
	f.treasuryCoins(t, 3)
	f.treasuryWalk(t, "completed")
	if _, err := ops.BeginRecovery(context.Background(), f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	f.ingest(t)
	mustExec(t, f.db, `UPDATE chain_blocks SET block_time = now() - interval '1 hour' WHERE blockchain_id = ?`,
		f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		SELECT ?, ?, 6, ?, ?, hold.opened_at + interval '10 minutes', 'canonical'
		  FROM recovery_holds AS hold WHERE hold.accepted_at IS NULL`,
		uuid.New(), f.blockchainID, fmt.Sprintf("%062x%02x", 0xb7, 6), strings.Repeat("b8", 32))
	node := &mempoolNode{}
	if spender, err := f.readAsRuntime(t, node, nil); err != nil || spender != "" || node.asked != 0 ||
		f.readings(t) != "0" {
		t.Fatalf("a block stamped ten minutes past an opening just made: %q (%v) after %d coins, %s readings", spender,
			err, node.asked, f.readings(t))
	}
	testutil.RecoveryPastItsMargin(t, f.db)
	if spender, err := f.readAsRuntime(t, node, nil); err != nil || spender != "" || f.readings(t) != "1" {
		t.Fatalf("past the first minutes by the database clock too: %q (%v) after %d coins, %s readings", spender, err,
			node.asked, f.readings(t))
	}
}

// A miner may stamp a block up to two hours ahead: one the database stored inside the recovery's first minutes was mined
// in them whatever its stamp, so the reading waits until the coin set holds what of ours it carries. Before, the stamp
// alone left it past the cut-off, and a change coin the old database spent again could go unread.
func TestTheRecoveryReadingWaitsForABlockTheDatabaseStoredInTheFirstMinutesWhateverItsStamp(t *testing.T) {
	f := newOutboundFixture(t)
	f.treasuryCoins(t, 3)
	f.treasuryWalk(t, "completed")
	if _, err := ops.BeginRecovery(context.Background(), f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	f.ingest(t)
	mustExec(t, f.db, `UPDATE chain_blocks SET block_time = now() - interval '1 hour' WHERE blockchain_id = ?`,
		f.blockchainID)
	testutil.RecoveryPastItsMargin(t, f.db)
	block := func(position int64, stamped, stored string) {
		t.Helper()
		mustExec(t, f.db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, created_at)
			SELECT ?, ?, ?, ?, ?, hold.opened_at + ?::interval, 'canonical', hold.opened_at + ?::interval
			  FROM recovery_holds AS hold WHERE hold.accepted_at IS NULL`,
			uuid.New(), f.blockchainID, position, fmt.Sprintf("%062x%02x", 0xb7, position), strings.Repeat("b8", 32),
			stamped, stored)
	}
	block(6, "1 hour", "1 minute")
	block(7, "1 hour 10 minutes", "6 minutes")
	ours := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale)
		SELECT ?, model.blockchain_id, ?, block.id, block.position, block.block_hash, 'detected',
		       model.effective_policy_id, model.effective_policy_version, 1, 0, 1, 0, now(), false
		  FROM chain_transactions AS model
		  JOIN chain_blocks AS block ON block.blockchain_id = model.blockchain_id AND block.position = 6
		 WHERE model.id = ?`, ours, strings.Repeat("c9", 32), f.chainTxID)
	node := &mempoolNode{}
	if spender, err := f.readAsRuntime(t, node, nil); err != nil || spender != "" || node.asked != 0 ||
		f.readings(t) != "0" {
		t.Fatalf("with ours in a block stored in the first minutes and stamped past them, not in the coin set: %q (%v) "+
			"after %d coins, %s readings", spender, err, node.asked, f.readings(t))
	}
	mustExec(t, f.db, `
		UPDATE chain_transactions SET state = 'confirmed', current_confirmation_count = 1,
		       remaining_confirmation_count = 0, progress_percent = 100, confirmed_at = now()
		 WHERE id = ?`, ours)
	f.ingest(t)
	if spender, err := f.readAsRuntime(t, node, nil); err != nil || spender != "" || f.readings(t) != "1" {
		t.Fatalf("once the coin set holds it: %q (%v) after %d coins, %s readings", spender, err, node.asked,
			f.readings(t))
	}
}

// The transaction's reads of chain_transactions so far.
func transactionReads(t *testing.T, tx *gorm.DB) int64 {
	t.Helper()
	var rows int64
	if err := tx.Raw(`
		SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
		 WHERE relname = 'chain_transactions'`).Row().Scan(&rows); err != nil {
		t.Fatalf("count the transaction's reads: %v", err)
	}
	return rows
}

// Attacker-chosen: 250,000 transactions of ours the UTXO ingester already holds, 20,000 quiet blocks past its cursor
// from before the recovery opened, and a storm of 40,000 transactions in the newest block, after the recovery's first
// minutes. On statistics from before the storm, on none and on fresh ones, the due rule reads at most one transaction per
// state, the first past the cursor, never the storm or the history, and the reading records inside its budget. A probe
// by network read all 290,001 on the statistics from before the storm.
func TestTheRecoveryReadingsDueRuleReadsOnlyWhatTheIngesterDoesNotHold(t *testing.T) {
	testutil.Budget(t)
	if testing.Short() {
		t.Skip("seeds 290,000 transactions and 20,000 blocks")
	}
	const held, quiet, storm = 250_000, 20_000, 40_000
	f := newOutboundFixture(t)
	ctx := context.Background()
	f.treasuryCoins(t, 3)
	f.treasuryWalk(t, "completed")
	if _, err := ops.BeginRecovery(ctx, f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	f.ingest(t)
	f.freezeYoungStatistics(t)
	for position := int64(1); position < 5; position++ {
		f.quietBlock(t, position, "-1 hour")
	}
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		SELECT gen_random_uuid(), ?, 5 + i, lpad(to_hex(3103784960 + i), 64, '0'), repeat('b8', 32),
		       hold.opened_at - interval '1 minute', 'canonical' FROM recovery_holds AS hold, generate_series(1, ?) AS i WHERE hold.accepted_at IS NULL`,
		f.blockchainID, quiet)
	f.quietBlock(t, 6+quiet, "6 minutes")
	// Confirmed ones over blocks 1 to 5, as a chain's history is; detected ones in the newest block.
	transactions := func(count int, confirmed bool) {
		mustExec(t, f.db, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
				effective_policy_id, effective_policy_version, required_confirmation_count,
				current_confirmation_count, remaining_confirmation_count, progress_percent, confirmed_at,
				confirmation_calculated_at, scanner_stale)
			SELECT gen_random_uuid(), model.blockchain_id,
			       encode(sha256((?::boolean::text || i)::bytea), 'hex'), block.id, block.position,
			       block.block_hash, CASE WHEN ? THEN 'confirmed' ELSE 'detected' END, model.effective_policy_id,
			       model.effective_policy_version, 1, CASE WHEN ? THEN 1 ELSE 0 END,
			       CASE WHEN ? THEN 0 ELSE 1 END, CASE WHEN ? THEN 100 ELSE 0 END,
			       CASE WHEN ? THEN now() END, now(), false
			  FROM chain_transactions AS model, generate_series(1, ?) AS i
			  JOIN chain_blocks AS block ON block.blockchain_id = ? AND block.status = 'canonical'
			   AND block.position = CASE WHEN ? THEN 1 + i % 5 ELSE ? END
			 WHERE model.id = ?`, confirmed, confirmed, confirmed, confirmed, confirmed, confirmed, count,
			f.blockchainID, confirmed, 6+quiet, f.chainTxID)
	}
	transactions(held, true)
	transactions(storm, false)
	if cursor := f.scalar(t, `SELECT next_position::text FROM bitcoin_utxo_ingestion_cursors WHERE blockchain_id = ?`,
		f.blockchainID); cursor != "6" {
		t.Fatalf("the ingester's cursor is at %s, want 6, below the quiet blocks", cursor)
	}
	for _, state := range []struct{ label, sql string }{
		{"statistics from before the storm", ""},
		{"no statistics", `
			SELECT (SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
			         WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')
			           AND relname ~ '^(chain_transactions|chain_blocks|idx_chain_transactions_|uq_chain_blocks_)'),
			       (SELECT count(pg_clear_attribute_stats('public', attrelid::regclass::text, attname::text, false))
			          FROM pg_attribute WHERE attrelid IN ('public.chain_transactions'::regclass,
			               'public.chain_blocks'::regclass) AND attnum > 0 AND NOT attisdropped)`},
		{"fresh statistics", `ANALYZE chain_transactions, chain_blocks`},
	} {
		if state.sql != "" {
			mustExec(t, f.db, state.sql)
		}
		mustExec(t, f.db, `DELETE FROM recovery_send_readings`)
		var read int64
		var took time.Duration
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			// From a baseline: the backend's earlier reads not yet flushed show here too.
			before, started := transactionReads(t, tx), time.Now()
			var due []struct{ Treasury string }
			if err := tx.Raw(recoveryReadingState, f.blockchainID).Scan(&due).Error; err != nil || len(due) != 1 {
				return fmt.Errorf("the due rule = %v, %d rows; want one", err, len(due))
			}
			read, took = transactionReads(t, tx)-before, time.Since(started)
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", state.label, err)
		}
		node := &mempoolNode{}
		started := time.Now()
		spender, err := f.store.ReadRecoveryMempool(ctx, f.blockchainID, node, nil)
		reading := time.Since(started)
		t.Logf("%s: the due rule read %d transactions in %s; the reading took %s", state.label, read, took, reading)
		if read > 3 {
			t.Errorf("%s: the due rule read %d transactions, more than the first past the cursor of each state",
				state.label, read)
		}
		if err != nil || spender != "" || f.readings(t) != "1" || reading > mempoolReadingBudget {
			t.Errorf("%s: %q, %v after %s, %s readings; want one inside %s", state.label, spender, err, reading,
				f.readings(t), mempoolReadingBudget)
		}
	}
}
