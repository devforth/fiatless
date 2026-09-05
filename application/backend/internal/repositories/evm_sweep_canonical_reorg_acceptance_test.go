package repositories_test

import (
	"context"
	"fiatless/internal/testutil"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// sweepReorgNow reads the database clock, so every timestamp this test writes
// is comparable with the ones the guards compare against.
func sweepReorgNow(t *testing.T, db *gorm.DB) time.Time {
	t.Helper()
	var now time.Time
	if err := db.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		t.Fatalf("read database time: %v", err)
	}
	return now.UTC()
}

const (
	sweepReorgPrincipalAtomic = "500000000000000000" // 0.5
	sweepReorgFeeAtomic       = "21000000000000"     // 0.000021
)

type sweepReorgFixture struct {
	db            *gorm.DB
	blockchainID  uuid.UUID
	transactionID uuid.UUID
	executionID   uuid.UUID
	accountID     uuid.UUID
	blockPosition int64
	checkpointID  uuid.UUID
}

// settleSweepForReorg drives a sweep all the way to settled through the real
// settlement and confirmation runtimes, so the reorg tests start from state the
// production path actually produces rather than a hand-written row.
func settleSweepForReorg(t *testing.T) sweepReorgFixture {
	t.Helper()
	fixture, prepared := seedBroadcastSweep(t)
	writeSweepCanonicalTransfer(
		t, fixture, prepared.TxHash, sweepReorgPrincipalAtomic, sweepReorgFeeAtomic)

	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link canonical sweep transfer: %v", err)
	}
	advanceConfirmationCheckpoint(
		t, fixture.db, fixture.checkpoint.ID,
		fixture.block.Position+2, fixture.block.Position+2,
	)
	confirmSweepThroughRuntime(t, fixture.db, fixture.asset.BlockchainID)

	// Settlement only completes once the canonical fee posting exists, which is
	// why it runs a second time after confirmation.
	settled, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("settle canonical sweep transfer: %v", err)
	}
	if !settled.Settled {
		t.Fatalf("sweep did not settle: %+v", settled)
	}

	var transaction models.ChainTransaction
	if err := fixture.db.First(&transaction, "blockchain_id = ? AND tx_hash = ?",
		fixture.asset.BlockchainID, prepared.TxHash).Error; err != nil {
		t.Fatal(err)
	}
	// gorm cannot scan a uuid column into a bare uuid.UUID (it treats [16]byte as
	// a byte slice), so the destination carries an explicit column tag.
	var account struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := fixture.db.Raw(`
		SELECT id FROM project_asset_accounts
		 WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id = ?
	`, outboundDefaultProjectID, fixture.asset.BlockchainID,
		fixture.asset.NativeAssetID).Scan(&account).Error; err != nil {
		t.Fatal(err)
	}
	accountID := account.ID
	if accountID == uuid.Nil {
		t.Fatal("settled sweep produced no project asset account")
	}

	assertSweepExecutionStatus(t, fixture.db, prepared.ExecutionID, "settled")
	return sweepReorgFixture{
		db: fixture.db, blockchainID: fixture.asset.BlockchainID,
		transactionID: transaction.ID, executionID: prepared.ExecutionID,
		accountID: accountID, blockPosition: fixture.block.Position,
		checkpointID: fixture.checkpoint.ID,
	}
}

func confirmSweepThroughRuntime(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(db, "sweep-reorg-confirmation-worker")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(
		context.Background(), blockchainID, confirmationTestStream,
	); err != nil {
		t.Fatalf("confirm canonical sweep transfer: %v", err)
	}
}

