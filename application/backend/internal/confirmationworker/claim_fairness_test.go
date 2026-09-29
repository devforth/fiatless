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
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The claim must pass, and the scanner must then wait on lockLease until the decision commits.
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

// Exact, not timed: the union's Append node must execute once per claim, not once per confirmed row.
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
	// Older, included, never counted and eventless: advanceTx refuses it on every pass.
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

const refusedAtCommit = "a deferred check refuses this at commit"

// A check on table deferred to COMMIT, refusing every row event it fires on where when holds.
func refuseAtCommit(t *testing.T, db *gorm.DB, table, event, when string) {
	t.Helper()
	mustExec(t, db, `
		CREATE FUNCTION test_refuse_at_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION '`+refusedAtCommit+`' USING ERRCODE = '23514';
		END $$`)
	mustExec(t, db, `
		CREATE CONSTRAINT TRIGGER test_refuse_at_commit AFTER `+event+` ON `+table+`
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (`+when+`) EXECUTE FUNCTION test_refuse_at_commit()`)
}

// Drains the network's confirmations as the lane's role.
func drainAsRuntime(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, stream string) (DrainResult, error) {
	t.Helper()
	var result DrainResult
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, processorErr := NewProcessor(runtime, "commit-refusal-test")
		if processorErr != nil {
			t.Fatal(processorErr)
		}
		result, err = Drain(t.Context(), processor, blockchainID, stream, 10)
	})
	return result, err
}

// The drain parked transactionID on the refusal and went on to catch up.
func requireParkedAtCommit(t *testing.T, result DrainResult, err error, transactionID uuid.UUID) {
	t.Helper()
	var parked *TransactionError
	if !errors.As(err, &parked) || parked.TransactionID != transactionID || !strings.Contains(err.Error(), refusedAtCommit) {
		t.Fatalf("drain error = %v, want transaction %s parked on the refusal at commit", err, transactionID)
	}
	if result.Disposition != DrainCaughtUp {
		t.Fatalf("drain result = %+v, want it caught up past the parked transaction", result)
	}
}

// A late materialisation refused at COMMIT is parked like one refused at its statement, not claimed first forever.
func TestALateMaterialisationRefusedAtCommitDoesNotHoldTheQueue(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	linkTransactionToProject(t, fixture)
	refuseAtCommit(t, fixture.db, "project_asset_postings", "INSERT",
		"NEW.chain_effect_id = '"+fixture.ownedEffectID.String()+"'")

	result, err := drainAsRuntime(t, fixture.db, fixture.blockchainID, lateLinkStream)
	requireParkedAtCommit(t, result, err, fixture.transactionID)
	if count := chainEffectPostings(t, fixture); count != 0 {
		t.Fatalf("chain-effect postings after the refused commit = %d, want 0", count)
	}

	mustExec(t, fixture.db, `DROP TRIGGER test_refuse_at_commit ON project_asset_postings`)
	if _, err := drainAsRuntime(t, fixture.db, fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("drain once the check admits it: %v", err)
	}
	if count := chainEffectPostings(t, fixture); count != 1 {
		t.Fatalf("chain-effect postings once the check admits it = %d, want 1", count)
	}
}

// A failure before any claim names no transaction: the drain stops at once instead of parking one never claimed.
func TestAFailureBeforeAnyClaimStopsTheDrain(t *testing.T) {
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	result, err := drainAsRuntime(t, fixture.db, fixture.blockchainID, "live:absent:canonical:v1")
	var parked *TransactionError
	if err == nil || errors.As(err, &parked) || !strings.Contains(err.Error(), "confirmation checkpoint is unavailable") {
		t.Fatalf("drain error = %v, want the missing checkpoint's own error with nothing parked", err)
	}
	if result != (DrainResult{}) {
		t.Fatalf("drain result = %+v, want it stopped at once", result)
	}
}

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
	// ANALYZE: a fresh clone has no statistics, and a blind plan is not the one being measured.
	mustExec(t, fixture.db, `ANALYZE chain_transactions, chain_events, chain_effects,
		project_chain_transactions, project_asset_postings, deposit_wallets`)
}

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
