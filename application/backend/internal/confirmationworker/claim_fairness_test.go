package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The claim must pass, and a step that adds nothing to rewind must not wait for the decision either; only a reorg
// fence and its rewind wait for it (scan's TestAReorgFenceWaitsForAReaderAlreadyActing).
func TestScannerClaimsTheCheckpointWhileADecisionIsInFlight(t *testing.T) {
	t.Parallel()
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
	scanner, err := scan.NewScanner(
		fixture.db,
		scan.Envelopes(noWorkSource{head: scan.Head{Position: uint64(head.NextPosition - 1), Hash: head.LastBlockHash}}),
		noDecoder{}, noWriter{},
		scan.Config{
			Stream: lateLinkStream, BlockchainID: fixture.blockchainID, AllowlistRevision: 1,
			Owner: owner, Provider: "test", LeaseDuration: 30 * time.Second, MaxReorgDepth: 8,
		})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	result, err := scanner.RunOnce(ctx)
	if err != nil || result.Outcome != scan.OutcomeNoWork {
		t.Fatalf("the scanner's cycle while the decision was in flight = %+v, %v; want no_work, "+
			"a skipped claim reads as a lease another replica holds", result, err)
	}
	select {
	case err := <-workerDone:
		t.Fatalf("the decision ended before the scanner's cycle could prove it did not wait: %v", err)
	default:
	}

	releaseOnce()
	if err := <-workerDone; err != nil {
		t.Fatalf("decision transaction: %v", err)
	}
}

// Exact, not timed: the first idle pass reads each queued row once and drops it, the next read an empty queue, and a
// chunk runs the ownership union once per transaction it read, never once per confirmed row.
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

	var queued int64
	if err := fixture.db.Raw(`SELECT count(*) FROM late_work_transactions WHERE blockchain_id = ?`,
		fixture.blockchainID).Row().Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("late work queue after the idle passes = %d (%v), want every row read once and dropped", queued, err)
	}

	mustExec(t, fixture.db, `
		INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id)
		SELECT id, blockchain_id FROM chain_transactions WHERE blockchain_id = ?`, fixture.blockchainID)
	const chunk = 64
	var plan string
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		return tx.Raw("EXPLAIN (ANALYZE, FORMAT JSON) "+lateWorkSQL, fixture.blockchainID,
			lockedLateWork(t, tx, fixture.blockchainID, chunk), fixture.blockchainID).Scan(&plan).Error
	}); err != nil {
		t.Fatal(err)
	}
	loops, scans := maxAppendLoops(t, plan)
	if loops != chunk {
		t.Fatalf("the ownership union executed %d times in a chunk of %d over %d queued confirmed rows, "+
			"want once per transaction read\n%s", loops, chunk, rows, plan)
	}
	// The shared owned-effects text's fence: inlined, its read was free to start from every deposit wallet.
	if scans["event"] != chunk || scans["effect"] != chunk {
		t.Fatalf("the owned arms scanned their event CTE %d and effect CTE %d times in a chunk of %d, want each "+
			"transaction's events, then their effects, materialised once per transaction read\n%s",
			scans["event"], scans["effect"], chunk, plan)
	}
}

func TestADecisionThatKeepsFailingDoesNotHoldTheQueue(t *testing.T) {
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	linkTransactionToLedger(t, fixture)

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
			effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'detected', true, ?, ?, ?, 0, ?, 0,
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
	t.Parallel()
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	linkTransactionToLedger(t, fixture)
	refuseAtCommit(t, fixture.db, "ledger_postings", "INSERT",
		"NEW.chain_effect_id = '"+fixture.ownedEffectID.String()+"'")

	result, err := drainAsRuntime(t, fixture.db, fixture.blockchainID, lateLinkStream)
	requireParkedAtCommit(t, result, err, fixture.transactionID)
	if count := chainEffectPostings(t, fixture); count != 0 {
		t.Fatalf("chain-effect postings after the refused commit = %d, want 0", count)
	}

	mustExec(t, fixture.db, `DROP TRIGGER test_refuse_at_commit ON ledger_postings`)
	if _, err := drainAsRuntime(t, fixture.db, fixture.blockchainID, lateLinkStream); err != nil {
		t.Fatalf("drain once the check admits it: %v", err)
	}
	if count := chainEffectPostings(t, fixture); count != 1 {
		t.Fatalf("chain-effect postings once the check admits it = %d, want 1", count)
	}
}