// reorgSweepTransaction performs the scanner's own rewind: the transaction is
// marked reverted and the reorg is projected inside one transaction, exactly as
// the live scanner does it.
func reorgSweepTransaction(t *testing.T, fixture sweepReorgFixture) {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(fixture.db, "sweep-reorg-worker")
	if err != nil {
		t.Fatal(err)
	}
	now := sweepReorgNow(t, fixture.db)
	var transaction models.ChainTransaction
	if err := fixture.db.First(&transaction, "id = ?", fixture.transactionID).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&models.ChainTransaction{}).
			Where("id = ? AND state <> 'reverted'", fixture.transactionID).
			Updates(map[string]any{
				"state":              models.ChainTransactionStateReverted,
				"inclusion_block_id": nil, "inclusion_position": nil, "inclusion_block_hash": nil,
				"current_confirmation_count":   int64(0),
				"remaining_confirmation_count": transaction.RequiredConfirmationCount,
				"progress_percent":             int16(0), "required_position": nil,
				"processed_position":         nil,
				"confirmation_calculated_at": now, "scanner_stale": true, "scanner_lag": nil,
				"reverted_at": now, "updated_at": now,
			})
		if result.Error != nil {
			return result.Error
		}
		if err := processor.ReverseReorgTx(t.Context(), tx, fixture.transactionID, now); err != nil {
			return err
		}
		return tx.Model(&models.ChainEvent{}).
			Where("chain_transaction_id = ?", fixture.transactionID).
			Updates(map[string]any{
				"status":     models.ChainEventStatusOrphaned,
				"finality":   models.ChainFinalityProvisional,
				"updated_at": now,
			}).Error
	}); err != nil {
		t.Fatalf("atomically project canonical sweep reorg: %v", err)
	}
}

// reappearSweepTransaction restores the exact same transaction to the chain and
// re-runs confirmation, which is what resolves the case. A receipt outcome is
// immutable once known, so a same-hash reappearance can only carry the same
// outcome — the divergence classifier is covered by its own unit test.
func reappearSweepTransaction(t *testing.T, fixture sweepReorgFixture) {
	t.Helper()
	now := sweepReorgNow(t, fixture.db)
	if err := fixture.db.Exec(`
		UPDATE chain_events
		   SET status = 'canonical', finality = 'confirmed', updated_at = ?
		 WHERE chain_transaction_id = ?
	`, now, fixture.transactionID).Error; err != nil {
		t.Fatalf("restore canonical events: %v", err)
	}
	// Inclusion evidence is cleared by the rewind, so the reappearance restores
	// it from the canonical event exactly as re-ingestion would.
	if err := fixture.db.Exec(`
		UPDATE chain_transactions AS transaction
		   SET state = 'detected', reverted_at = NULL, confirmed_at = NULL,
		       inclusion_block_id = inclusion.block_id,
		       inclusion_position = inclusion.block_position,
		       inclusion_block_hash = inclusion.block_hash,
		       current_confirmation_count = 0, progress_percent = 0,
		       confirmation_calculated_at = ?, scanner_stale = false,
		       updated_at = ?
		  FROM (
		       SELECT event.block_id, event.block_position, event.block_hash
		         FROM chain_events event
		        WHERE event.chain_transaction_id = ?
		          AND event.status = 'canonical'
		          AND event.block_id IS NOT NULL
		        ORDER BY event.block_position DESC, event.id
		        LIMIT 1
		  ) AS inclusion
		 WHERE transaction.id = ?
	`, now, now, fixture.transactionID, fixture.transactionID).Error; err != nil {
		t.Fatalf("restore canonical transaction: %v", err)
	}
	advanceConfirmationCheckpoint(
		t, fixture.db, fixture.checkpointID,
		fixture.blockPosition+2, fixture.blockPosition+2,
	)
	confirmSweepThroughRuntime(t, fixture.db, fixture.blockchainID)
}

func assertSweepExecutionStatus(t *testing.T, db *gorm.DB, executionID uuid.UUID, want string) {
	t.Helper()
	var status string
	if err := db.Raw(
		`SELECT status FROM evm_sweep_leg_executions WHERE id = ?`, executionID,
	).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	if status != want {
		t.Fatalf("sweep execution status = %q, want %q", status, want)
	}
}

