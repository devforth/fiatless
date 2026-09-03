package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The scanner and the confirmation worker meet on one row, the chain's
// checkpoint. The worker holds a share lock on it for the whole decision so a
// reorg rewind — lockLease, FOR UPDATE — cannot land underneath a confirmation
// that was computed from the pre-rewind cursor. The scanner's lease claim is
// SKIP LOCKED, so whatever the worker holds must not conflict with it: when it
// did (FOR SHARE against a FOR UPDATE claim) every claim during a decision read
// as "another replica has the lease" and the live lane drained nothing.
// Measured on Nile on 2026-09-02 with a confirmation backlog: 2 real scanner
// cycles a minute against a 20 blocks/min chain, 3,214 confirmation drain
// timeouts in task_health.
//
// The construction: the worker's own checkpoint read is held open, uncommitted,
// and the real scanner runs one cycle against it. Two things must hold at once.
// The claim must go through (the scanner does not skip the row), and the
// scanner must then WAIT on its own lockLease until the decision commits, which
// is the reorg guard the share lock exists for. The wait is proven through
// pg_stat_activity, so a run in which the worker's lock silently was not held
// fails rather than passing by accident.
func TestScannerClaimsTheCheckpointWhileADecisionIsInFlight(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)

	held, release := make(chan struct{}), make(chan struct{})
	workerDone := make(chan error, 1)
	go func() {
		workerDone <- fixture.db.Transaction(func(tx *gorm.DB) error {
			if _, err := loadCheckpoint(tx, fixture.blockchainID, lateLinkStream); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	releaseOnce := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	defer releaseOnce()

	var head struct {
		NextPosition  int64  `gorm:"column:next_position"`
		LastBlockHash string `gorm:"column:last_block_hash"`
	}
	if err := fixture.db.Raw(`
		SELECT next_position, last_block_hash FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = ?`,
		fixture.blockchainID, lateLinkStream).Scan(&head).Error; err != nil {
		t.Fatal(err)
	}
	const owner = "fairness-scanner"
	scanner, err := scan.NewScanner[struct{}](
		fixture.db,
		noWorkSource{head: scan.Head{Position: uint64(head.NextPosition - 1), Hash: head.LastBlockHash}},
		noDecoder{}, noWriter{},
		scan.Config{
			Stream: lateLinkStream, BlockchainID: fixture.blockchainID, AllowlistRevision: 1,
			Owner: owner, Provider: "test", LeaseDuration: 30 * time.Second, MaxReorgDepth: 8,
		})
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		result scan.Result
		err    error
	}
	scanDone := make(chan outcome, 1)
	go func() {
		result, err := scanner.RunOnce(context.Background())
		scanDone <- outcome{result: result, err: err}
	}()

	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case out := <-scanDone:
			t.Fatalf("the scanner finished while the decision was still in flight; "+
				"the claim skipped the checkpoint instead of taking it: result=%+v err=%v",
				out.result, out.err)
		default:
		}
		var waiting struct {
			Pid      int
			Blockers int
		}
		row := fixture.db.Raw(`
			SELECT pid, cardinality(pg_blocking_pids(pid)) AS blockers
			  FROM pg_stat_activity
			 WHERE datname = current_database()
			   AND wait_event_type = 'Lock'
			   AND query ILIKE '%chain_sync_checkpoints%FOR UPDATE%'
			 LIMIT 1`).Scan(&waiting)
		if row.Error != nil {
			t.Fatal(row.Error)
		}
		if row.RowsAffected == 1 && waiting.Blockers > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the scanner never reached its checkpoint lock wait")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The claim is its own statement and committed before the wait began, so
	// the lease is already the scanner's while the decision is still open.
	var leaseOwner *string
	if err := fixture.db.Raw(`
		SELECT lease_owner FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = ?`,
		fixture.blockchainID, lateLinkStream).Scan(&leaseOwner).Error; err != nil {
		t.Fatal(err)
	}
	if leaseOwner == nil || *leaseOwner != owner {
		t.Fatalf("lease_owner while the scanner waits = %v, want %q", leaseOwner, owner)
	}

	releaseOnce()
	if err := <-workerDone; err != nil {
		t.Fatalf("decision transaction: %v", err)
	}
	out := <-scanDone
	if out.err != nil || out.result.Outcome != scan.OutcomeNoWork {
		t.Fatalf("scanner cycle after the decision committed = %+v, %v; want no_work", out.result, out.err)
	}
}

