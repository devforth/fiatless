package confirmationworker

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// n detected transactions in the network's first block, oldest first, as a dust block leaves them waiting.
func pendingBacklog(t *testing.T, f evmCustomers, n int) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
		    id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
		    effective_policy_id, effective_policy_version, required_confirmation_count,
		    current_confirmation_count, remaining_confirmation_count, progress_percent, confirmation_calculated_at,
		    scanner_stale, scanner_lag, sender_address, created_at, updated_at)
		SELECT gen_random_uuid(), block.blockchain_id, '0xbac0' || lpad(to_hex(n), 60, '0'), block.id, block.position,
		       block.block_hash, 'detected', true, head.policy_id, policy.version,
		       policy.required_confirmation_count, 0, policy.required_confirmation_count, 0,
		       now() - interval '1 hour', false, 0, ?, now() - interval '2 hours' + n * interval '1 microsecond',
		       now() - interval '1 hour'
		  FROM generate_series(1, ?) AS n
		 CROSS JOIN (SELECT id, blockchain_id, position, block_hash FROM chain_blocks
		              WHERE blockchain_id = ? AND status = 'canonical' ORDER BY position LIMIT 1) AS block
		  JOIN confirmation_policy_heads AS head ON head.blockchain_id = block.blockchain_id
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id`,
		strings.ToLower(f.stranger), n, f.blockchainID)
}

// Every node of a JSON plan.
func planNodes(node map[string]any) []map[string]any {
	nodes := []map[string]any{node}
	children, _ := node["Plans"].([]any)
	for _, child := range children {
		nodes = append(nodes, planNodes(child.(map[string]any))...)
	}
	return nodes
}

// The cursor claim walks the pending-by-age index from the oldest or from the last it took, never sorting the
// backlog, with absent, stale or fresh statistics.
func TestTheConfirmationClaimReadsTheOldestPendingByIndex(t *testing.T) {
	t.Parallel()
	for _, statistics := range []string{"absent", "stale", "fresh"} {
		t.Run(statistics, func(t *testing.T) {
			f := seedEVMCustomersOn(t, "97")
			node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
				stamp: stampEVM, prefix: "0x", started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
			_, run := bscScanner(t, f, node)
			node.move("a", 14)
			runPast(t, f.db, f.blockchainID, chainevm.Stream, 13, 6, run, bscLeaseWait)
			if statistics == "stale" {
				mustExec(t, f.db, `ANALYZE`)
			}
			pendingBacklog(t, f, 20_000)
			if statistics == "fresh" {
				mustExec(t, f.db, `ANALYZE`)
			}
			var middle claimCursor
			if err := f.db.Raw(`SELECT created_at, id FROM chain_transactions WHERE tx_hash = ?`,
				"0xbac0"+fmt.Sprintf("%060x", 10_000)).Row().Scan(&middle.createdAt, &middle.id); err != nil {
				t.Fatal(err)
			}
			for name, after := range map[string]*claimCursor{"the first claim": nil, "a claim after another": &middle} {
				var plan string
				rolledBack := errors.New("rolled back")
				if err := runtimeConnection(t, f.db).Transaction(func(tx *gorm.DB) error {
					checkpoint, err := loadCheckpoint(tx, f.blockchainID, chainevm.Stream)
					if err != nil {
						return err
					}
					position, err := checkpoint.continuousPosition()
					if err != nil {
						return err
					}
					claim := cursorClaims(f.blockchainID, checkpoint, position, after)[0]
					if err := tx.Raw("EXPLAIN (FORMAT JSON) "+claim.sql, append(claim.args, "{}")...).Row().
						Scan(&plan); err != nil {
						return err
					}
					return rolledBack
				}); !errors.Is(err, rolledBack) {
					t.Fatalf("explain %s: %v", name, err)
				}
				var root []map[string]any
				if err := json.Unmarshal([]byte(plan), &root); err != nil {
					t.Fatal(err)
				}
				indexed, sorted, from := false, false, after == nil
				for _, node := range planNodes(root[0]["Plan"].(map[string]any)) {
					if node["Index Name"] == "idx_chain_transactions_pending_by_age" {
						indexed = true
						condition, _ := node["Index Cond"].(string)
						from = from || strings.Contains(condition, "created_at")
					}
					sorted = sorted || node["Node Type"] == "Sort" || node["Node Type"] == "Incremental Sort"
				}
				if !indexed || sorted || !from {
					t.Fatalf("with %s statistics %s walks the pending-by-age index %v (from the last claimed %v) and "+
						"sorts %v, want the index from there and no sort:\n%s", statistics, name, indexed, from, sorted,
						plan)
				}
			}
		})
	}
}

// At one reading the claim continues after the last it took, then starts over from the oldest; a claim that finds
// nothing, or a new reading, starts from the oldest.
func TestTheCursorClaimContinuesAfterTheLastAndStartsOverFromTheOldest(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomersOn(t, "97")
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		stamp: stampEVM, prefix: "0x", started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	node.move("a", 14)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 13, 6, run, bscLeaseWait)
	pendingBacklog(t, f, 3)
	processor, err := NewProcessor(runtimeConnection(t, f.db), "cursor-claim")
	if err != nil {
		t.Fatal(err)
	}
	// One claim as the lane makes it, rolled back: the transactions stay claimable.
	claimed := func(skip ...uuid.UUID) (string, uuid.UUID) {
		t.Helper()
		var hash string
		var id uuid.UUID
		rolledBack := errors.New("rolled back")
		if err := processor.db.Transaction(func(tx *gorm.DB) error {
			checkpoint, err := loadCheckpoint(tx, f.blockchainID, chainevm.Stream)
			if err != nil {
				return err
			}
			position, err := checkpoint.continuousPosition()
			if err != nil {
				return err
			}
			at := readingOf(checkpoint, position)
			transaction, err := claimTransaction(tx, skip,
				cursorClaims(f.blockchainID, checkpoint, position, processor.cursor(f.blockchainID, at))...)
			processor.moveCursor(f.blockchainID, at, transaction, err)
			if errors.Is(err, ErrNoTransaction) {
				hash = "none"
				return rolledBack
			}
			hash, id = transaction.TxHash, transaction.ID
			if err != nil {
				return err
			}
			return rolledBack
		}); !errors.Is(err, rolledBack) {
			t.Fatalf("claim: %v", err)
		}
		return hash, id
	}
	pending := func(n int64) string { return "0xbac0" + fmt.Sprintf("%060x", n) }
	var ids []uuid.UUID
	for step, want := range []string{pending(1), pending(2), pending(3), pending(1), pending(2)} {
		got, id := claimed()
		if got != want {
			t.Fatalf("claim %d took %s, want %s: after the last claimed, then from the oldest", step+1, got, want)
		}
		if step < 3 {
			ids = append(ids, id)
		}
	}
	if got, _ := claimed(ids...); got != "none" || len(processor.cursors) > 0 {
		t.Fatalf("with every pending transaction passed over the claim took %s and kept cursors %+v; want none and "+
			"no cursor", got, processor.cursors)
	}
	if got, _ := claimed(); got != pending(1) {
		t.Fatalf("after a claim found nothing the next took %s, want the oldest", got)
	}
	if got, _ := claimed(); got != pending(2) {
		t.Fatalf("the next claim took %s, want the one after the oldest", got)
	}
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET node_heads_observed_at = node_heads_observed_at + interval '1 second'
		WHERE blockchain_id = ? AND stream = ?`, f.blockchainID, chainevm.Stream)
	if got, _ := claimed(); got != pending(1) {
		t.Fatalf("at a new checkpoint reading the claim took %s, want the oldest: what it claimed is claimable again", got)
	}
	// Another worker holds the next one.
	other := f.db.Begin()
	defer other.Rollback()
	mustExec(t, other, `SELECT 1 FROM chain_transactions WHERE id = ? FOR UPDATE`, ids[1])
	defer time.AfterFunc(5*time.Second, func() { other.Rollback() }).Stop()
	if got, _ := claimed(); got != pending(3) {
		t.Fatalf("beside a worker that holds the next one the claim took %s, want the one after it, without waiting", got)
	}
}