func assertSweepAccountFrozen(t *testing.T, db *gorm.DB, accountID uuid.UUID, frozen bool) {
	t.Helper()
	var row struct {
		Status     string  `gorm:"column:status"`
		ReasonCode *string `gorm:"column:status_reason_code"`
	}
	if err := db.Raw(`
		SELECT status, status_reason_code FROM project_asset_accounts WHERE id = ?
	`, accountID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if frozen {
		if row.Status != "frozen" || row.ReasonCode == nil ||
			*row.ReasonCode != "evm_sweep_canonical_reorg" {
			t.Fatalf("account = %s / %v, want frozen for evm_sweep_canonical_reorg",
				row.Status, row.ReasonCode)
		}
		return
	}
	if row.Status != "active" || row.ReasonCode != nil {
		t.Fatalf("account = %s / %v, want active with no reason", row.Status, row.ReasonCode)
	}
}

// sweepTransactionNet returns the project's net movement from this transaction's
// postings, following every reversal so the figure is the live balance effect.
func sweepTransactionNet(t *testing.T, db *gorm.DB, transactionID uuid.UUID) *big.Rat {
	t.Helper()
	var postings []models.ProjectAssetPosting
	if err := db.Raw(`
		SELECT posting.*
		  FROM project_asset_postings AS posting
		 WHERE posting.chain_effect_id IN (
		       SELECT effect.id
		         FROM chain_effects AS effect
		         JOIN chain_events AS event
		           ON event.id = effect.event_id
		          AND event.blockchain_id = effect.blockchain_id
		        WHERE event.chain_transaction_id = ?
		 )
		    OR posting.reverses_posting_id IS NOT NULL
		 ORDER BY posting.created_at, posting.id
	`, transactionID).Scan(&postings).Error; err != nil {
		t.Fatal(err)
	}
	roots := map[uuid.UUID]bool{}
	for _, posting := range postings {
		if posting.ChainEffectID != nil {
			roots[posting.ID] = true
		}
	}
	// Include reversal chains that descend from this transaction's roots.
	for changed := true; changed; {
		changed = false
		for _, posting := range postings {
			if posting.ReversesPostingID != nil && roots[*posting.ReversesPostingID] &&
				!roots[posting.ID] {
				roots[posting.ID] = true
				changed = true
			}
		}
	}
	net := big.NewRat(0, 1)
	for _, posting := range postings {
		if !roots[posting.ID] {
			continue
		}
		value := new(big.Rat)
		if _, ok := value.SetString(posting.Amount.String()); !ok {
			t.Fatalf("unparsable posting amount %q", posting.Amount.String())
		}
		if posting.Direction == models.ProjectAssetPostingDirectionDebit {
			net.Sub(net, value)
		} else {
			net.Add(net, value)
		}
	}
	return net
}

// TestEVMSweepReorgFencesSettledLegAndResolvesOnExactReappearance is the whole
// arc: a settled sweep is orphaned, its balance is fenced and its postings
// unwound, and the exact same transaction returning restores both the sweep
// state machine and the ledger without a human touching anything.
func TestEVMSweepReorgFencesSettledLegAndResolvesOnExactReappearance(t *testing.T) {
	fixture := settleSweepForReorg(t)
	// Postings carry decimal amounts, so the expectation is the atomic fee
	// scaled by the asset's decimals — the same conversion settlement uses.
	fee := new(big.Rat)
	if _, ok := fee.SetString(exactAtomic(t, sweepReorgFeeAtomic).String()); !ok {
		t.Fatal("unparsable expected fee")
	}
	wantSettledNet := new(big.Rat).Neg(fee)

	if got := sweepTransactionNet(t, fixture.db, fixture.transactionID); got.Cmp(wantSettledNet) != 0 {
		t.Fatalf("settled net = %s, want %s", got.RatString(), wantSettledNet.RatString())
	}

	reorgSweepTransaction(t, fixture)

	assertSweepExecutionStatus(t, fixture.db, fixture.executionID, "reorg_pending")
	assertSweepAccountFrozen(t, fixture.db, fixture.accountID, true)
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_canonical_reorg_cases
		 WHERE evm_sweep_leg_execution_id = ? AND status = 'open' AND generation = 1
	`, fixture.executionID); got != 1 {
		t.Fatalf("open reorg cases = %d, want 1", got)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_canonical_reorg_account_fences AS fence
		  JOIN evm_sweep_canonical_reorg_cases AS reorg ON reorg.id = fence.case_id
		 WHERE reorg.evm_sweep_leg_execution_id = ? AND fence.purpose = 'principal'
	`, fixture.executionID); got != 1 {
		t.Fatalf("principal fences = %d, want 1", got)
	}
	// The orphaned transaction must have no residual balance effect at all.
	if got := sweepTransactionNet(t, fixture.db, fixture.transactionID); got.Sign() != 0 {
		t.Fatalf("orphaned net = %s, want 0", got.RatString())
	}

	// Replaying the same rewind must be a no-op, not a second case.
	reorgSweepTransaction(t, fixture)
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_canonical_reorg_cases
		 WHERE evm_sweep_leg_execution_id = ?
	`, fixture.executionID); got != 1 {
		t.Fatalf("reorg cases after replay = %d, want 1", got)
	}

	reappearSweepTransaction(t, fixture)

	assertSweepExecutionStatus(t, fixture.db, fixture.executionID, "settled")
	assertSweepAccountFrozen(t, fixture.db, fixture.accountID, false)
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_canonical_reorg_cases
		 WHERE evm_sweep_leg_execution_id = ? AND status = 'resolved'
		   AND resolved_at IS NOT NULL AND reappeared_at IS NOT NULL
	`, fixture.executionID); got != 1 {
		t.Fatalf("resolved reorg cases = %d, want 1", got)
	}
	if got := sweepTransactionNet(t, fixture.db, fixture.transactionID); got.Cmp(wantSettledNet) != 0 {
		t.Fatalf("re-settled net = %s, want %s", got.RatString(), wantSettledNet.RatString())
	}
}