// The claim used to be one OR of three arms, the third of which re-evaluated
// the three-way ownership union for every CONFIRMED row of the chain on every
// cycle — growing with history, forever, and all of it under the checkpoint
// lock. With nothing to do the worker scanned everything and only then said so.
//
// The assertion is exact rather than timed: the union is an Append node in the
// plan, and it must execute once per claim. Correlated to the row it executed
// once per confirmed row — 8,001 times here. The wall time is logged for the
// record. Measured over these 8,000 rows, each with one event and one foreign
// effect, best of three on postgres:18-alpine in a container: the original
// OR-of-arms claim took 97 ms, the split claim with the union correlated to
// the row 88 ms, the split claim with the union scoped to the chain 3 ms.
func TestClaimWithNothingToDoDoesNotScanEveryConfirmedTransaction(t *testing.T) {
	const rows = 8_000

	fixture := seedConfirmedTransactionWithoutVisibility(t)
	seedConfirmedHistory(t, fixture, rows)
	processor, err := NewProcessor(fixture.db, "claim-cost-test")
	if err != nil {
		t.Fatal(err)
	}

	best := time.Duration(1<<63 - 1)
	for range 3 {
		started := time.Now()
		err := processor.ProcessNext(t.Context(), fixture.blockchainID, lateLinkStream)
		elapsed := time.Since(started)
		if !errors.Is(err, ErrNoTransaction) {
			t.Fatalf("claim over %d confirmed rows with nothing to do = %v, want ErrNoTransaction", rows, err)
		}
		if elapsed < best {
			best = elapsed
		}
	}
	t.Logf("claim with nothing to do over %d confirmed rows: %s (best of 3)", rows, best)

	late := lateLinkClaim(fixture.blockchainID)
	var plan string
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		return tx.Raw("EXPLAIN (ANALYZE, FORMAT JSON) "+late.sql, append(late.args, skipArray(nil))...).Scan(&plan).Error
	}); err != nil {
		t.Fatal(err)
	}
	if loops := maxAppendLoops(t, plan); loops != 1 {
		t.Fatalf("the ownership union executed %d times in one late-link claim over %d confirmed rows, "+
			"want once: it is correlated to the row again\n%s", loops, rows, plan)
	}
}