// The rules of a payout's end are read at the commit that links it: one refused there keeps its transaction unconfirmed
// and reported on every drain, and the deposit behind it is credited in the same one.
func TestAPayoutLinkRefusedAtCommitDoesNotHoldTheDepositsBehindIt(t *testing.T) {
	t.Parallel()
	m := seedMoveNetwork(t, evmChecksummedTreasury, "evm")
	payout := uuid.New()
	mustExec(t, m.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, external_id)
		VALUES (?, ?, ?, 2.5, 'address', ?, 'normal', 'queued', now(), 'commit-refusal-test', 'refused')`,
		payout, m.blockchainID, m.assetID, m.network.foreign)
	hash, _ := m.sign(t, payout, m.network.treasury)
	m.broadcast(t, payout, hash)
	sent := m.land(t, 30, hash, treasuryEffect{address: m.at(m.network.treasury), amount: "-2.5"},
		treasuryEffect{address: m.at(m.network.foreign), amount: "2.5"})
	deposit := m.land(t, 40, m.nextHash(), treasuryEffect{address: m.at(m.network.foreign), amount: "-10"},
		treasuryEffect{address: m.at(m.network.ours), amount: "10", wallet: &m.oursWalletID})
	refuseAtCommit(t, m.db, "withdrawals", "UPDATE", "NEW.id = '"+payout.String()+"' AND NEW.status = 'confirming'")
	for range 2 {
		result, err := drainAsRuntime(t, m.db, m.blockchainID, m.stream)
		requireParkedAtCommit(t, result, err, sent)
		if got := m.posted(t, deposit); len(got) != 1 {
			t.Fatalf("the deposit behind the refused payout posted %q, want its credit in the first drain, once", got)
		}
		if status, linked := m.status(t, payout); status != "broadcast" || linked != nil {
			t.Fatalf("the refused payout is %s linked to %v, want broadcast and unlinked", status, linked)
		}
	}

	mustExec(t, m.db, `DROP TRIGGER test_refuse_at_commit ON withdrawals`)
	m.confirm(t)
	if status, linked := m.status(t, payout); status != "confirming" || linked == nil || *linked != sent {
		t.Fatalf("once admitted the payout is %s linked to %v, want confirming on %s", status, linked, sent)
	}
}

// A failure before any claim names no transaction: the drain stops at once instead of parking one never claimed.
func TestAFailureBeforeAnyClaimStopsTheDrain(t *testing.T) {
	t.Parallel()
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

// The most times an Append ran, and the most times each CTE was scanned.
func maxAppendLoops(t *testing.T, plan string) (int, map[string]int) {
	t.Helper()
	var explained []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
		t.Fatalf("decode EXPLAIN output: %v\n%s", err, plan)
	}
	loops, seen, scans := 0, false, map[string]int{}
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		actual, _ := node["Actual Loops"].(float64)
		if node["Node Type"] == "Append" {
			seen = true
			loops = max(loops, int(actual))
		}
		if name, ok := node["CTE Name"].(string); ok && node["Node Type"] == "CTE Scan" {
			scans[name] = max(scans[name], int(actual))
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
	return loops, scans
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
			effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, processed_position,
			scanner_lag, created_at, updated_at
		)
		SELECT gen_random_uuid(), ?, '0x' || lpad(to_hex(n), 64, '0'), ?, 1, ?,
		       'confirmed', true, ?, ?, ?, ?, 0, 100, now(), now(), false, 1, 0,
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
		ledger_chain_transaction_roles, ledger_postings, deposit_wallets`)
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