// TestEVMSweepReorgParksCaseThatNeverReappears proves the fence is not a silent
// trap: when the orphaned transaction never comes back, the case escalates to a
// human instead of holding the balance frozen forever with nothing raised.
func TestEVMSweepReorgParksCaseThatNeverReappears(t *testing.T) {
	fixture := settleSweepForReorg(t)
	reorgSweepTransaction(t, fixture)
	assertSweepExecutionStatus(t, fixture.db, fixture.executionID, "reorg_pending")

	// Escalation is scoped to the runtimes the caller operates, and this is
	// checked while the case is still OPEN — after it is parked a zero would be
	// returned for any network at all. Tron sweeps share this table, so an
	// unscoped pass lets an EVM worker park another family's case and signs the
	// audit trail with a worker that does not run that chain.
	foreign, err := evmsweep.ParkStaleReorgCases(
		context.Background(), fixture.db, "sweep-reorg-escalation",
		[]uuid.UUID{uuid.New()}, time.Microsecond, 10)
	if err != nil || foreign != 0 {
		t.Fatalf("escalation over an unwired network parked %d cases (err=%v), want 0",
			foreign, err)
	}
	assertSweepExecutionStatus(t, fixture.db, fixture.executionID, "reorg_pending")

	// The case's detected_at is immutable evidence, so the window is narrowed
	// instead of the case being aged — the guard that blocks the shortcut is the
	// same one that stops an operator from backdating a fence.
	parked, err := evmsweep.ParkStaleReorgCases(
		context.Background(), fixture.db, "sweep-reorg-escalation",
		[]uuid.UUID{fixture.blockchainID}, time.Microsecond, 10)
	if err != nil {
		t.Fatalf("park stale reorg cases: %v", err)
	}
	if parked != 1 {
		t.Fatalf("parked %d cases, want 1", parked)
	}

	assertSweepExecutionStatus(t, fixture.db, fixture.executionID, "operator_attention")
	// The money stays fenced — escalating raises the alarm, it does not release.
	assertSweepAccountFrozen(t, fixture.db, fixture.accountID, true)
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_canonical_reorg_cases
		 WHERE evm_sweep_leg_execution_id = ?
		   AND status = 'operator_attention'
		   AND attention_reason_code = 'reappearance_timed_out'
	`, fixture.executionID); got != 1 {
		t.Fatalf("parked reorg cases = %d, want 1", got)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM outbox_events
		 WHERE event_type = 'sweep.reorg_operator_attention' AND aggregate_id = ?
	`, fixture.executionID.String()); got != 1 {
		t.Fatal("escalation emitted no operator evidence")
	}

	// Escalation is idempotent and absorbing: a second pass finds nothing, and a
	// later confirmation cannot quietly un-park it.
	again, err := evmsweep.ParkStaleReorgCases(
		context.Background(), fixture.db, "sweep-reorg-escalation",
		[]uuid.UUID{fixture.blockchainID}, time.Microsecond, 10)
	if err != nil || again != 0 {
		t.Fatalf("second escalation pass = %d, %v", again, err)
	}
	reappearSweepTransaction(t, fixture)
	assertSweepExecutionStatus(t, fixture.db, fixture.executionID, "operator_attention")
	assertSweepAccountFrozen(t, fixture.db, fixture.accountID, true)
}