// The claim serves the oldest row first, so a transaction whose decision fails
// for good — here one that reaches its required count with no canonical event
// left to promote — used to be claimed first on every cycle, fail, abort the
// drain, and hold every transaction behind it. The cycle must park it, get to
// the rest, and still report it.
func TestADecisionThatKeepsFailingDoesNotHoldTheQueue(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	linkTransactionToProject(t, fixture)

	var policyID uuid.UUID
	var required, version int
	if err := fixture.db.Raw(`
		SELECT head.policy_id, policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?
	`, fixture.blockchainID).Row().Scan(&policyID, &required, &version); err != nil {
		t.Fatal(err)
	}
	var block struct {
		ID   uuid.UUID `gorm:"column:id"`
		Hash string    `gorm:"column:block_hash"`
	}
	if err := fixture.db.Raw(`
		SELECT id, block_hash FROM chain_blocks WHERE blockchain_id = ?`,
		fixture.blockchainID).Scan(&block).Error; err != nil {
		t.Fatal(err)
	}
	// Older than the fixture's transaction, included, never counted, and with
	// no event at all: it confirms on the first pass and then has nothing to
	// promote, which advanceTx refuses every time.
	stuck := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, effective_policy_id,
			effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'detected', true, ?, ?, 'count', ?, 0, ?, 0,
			now() - interval '1 hour', true, now() - interval '1 hour', now() - interval '1 hour')`,
		stuck, fixture.blockchainID, "0x"+fmt.Sprintf("%064x", 0xdead), block.ID, block.Hash,
		policyID, version, required, required)

	processor, err := NewProcessor(fixture.db, "head-of-line-test")
	if err != nil {
		t.Fatal(err)
	}
	result, err := Drain(t.Context(), processor, fixture.blockchainID, lateLinkStream, 5)
	var failure *TransactionError
	if !errors.As(err, &failure) || failure.TransactionID != stuck ||
		!strings.Contains(failure.Error(), "no matching non-orphaned canonical events") {
		t.Fatalf("drain error = %v, want the stuck transaction's own failure", err)
	}
	if result.Disposition != DrainCaughtUp || result.Processed != 1 {
		t.Fatalf("drain result = %+v, want caught up with the late-linked transaction processed", result)
	}
	if count := chainEffectPostings(t, fixture); count != 1 {
		t.Fatalf("chain-effect postings behind the stuck transaction = %d, want 1", count)
	}
	var state string
	if err := fixture.db.Raw(`SELECT state FROM chain_transactions WHERE id = ?`, stuck).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state != "detected" {
		t.Fatalf("stuck transaction state = %q, want its failed decision rolled back", state)
	}
}

// maxAppendLoops reads how many times the plan's UNION ALL ran.
func maxAppendLoops(t *testing.T, plan string) int {
	t.Helper()
	var explained []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
		t.Fatalf("decode EXPLAIN output: %v\n%s", err, plan)
	}
	loops, seen := 0, false
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		if node["Node Type"] == "Append" {
			seen = true
			if actual, _ := node["Actual Loops"].(float64); int(actual) > loops {
				loops = int(actual)
			}
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			if childNode, ok := child.(map[string]any); ok {
				walk(childNode)
			}
		}
	}
	walk(explained[0].Plan)
	if !seen {
		t.Fatalf("the plan has no Append node, so the ownership union is not in it\n%s", plan)
	}
	return loops
}

// seedConfirmedHistory bulk-inserts confirmed transactions that carry an event
// and one effect at an address nobody controls, so none of them is owned and
// the worker has nothing to do for any of them — the steady state of a chain
// with history.
func seedConfirmedHistory(t *testing.T, fixture lateLinkFixture, rows int) {
	t.Helper()
	var block struct {
		ID   uuid.UUID `gorm:"column:id"`
		Hash string    `gorm:"column:block_hash"`
	}
	if err := fixture.db.Raw(`
		SELECT id, block_hash FROM chain_blocks WHERE blockchain_id = ? LIMIT 1`,
		fixture.blockchainID).Scan(&block).Error; err != nil {
		t.Fatal(err)
	}
	var policyID uuid.UUID
	var required, version int
	if err := fixture.db.Raw(`
		SELECT head.policy_id, policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?
	`, fixture.blockchainID).Row().Scan(&policyID, &required, &version); err != nil {
		t.Fatal(err)
	}
	mustExec(t, fixture.db, fmt.Sprintf(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, effective_policy_id,
			effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, processed_position,
			scanner_lag, created_at, updated_at
		)
		SELECT gen_random_uuid(), ?, '0x' || lpad(to_hex(n), 64, '0'), ?, 1, ?,
		       'confirmed', true, ?, ?, 'count', ?, ?, 0, 100, now(), now(), false, 1, 0,
		       now(), now()
		  FROM generate_series(1, %d) AS n`, rows),
		fixture.blockchainID, block.ID, block.Hash, policyID, version, required, required)
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		)
		SELECT gen_random_uuid(), ?, ?, 1, ?, transaction.id,
		       'tron:' || transaction.tx_hash || ':transfer', transaction.tx_hash,
		       'tron_transfer', 'node', 'canonical', 'confirmed', 1, now(), now(), now()
		  FROM chain_transactions AS transaction
		 WHERE transaction.blockchain_id = ?
		   AND NOT EXISTS (
		       SELECT 1 FROM chain_events AS existing
		        WHERE existing.chain_transaction_id = transaction.id)`,
		fixture.blockchainID, block.ID, block.Hash, fixture.blockchainID)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind
		)
		SELECT gen_random_uuid(), ?, event.id, 'sender:TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb',
		       0, ?, NULL, 'TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb',
		       (-3.75)::numeric, '-3750000', 'balance_delta'
		  FROM chain_events AS event
		 WHERE event.blockchain_id = ?
		   AND NOT EXISTS (
		       SELECT 1 FROM chain_effects AS existing WHERE existing.event_id = event.id)`,
		fixture.blockchainID, fixture.assetID, fixture.blockchainID)
	// Production tables have statistics; a fresh clone does not, and a plan
	// chosen blind is not the plan the measurement is about.
	mustExec(t, fixture.db, `ANALYZE chain_transactions, chain_events, chain_effects,
		project_chain_transactions, project_asset_postings, deposit_wallets`)
}

// noWorkSource reports the checkpoint's own anchor as the head, so a scanner
// cycle is a no-work cycle: claim, read heads, lock the lease, record the
// observation. Nothing else on the interface is reachable from that path.
type noWorkSource struct{ head scan.Head }

func (s noWorkSource) Heads(context.Context) (scan.Heads, error) {
	return scan.Heads{Observed: s.head, ObservedAt: time.Now()}, nil
}

func (noWorkSource) Header(context.Context, uint64) (scan.BlockHeader, error) {
	return scan.BlockHeader{}, errors.New("no-work source has no headers")
}

func (noWorkSource) Block(context.Context, uint64) (scan.BlockEnvelope[struct{}], error) {
	return scan.BlockEnvelope[struct{}]{}, errors.New("no-work source has no blocks")
}

type noDecoder struct{}

func (noDecoder) Decode(struct{}) (scan.DecodedTransaction, error) {
	return scan.DecodedTransaction{}, errors.New("no-work cycle decodes nothing")
}

type noWriter struct{}

func (noWriter) WriteTx(context.Context, *gorm.DB, canonical.Batch) (canonical.Result, error) {
	return canonical.Result{}, errors.New("no-work cycle writes nothing")
}

func (noWriter) PersistConflict(context.Context, *canonical.ContentConflictError) error {
	return errors.New("no-work cycle has no conflicts")
}