// TestEVMSweepReorgEmitsIntegratorEvidence proves an orphaned sweep is visible
// to the operator through the same durable outbox every other event uses.
func TestEVMSweepReorgEmitsIntegratorEvidence(t *testing.T) {
	fixture := settleSweepForReorg(t)
	reorgSweepTransaction(t, fixture)

	for _, eventType := range []string{"sweep.reorg_detected"} {
		if got := sweepScalar(t, fixture.db, `
			SELECT count(*) FROM outbox_events
			 WHERE event_type = ? AND aggregate_id = ?
		`, eventType, fixture.executionID.String()); got != 1 {
			t.Fatalf("%s events = %d, want 1", eventType, got)
		}
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM audit_events
		 WHERE action = 'sweep.canonical_reorg_detected' AND target_id = ?
	`, fixture.executionID.String()); got != 1 {
		t.Fatalf("reorg audit events = %d, want 1", got)
	}

	reappearSweepTransaction(t, fixture)
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM outbox_events
		 WHERE event_type = 'sweep.reorg_resolved' AND aggregate_id = ?
	`, fixture.executionID.String()); got != 1 {
		t.Fatal("resolution emitted no integrator evidence")
	}
}

// TestEVMSweepReorgCaseRequiresASettledLeg proves a case cannot be
// fabricated: it must cite a settled leg, that leg's own settlement link, and a
// transaction the chain actually reverted.
func TestEVMSweepReorgCaseRequiresASettledLeg(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	err := db.Exec(`
		INSERT INTO evm_sweep_canonical_reorg_cases (
			id, evm_sweep_leg_execution_id, project_id, blockchain_id,
			chain_asset_id, chain_transaction_id, signed_transaction_intent_id,
			transaction_link_id, fee_reservation_id, generation, tx_hash,
			source_address, destination_address, former_execution_status,
			former_transaction_state, former_inclusion_block_id,
			former_inclusion_position, former_inclusion_block_hash,
			detected_by, detected_at, created_at, updated_at
		) VALUES (
			gen_random_uuid(), ?, ?, ?, ?, ?, ?, ?, ?, 1,
			'0x' || repeat('a', 64),
			'0x' || repeat('1', 40), '0x' || repeat('2', 40),
			'settled', 'confirmed', ?, 1, 'block-hash',
			'reorg-test', now(), now(), now()
		)
	`, uuid.New(), outboundDefaultProjectID, uuid.New(), uuid.New(), uuid.New(),
		uuid.New(), uuid.New(), uuid.New(), uuid.New()).Error
	if err == nil {
		t.Fatal("a canonical reorg case with no settled leg was accepted")
	}
	// The BEFORE INSERT trigger validate_new_evm_sweep_canonical_reorg_case runs
	// before any FK is checked, and its first lookup is exactly this case: no
	// evm_sweep_leg_executions row matches the (fabricated) leg execution id, so
	// this must be the "requires a settled leg execution" refusal specifically --
	// not some other guard in the same trigger, and not an FK violation that
	// never reached application logic at all.
	if !strings.Contains(err.Error(), "EVM sweep canonical reorg case requires a settled leg execution") {
		t.Fatalf("insert was refused for the wrong reason: %v", err)
	}
}

// TestEVMSweepReorgAccountFenceRequiresAnUnresolvedCaseAndAFrozenAccount pins
// evm_sweep_canonical_reorg_account_fences_insert_guard (migration 8). A fence
// is what stops a reorged balance being spent; one that could cite a case that
// does not exist, or an account that is not frozen, would fence nothing.
func TestEVMSweepReorgAccountFenceRequiresAnUnresolvedCaseAndAFrozenAccount(t *testing.T) {
	fixture := settleSweepForReorg(t)
	reorgSweepTransaction(t, fixture)
	var reorgCase struct {
		ID           uuid.UUID `gorm:"column:id"`
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	}
	if err := fixture.db.Raw(`
		SELECT id, chain_asset_id FROM evm_sweep_canonical_reorg_cases
		 WHERE evm_sweep_leg_execution_id = ?`, fixture.executionID).Scan(&reorgCase).Error; err != nil ||
		reorgCase.ID == uuid.Nil {
		t.Fatalf("load the reorg case: id=%s err=%v", reorgCase.ID, err)
	}
	insertFence := func(caseID, accountID uuid.UUID) error {
		return fixture.db.Exec(`
			INSERT INTO evm_sweep_canonical_reorg_account_fences (
				case_id, project_asset_account_id, project_id, blockchain_id,
				chain_asset_id, purpose, created_at
			) VALUES (?, ?, ?, ?, ?, 'principal', clock_timestamp())`,
			caseID, accountID, outboundDefaultProjectID, fixture.blockchainID,
			reorgCase.ChainAssetID).Error
	}
	err := insertFence(uuid.New(), fixture.accountID)
	if postgresCode(err) != "23514" ||
		!strings.Contains(err.Error(), "EVM sweep reorg account fence requires an unresolved case") {
		t.Fatalf("fence for an unknown case error = %v, want 23514 naming the case rule", err)
	}
	err = insertFence(reorgCase.ID, uuid.New())
	if postgresCode(err) != "23514" ||
		!strings.Contains(err.Error(), "requires its matching fail-closed frozen account") {
		t.Fatalf("fence for an unfrozen account error = %v, want 23514 naming the frozen rule", err)
	}
}

// TestEVMSweepReorgCaseMustFenceItsPrincipalAccount pins the deferred
// evm_sweep_canonical_reorg_cases_fence_guard (migration 8): a case may not be
// committed without the fence that freezes the swept asset's account. The case
// is inserted by hand here because the runtime always writes both rows in one
// transaction, so nothing else can reach the refusal.
func TestEVMSweepReorgCaseMustFenceItsPrincipalAccount(t *testing.T) {
	fixture := settleSweepForReorg(t)
	var former struct {
		BlockID   uuid.UUID `gorm:"column:inclusion_block_id"`
		Position  int64     `gorm:"column:inclusion_position"`
		BlockHash string    `gorm:"column:inclusion_block_hash"`
	}
	if err := fixture.db.Raw(`
		SELECT inclusion_block_id, inclusion_position, inclusion_block_hash
		  FROM chain_transactions WHERE id = ?`, fixture.transactionID).Scan(&former).Error; err != nil ||
		former.BlockID == uuid.Nil {
		t.Fatalf("read the settled transaction's inclusion: %+v err=%v", former, err)
	}
	now := sweepReorgNow(t, fixture.db)
	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		// The same revert the confirmation worker writes, minus the case and
		// fence it would write alongside.
		if err := tx.Exec(`
			UPDATE chain_transactions
			   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
			       inclusion_block_hash = NULL, current_confirmation_count = 0,
			       remaining_confirmation_count = required_confirmation_count,
			       progress_percent = 0, required_position = NULL, processed_position = NULL,
			       confirmation_calculated_at = ?, scanner_stale = true, scanner_lag = NULL,
			       reverted_at = ?, updated_at = ?
			 WHERE id = ?`, now, now, now, fixture.transactionID).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO evm_sweep_canonical_reorg_cases (
				id, evm_sweep_leg_execution_id, project_id, blockchain_id, chain_asset_id,
				chain_transaction_id, signed_transaction_intent_id, transaction_link_id,
				fee_reservation_id, generation, tx_hash, source_address, destination_address,
				former_execution_status, former_transaction_state, former_inclusion_block_id,
				former_inclusion_position, former_inclusion_block_hash, detected_by,
				detected_at, created_at, updated_at
			)
			SELECT gen_random_uuid(), execution.id, execution.project_id,
			       execution.blockchain_id, execution.chain_asset_id,
			       link.chain_transaction_id, link.signed_transaction_intent_id, link.id,
			       execution.fee_reservation_id, 1, link.tx_hash,
			       execution.source_address, execution.destination_address,
			       'settled', 'confirmed', ?, ?, ?, 'fence-guard-test', ?, ?, ?
			  FROM evm_sweep_leg_executions AS execution
			  JOIN evm_sweep_transaction_links AS link
			    ON link.evm_sweep_leg_execution_id = execution.id
			 WHERE execution.id = ?`,
			former.BlockID, former.Position, former.BlockHash, now, now, now,
			fixture.executionID).Error; err != nil {
			return err
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	})
	if postgresCode(err) != "55000" ||
		!strings.Contains(err.Error(), "unresolved EVM sweep canonical reorg case must fence its principal account") {
		t.Fatalf("fence-less reorg case error = %v, want 55000 naming the fence rule", err)
	}
}
