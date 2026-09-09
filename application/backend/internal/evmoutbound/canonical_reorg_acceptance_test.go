package evmoutbound

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type canonicalReorgCaseRow struct {
	ID                       uuid.UUID  `gorm:"column:id"`
	WithdrawalID             uuid.UUID  `gorm:"column:withdrawal_id"`
	ProjectID                uuid.UUID  `gorm:"column:project_id"`
	BlockchainID             uuid.UUID  `gorm:"column:blockchain_id"`
	ChainAssetID             uuid.UUID  `gorm:"column:chain_asset_id"`
	ChainTransactionID       uuid.UUID  `gorm:"column:chain_transaction_id"`
	SignedTransactionIntent  uuid.UUID  `gorm:"column:signed_transaction_intent_id"`
	EVMNonceAllocationID     uuid.UUID  `gorm:"column:evm_nonce_allocation_id"`
	Generation               int64      `gorm:"column:generation"`
	Status                   string     `gorm:"column:status"`
	TxHash                   string     `gorm:"column:tx_hash"`
	FormerWithdrawalStatus   string     `gorm:"column:former_withdrawal_status"`
	FormerTransactionState   string     `gorm:"column:former_transaction_state"`
	FormerInclusionBlockID   *uuid.UUID `gorm:"column:former_inclusion_block_id"`
	FormerInclusionPosition  *int64     `gorm:"column:former_inclusion_position"`
	FormerInclusionBlockHash *string    `gorm:"column:former_inclusion_block_hash"`
	ReasonCode               string     `gorm:"column:reason_code"`
	AuditEventID             uuid.UUID  `gorm:"column:audit_event_id"`
}

type canonicalReorgPostingPair struct {
	OriginalID        uuid.UUID `gorm:"column:original_id"`
	OriginalAccountID uuid.UUID `gorm:"column:original_account_id"`
	OriginalDirection string    `gorm:"column:original_direction"`
	OriginalAmount    string    `gorm:"column:original_amount"`
	ReversalID        uuid.UUID `gorm:"column:reversal_id"`
	ReversalAccountID uuid.UUID `gorm:"column:reversal_account_id"`
	ReversalDirection string    `gorm:"column:reversal_direction"`
	ReversalAmount    string    `gorm:"column:reversal_amount"`
	ReversalRole      string    `gorm:"column:reversal_role"`
	ReversalSource    string    `gorm:"column:reversal_source"`
}

func TestReverseReorgTxPreSettlementRetainsActiveHoldsAndEmitsOutboundEvidence(t *testing.T) {
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateDetected, true, true, true, testSignerAddress,
	)
	linked, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "pre-reorg-settlement")
	if err != nil || !linked.Linked || linked.Settled || linked.Status != models.WithdrawalStatusConfirming {
		t.Fatalf("link pre-settlement withdrawal: result=%+v err=%v", linked, err)
	}

	reverseCanonicalOutbound(t, fixture, "pre-reorg-projector")

	caseRow := assertCanonicalReorgCase(
		t, fixture, models.WithdrawalStatusConfirming, models.ChainTransactionStateDetected,
	)
	assertCanonicalReorgOutbox(t, fixture, caseRow)
	assertCanonicalReorgReservationState(
		t, fixture, models.WithdrawalStatusConfirming,
		models.WithdrawalReservationStatusActive,
		models.WithdrawalReservationStatusActive,
		EVMNonceAllocationStatusBroadcast,
	)

	if got := canonicalReorgCount(t, fixture.broadcast.db, "project_asset_postings", "withdrawal_id = ? AND source_type IN ('withdrawal_settlement', 'reversal')", fixture.broadcast.prepared.WithdrawalID); got != 0 {
		t.Fatalf("pre-settlement reorg created terminal postings = %d, want 0", got)
	}
	if got := canonicalReorgCount(t, fixture.broadcast.db, "outbound_canonical_reorg_account_fences", "case_id = ?", caseRow.ID); got != 2 {
		t.Fatalf("pre-settlement durable account-purpose fences = %d, want 2", got)
	}
}

func TestReverseReorgTxSettledSuccessFreezesAndExactlyReversesOnce(t *testing.T) {
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress,
	)
	settled, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "success-reorg-settlement")
	if err != nil || !settled.Settled || settled.Status != models.WithdrawalStatusConfirmed {
		t.Fatalf("settle successful withdrawal: result=%+v err=%v", settled, err)
	}

	reverseCanonicalOutbound(t, fixture, "success-reorg-projector")
	projectCanonicalReorgConcurrently(t, fixture, 2)

	caseRow := assertCanonicalReorgCase(
		t, fixture, models.WithdrawalStatusConfirmed, models.ChainTransactionStateConfirmed,
	)
	assertCanonicalReorgOutbox(t, fixture, caseRow)
	assertCanonicalReorgReservationState(
		t, fixture, models.WithdrawalStatusConfirmed,
		models.WithdrawalReservationStatusConsumed,
		models.WithdrawalReservationStatusConsumed,
		EVMNonceAllocationStatusConfirmed,
	)
	assertCanonicalReorgAccountFences(t, fixture, caseRow.ID, 2)
	assertCanonicalReorgExactPostingPairs(t, fixture, caseRow.ID, 2)
	assertCanonicalReorgReplayCardinality(t, fixture, caseRow, 2)
}

func TestReverseReorgTxSettledFailureReversesFeeAndFencesPrincipal(t *testing.T) {
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateConfirmed, false, false, true, testSignerAddress,
	)
	settled, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "failed-reorg-settlement")
	if err != nil || !settled.Settled || settled.Status != models.WithdrawalStatusFailed {
		t.Fatalf("settle failed withdrawal: result=%+v err=%v", settled, err)
	}

	reverseCanonicalOutbound(t, fixture, "failed-reorg-projector")

	caseRow := assertCanonicalReorgCase(
		t, fixture, models.WithdrawalStatusFailed, models.ChainTransactionStateConfirmed,
	)
	assertCanonicalReorgOutbox(t, fixture, caseRow)
	assertCanonicalReorgReservationState(
		t, fixture, models.WithdrawalStatusFailed,
		models.WithdrawalReservationStatusReleased,
		models.WithdrawalReservationStatusConsumed,
		EVMNonceAllocationStatusConfirmed,
	)
	assertCanonicalReorgAccountFences(t, fixture, caseRow.ID, 2)
	assertCanonicalReorgExactPostingPairs(t, fixture, caseRow.ID, 1)

	var fencedPrincipal int64
	if err := fixture.broadcast.db.Raw(`
		SELECT COUNT(*)
		  FROM outbound_canonical_reorg_account_fences
		 WHERE case_id = ? AND purpose = 'principal'
	`, caseRow.ID).Scan(&fencedPrincipal).Error; err != nil {
		t.Fatal(err)
	}
	if fencedPrincipal != 1 {
		t.Fatalf("failed withdrawal principal fences = %d, want 1", fencedPrincipal)
	}
}

func TestReverseReorgTxNativeUsesOneFrozenAccountWithTwoPurposeFences(t *testing.T) {
	fixture := seedNativeCanonicalReorgFixture(t, true)
	settled, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "native-reorg-settlement")
	if err != nil || !settled.Settled || settled.Status != models.WithdrawalStatusConfirmed {
		t.Fatalf("settle native withdrawal: result=%+v err=%v", settled, err)
	}

	reverseCanonicalOutbound(t, fixture, "native-reorg-projector")

	caseRow := assertCanonicalReorgCase(
		t, fixture, models.WithdrawalStatusConfirmed, models.ChainTransactionStateConfirmed,
	)
	assertCanonicalReorgOutbox(t, fixture, caseRow)
	assertCanonicalReorgAccountFences(t, fixture, caseRow.ID, 1)
	assertCanonicalReorgExactPostingPairs(t, fixture, caseRow.ID, 2)

	var purposes, accounts int64
	if err := fixture.broadcast.db.Raw(`
		SELECT COUNT(*) AS purposes,
		       COUNT(DISTINCT project_asset_account_id) AS accounts
		  FROM outbound_canonical_reorg_account_fences
		 WHERE case_id = ?
	`, caseRow.ID).Row().Scan(&purposes, &accounts); err != nil {
		t.Fatal(err)
	}
	if purposes != 2 || accounts != 1 {
		t.Fatalf("native reorg fence purposes/accounts = %d/%d, want 2/1", purposes, accounts)
	}
}

func TestConfirmedOutboundReappearanceResolvesAndRepeatedReorgStartsNextGeneration(t *testing.T) {
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateDetected, true, true, true, testSignerAddress,
	)
	linked, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "reappearance-linker")
	if err != nil || !linked.Linked || linked.Status != models.WithdrawalStatusConfirming {
		t.Fatalf("link reappearance fixture withdrawal: result=%+v err=%v", linked, err)
	}
	checkpointID := seedCanonicalReorgCheckpoint(t, fixture)
	processor, err := confirmationworker.NewProcessor(fixture.broadcast.db, "reappearance-confirmations")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), fixture.transaction.BlockchainID, canonicalReorgStream); err != nil {
		t.Fatalf("confirm original outbound inclusion: %v", err)
	}
	settled, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "reappearance-settlement")
	if err != nil || !settled.Settled || settled.Status != models.WithdrawalStatusConfirmed {
		t.Fatalf("settle original outbound inclusion: result=%+v err=%v", settled, err)
	}

	reverseCanonicalOutbound(t, fixture, "reappearance-first-reorg")
	firstCase := assertCanonicalReorgCase(
		t, fixture, models.WithdrawalStatusConfirmed, models.ChainTransactionStateConfirmed,
	)
	assertCanonicalReorgOutbox(t, fixture, firstCase)

	newPosition := fixture.block.Position + 1
	newHash := "0x" + strings.Repeat("e", 64)
	newBlock := reincludeCanonicalOutbound(t, fixture, checkpointID, newPosition, newHash)
	if err := processor.ProcessNext(t.Context(), fixture.transaction.BlockchainID, canonicalReorgStream); err != nil {
		t.Fatalf("confirm identical outbound re-inclusion: %v", err)
	}
	assertResolvedCanonicalReorg(t, fixture, firstCase, newBlock)
	if err := processor.ProcessNext(t.Context(), fixture.transaction.BlockchainID, canonicalReorgStream); !errors.Is(err, confirmationworker.ErrNoTransaction) {
		t.Fatalf("resolved re-inclusion replay = %v, want ErrNoTransaction", err)
	}
	assertResolvedCanonicalReorg(t, fixture, firstCase, newBlock)

	reverseCanonicalOutbound(t, fixture, "reappearance-second-reorg")
	projectCanonicalReorg(t, fixture, "reappearance-second-replay")
	assertRepeatedCanonicalReorg(t, fixture, firstCase, newBlock)

	secondCase := loadCanonicalReorgCaseGeneration(t, fixture, 2)
	reincludeCanonicalOutboundAtExistingBlock(t, fixture, checkpointID, newBlock)
	if err := processor.ProcessNext(t.Context(), fixture.transaction.BlockchainID, canonicalReorgStream); err != nil {
		t.Fatalf("confirm repeated-hash outbound re-inclusion: %v", err)
	}
	assertResolvedCanonicalReorg(t, fixture, secondCase, newBlock)

	reverseCanonicalOutbound(t, fixture, "reappearance-third-same-block-reorg")
	thirdCase := loadCanonicalReorgCaseGeneration(t, fixture, 3)
	if thirdCase.FormerInclusionBlockHash == nil || newBlock.BlockHash == nil ||
		*thirdCase.FormerInclusionBlockHash != *newBlock.BlockHash ||
		secondCase.FormerInclusionBlockHash == nil ||
		*thirdCase.FormerInclusionBlockHash != *secondCase.FormerInclusionBlockHash {
		t.Fatalf("same-block repeated reorg cases = second %#v third %#v", secondCase, thirdCase)
	}
	assertCanonicalReorgOutbox(t, fixture, thirdCase)
	if got := canonicalReorgCount(
		t, fixture.broadcast.db, "outbox_events",
		"project_id = ? AND aggregate_id = ? AND event_type = 'transaction.reverted'",
		testProjectID, fixture.transaction.ID.String(),
	); got != 3 {
		t.Fatalf("same-block canonical transaction reverted generations = %d, want 3", got)
	}
}

const canonicalReorgStream = "live:evm:canonical:v1"

func seedCanonicalReorgCheckpoint(t *testing.T, fixture canonicalSettlementFixture) uuid.UUID {
	t.Helper()
	if fixture.block.BlockHash == nil {
		t.Fatal("canonical reorg fixture block has no hash")
	}
	now := databaseTime(t, fixture.broadcast.db)
	position, lag := fixture.block.Position, int64(0)
	var checkpoint models.ChainSyncCheckpoint
	result := fixture.broadcast.db.Where(
		"blockchain_id = ? AND stream = ?", fixture.transaction.BlockchainID, canonicalReorgStream,
	).First(&checkpoint)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		checkpoint = models.ChainSyncCheckpoint{
			ID: uuid.New(), BlockchainID: fixture.transaction.BlockchainID, Stream: canonicalReorgStream,
			NextPosition: position + 1, LastBlockID: &fixture.block.ID, LastBlockHash: fixture.block.BlockHash,
			AllowlistRevision: 1, Version: 1,
			ObservedPosition: &position, ObservedHash: fixture.block.BlockHash,
			NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
			ScannerStale: false, ScannerLag: &lag, CreatedAt: now, UpdatedAt: now,
		}
		createModel(t, fixture.broadcast.db, &checkpoint)
		return checkpoint.ID
	} else if result.Error != nil {
		t.Fatalf("load canonical reorg checkpoint: %v", result.Error)
	}
	result = fixture.broadcast.db.Model(&models.ChainSyncCheckpoint{}).Where("id = ?", checkpoint.ID).Updates(map[string]any{
		"next_position": position + 1, "last_block_id": fixture.block.ID,
		"last_block_hash": *fixture.block.BlockHash, "allowlist_revision": int64(1),
		"version":           gorm.Expr("GREATEST(version, 1)"),
		"observed_position": position, "observed_hash": *fixture.block.BlockHash,
		"node_heads_observed_at": now, "last_successful_scan_at": now,
		"scanner_stale": false, "scanner_lag": lag,
		"halted_at": nil, "halt_reason": nil, "last_error": nil, "updated_at": now,
	})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("refresh canonical reorg checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	return checkpoint.ID
}

func reincludeCanonicalOutbound(
	t *testing.T,
	fixture canonicalSettlementFixture,
	checkpointID uuid.UUID,
	position int64,
	blockHash string,
) models.ChainBlock {
	t.Helper()
	if fixture.block.BlockHash == nil {
		t.Fatal("canonical reorg fixture block has no hash")
	}
	now := databaseTime(t, fixture.broadcast.db)
	parentHash := *fixture.block.BlockHash
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: fixture.transaction.BlockchainID,
		Position: position, BlockHash: &blockHash, ParentHash: &parentHash,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityProvisional,
		Metadata:  datatypes.JSON([]byte(`{"reappearance_test":true}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, fixture.broadcast.db, &block)
	if err := fixture.broadcast.db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&models.ChainTransaction{}).
			Where("id = ? AND state = 'reverted'", fixture.transaction.ID).
			Updates(map[string]any{
				"inclusion_block_id": block.ID, "inclusion_position": position,
				"inclusion_block_hash": blockHash, "state": models.ChainTransactionStateDetected,
				"current_confirmation_count":   int64(0),
				"remaining_confirmation_count": fixture.transaction.RequiredConfirmationCount,
				"progress_percent":             int16(0), "required_position": position,
				"processed_position": nil, "confirmation_calculated_at": now,
				"scanner_stale": true, "scanner_lag": nil,
				"confirmed_at": nil, "reverted_at": nil, "updated_at": now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("resurrect identical outbound transaction: rows=%d", result.RowsAffected)
		}
		events := tx.Model(&models.ChainEvent{}).
			Where("chain_transaction_id = ? AND status = 'orphaned'", fixture.transaction.ID).
			Updates(map[string]any{
				"block_id": block.ID, "block_position": position, "block_hash": blockHash,
				"status":   models.ChainEventStatusObserved,
				"finality": models.ChainFinalityProvisional, "updated_at": now,
			})
		if events.Error != nil {
			return events.Error
		}
		if events.RowsAffected != 2 {
			return fmt.Errorf("resurrect identical outbound events: rows=%d", events.RowsAffected)
		}
		lag := int64(0)
		checkpoint := tx.Model(&models.ChainSyncCheckpoint{}).
			Where("id = ? AND blockchain_id = ?", checkpointID, fixture.transaction.BlockchainID).
			Updates(map[string]any{
				"next_position": position + 1, "last_block_id": block.ID, "last_block_hash": blockHash,
				"observed_position": position, "observed_hash": blockHash,
				"node_heads_observed_at": now, "last_successful_scan_at": now,
				"scanner_stale": false, "scanner_lag": lag,
				"version": gorm.Expr("version + 1"), "updated_at": now,
			})
		if checkpoint.Error != nil {
			return checkpoint.Error
		}
		if checkpoint.RowsAffected != 1 {
			return fmt.Errorf("advance reappearance confirmation checkpoint: rows=%d", checkpoint.RowsAffected)
		}
		return nil
	}); err != nil {
		t.Fatalf("reinclude identical canonical outbound transaction: %v", err)
	}
	return block
}

func reincludeCanonicalOutboundAtExistingBlock(
	t *testing.T,
	fixture canonicalSettlementFixture,
	checkpointID uuid.UUID,
	block models.ChainBlock,
) {
	t.Helper()
	if block.BlockHash == nil {
		t.Fatal("existing reappearance block has no hash")
	}
	now := databaseTime(t, fixture.broadcast.db)
	if err := fixture.broadcast.db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&models.ChainTransaction{}).
			Where("id = ? AND state = 'reverted'", fixture.transaction.ID).
			Updates(map[string]any{
				"inclusion_block_id": block.ID, "inclusion_position": block.Position,
				"inclusion_block_hash": *block.BlockHash, "state": models.ChainTransactionStateDetected,
				"current_confirmation_count":   int64(0),
				"remaining_confirmation_count": fixture.transaction.RequiredConfirmationCount,
				"progress_percent":             int16(0), "required_position": block.Position,
				"processed_position": nil, "confirmation_calculated_at": now,
				"scanner_stale": true, "scanner_lag": nil,
				"confirmed_at": nil, "reverted_at": nil, "updated_at": now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("resurrect outbound transaction at existing block: rows=%d", result.RowsAffected)
		}
		events := tx.Model(&models.ChainEvent{}).
			Where("chain_transaction_id = ? AND status = 'orphaned'", fixture.transaction.ID).
			Updates(map[string]any{
				"block_id": block.ID, "block_position": block.Position, "block_hash": *block.BlockHash,
				"status":   models.ChainEventStatusObserved,
				"finality": models.ChainFinalityProvisional, "updated_at": now,
			})
		if events.Error != nil {
			return events.Error
		}
		if events.RowsAffected != 2 {
			return fmt.Errorf("resurrect outbound events at existing block: rows=%d", events.RowsAffected)
		}
		lag := int64(0)
		checkpoint := tx.Model(&models.ChainSyncCheckpoint{}).
			Where("id = ? AND blockchain_id = ?", checkpointID, fixture.transaction.BlockchainID).
			Updates(map[string]any{
				"next_position": block.Position + 1, "last_block_id": block.ID,
				"last_block_hash": *block.BlockHash, "observed_position": block.Position,
				"observed_hash": *block.BlockHash, "node_heads_observed_at": now,
				"last_successful_scan_at": now, "scanner_stale": false, "scanner_lag": lag,
				"version": gorm.Expr("version + 1"), "updated_at": now,
			})
		if checkpoint.Error != nil {
			return checkpoint.Error
		}
		if checkpoint.RowsAffected != 1 {
			return fmt.Errorf("restore existing reappearance confirmation checkpoint: rows=%d", checkpoint.RowsAffected)
		}
		return nil
	}); err != nil {
		t.Fatalf("reinclude identical outbound transaction at existing block: %v", err)
	}
}

func loadCanonicalReorgCaseGeneration(
	t *testing.T,
	fixture canonicalSettlementFixture,
	generation int64,
) canonicalReorgCaseRow {
	t.Helper()
	var row canonicalReorgCaseRow
	if err := fixture.broadcast.db.Raw(`
		SELECT id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
		       chain_transaction_id, signed_transaction_intent_id,
		       evm_nonce_allocation_id, generation, status, tx_hash,
		       former_withdrawal_status, former_transaction_state,
		       former_inclusion_block_id, former_inclusion_position,
		       former_inclusion_block_hash, reason_code, audit_event_id
		  FROM outbound_canonical_reorg_cases
		 WHERE withdrawal_id = ? AND generation = ?
	`, fixture.broadcast.prepared.WithdrawalID, generation).Scan(&row).Error; err != nil {
		t.Fatalf("load outbound canonical reorg generation %d: %v", generation, err)
	}
	if row.ID == uuid.Nil || row.Generation != generation {
		t.Fatalf("outbound canonical reorg generation %d = %#v", generation, row)
	}
	return row
}

func assertResolvedCanonicalReorg(
	t *testing.T,
	fixture canonicalSettlementFixture,
	caseRow canonicalReorgCaseRow,
	newBlock models.ChainBlock,
) {
	t.Helper()
	var resolved models.OutboundCanonicalReorgCase
	if err := fixture.broadcast.db.First(&resolved, "id = ?", caseRow.ID).Error; err != nil {
		t.Fatal(err)
	}
	if resolved.Status != models.OutboundCanonicalReorgStatusResolved || resolved.ReappearedAt == nil ||
		resolved.ResolvedAt == nil || resolved.OperatorAttentionAt != nil {
		t.Fatalf("resolved outbound canonical reorg case = %#v", resolved)
	}
	assertCanonicalReorgReservationState(
		t, fixture, models.WithdrawalStatusConfirmed,
		models.WithdrawalReservationStatusConsumed,
		models.WithdrawalReservationStatusConsumed,
		EVMNonceAllocationStatusConfirmed,
	)

	var activeAccounts int64
	if err := fixture.broadcast.db.Raw(`
		SELECT COUNT(DISTINCT account.id)
		  FROM outbound_canonical_reorg_account_fences AS fence
		  JOIN project_asset_accounts AS account ON account.id = fence.project_asset_account_id
		 WHERE fence.case_id = ?
		   AND account.status = 'active'
		   AND account.status_reason_code IS NULL
	`, caseRow.ID).Scan(&activeAccounts).Error; err != nil {
		t.Fatal(err)
	}
	if activeAccounts != 2 {
		t.Fatalf("resolved canonical reorg active accounts = %d, want 2", activeAccounts)
	}

	type postingChain struct {
		OrphanDirection  string    `gorm:"column:orphan_direction"`
		RedebitDirection string    `gorm:"column:redebit_direction"`
		OrphanAmount     string    `gorm:"column:orphan_amount"`
		RedebitAmount    string    `gorm:"column:redebit_amount"`
		OrphanAccountID  uuid.UUID `gorm:"column:orphan_account_id"`
		RedebitAccountID uuid.UUID `gorm:"column:redebit_account_id"`
	}
	var chains []postingChain
	if err := fixture.broadcast.db.Raw(`
		SELECT orphan.direction AS orphan_direction,
		       redebit.direction AS redebit_direction,
		       orphan.amount::text AS orphan_amount,
		       redebit.amount::text AS redebit_amount,
		       orphan.project_asset_account_id AS orphan_account_id,
		       redebit.project_asset_account_id AS redebit_account_id
		  FROM outbound_canonical_reorg_posting_links AS orphan_link
		  JOIN project_asset_postings AS orphan
		    ON orphan_link.case_id = ? AND orphan_link.posting_id = orphan.id
		   AND orphan_link.role = 'orphan_reversal'
		  JOIN project_asset_postings AS redebit ON redebit.reverses_posting_id = orphan.id
		  JOIN outbound_canonical_reorg_posting_links AS redebit_link
		    ON redebit_link.case_id = orphan_link.case_id AND redebit_link.posting_id = redebit.id
		   AND redebit_link.role = 'reappearance_redebit'
		 ORDER BY orphan.role, orphan.id
	`, caseRow.ID).Scan(&chains).Error; err != nil {
		t.Fatal(err)
	}
	if len(chains) != 2 {
		t.Fatalf("resolved canonical reorg posting chains = %d, want 2", len(chains))
	}
	for _, chain := range chains {
		if chain.OrphanDirection != "credit" || chain.RedebitDirection != "debit" ||
			chain.OrphanAmount != chain.RedebitAmount ||
			chain.OrphanAccountID != chain.RedebitAccountID {
			t.Fatalf("inexact resolved canonical reorg posting chain = %#v", chain)
		}
	}

	if newBlock.BlockHash == nil {
		t.Fatal("reappearance block has no hash")
	}
	oldConfirmedKey := fmt.Sprintf(
		"chain-transaction:%s:confirmed:%s:canonicality-generation:1:%s",
		fixture.transaction.ID, *fixture.block.BlockHash, testProjectID,
	)
	newConfirmedKey := fmt.Sprintf(
		"chain-transaction:%s:confirmed:%s:canonicality-generation:%d:%s",
		fixture.transaction.ID, *newBlock.BlockHash, 2*caseRow.Generation+1, testProjectID,
	)
	reconfirmedKey := fmt.Sprintf(
		"withdrawal:%s:reconfirmed:%d:%s",
		fixture.broadcast.prepared.WithdrawalID, caseRow.Generation, *newBlock.BlockHash,
	)
	for eventType, key := range map[string]string{
		"original transaction.confirmed":   oldConfirmedKey,
		"reincluded transaction.confirmed": newConfirmedKey,
		"withdrawal.reconfirmed":           reconfirmedKey,
	} {
		queryType := "transaction.confirmed"
		if eventType == "withdrawal.reconfirmed" {
			queryType = eventType
		}
		if got := canonicalReorgCount(
			t, fixture.broadcast.db, "outbox_events",
			"project_id = ? AND event_type = ? AND deduplication_key = ?",
			testProjectID, queryType, key,
		); got != 1 {
			t.Fatalf("%s exact outbox rows = %d, want 1 (key %q)", eventType, got, key)
		}
	}
	assertCanonicalityOutboxPayload(
		t, fixture.broadcast.db, newConfirmedKey,
		2*caseRow.Generation+1, caseRow.Generation, "inclusion_block_hash", *newBlock.BlockHash,
	)
	if got := canonicalReorgCount(
		t, fixture.broadcast.db, "outbox_events",
		"project_id = ? AND aggregate_id = ? AND event_type = 'transaction.confirmed'",
		testProjectID, fixture.transaction.ID.String(),
	); got != caseRow.Generation+1 {
		t.Fatalf("canonical transaction confirmed generations = %d, want %d", got, caseRow.Generation+1)
	}
	if got := canonicalReorgCount(
		t, fixture.broadcast.db, "audit_events",
		"project_id = ? AND action = 'withdrawal.canonical_reorg_resolved' AND target_id = ?",
		testProjectID, fixture.broadcast.prepared.WithdrawalID.String(),
	); got != caseRow.Generation {
		t.Fatalf("canonical reappearance resolution audits = %d, want %d", got, caseRow.Generation)
	}
}

func assertRepeatedCanonicalReorg(
	t *testing.T,
	fixture canonicalSettlementFixture,
	firstCase canonicalReorgCaseRow,
	newBlock models.ChainBlock,
) {
	t.Helper()
	var cases []models.OutboundCanonicalReorgCase
	if err := fixture.broadcast.db.Where("withdrawal_id = ?", fixture.broadcast.prepared.WithdrawalID).
		Order("generation").Find(&cases).Error; err != nil {
		t.Fatal(err)
	}
	if len(cases) != 2 || cases[0].ID != firstCase.ID ||
		cases[0].Status != models.OutboundCanonicalReorgStatusResolved ||
		cases[1].Generation != 2 || cases[1].Status != models.OutboundCanonicalReorgStatusOpen ||
		newBlock.BlockHash == nil || cases[1].FormerInclusionBlockID != newBlock.ID ||
		cases[1].FormerInclusionPosition != newBlock.Position ||
		cases[1].FormerInclusionBlockHash != *newBlock.BlockHash {
		t.Fatalf("repeated outbound canonical reorg cases = %#v", cases)
	}
	second := cases[1]
	assertCanonicalReorgAccountFences(t, fixture, second.ID, 2)
	if got := canonicalReorgCount(
		t, fixture.broadcast.db, "outbound_canonical_reorg_posting_links",
		"case_id = ? AND role = 'orphan_reversal'", second.ID,
	); got != 2 {
		t.Fatalf("second-generation orphan reversals = %d, want 2", got)
	}
	if got := canonicalReorgCount(
		t, fixture.broadcast.db, "outbound_canonical_reorg_posting_links",
		"case_id = ? AND role = 'reappearance_redebit'", firstCase.ID,
	); got != 2 {
		t.Fatalf("first-generation reappearance re-debits = %d, want 2", got)
	}
	transactionKey := fmt.Sprintf(
		"chain-transaction:%s:reverted:%s:canonicality-generation:%d:%s",
		fixture.transaction.ID, *newBlock.BlockHash, 2*second.Generation, testProjectID,
	)
	withdrawalKey := fmt.Sprintf(
		"withdrawal:%s:reorg_detected:2:%s",
		fixture.broadcast.prepared.WithdrawalID, *newBlock.BlockHash,
	)
	for eventType, key := range map[string]string{
		"transaction.reverted": transactionKey, "withdrawal.reorg_detected": withdrawalKey,
	} {
		if got := canonicalReorgCount(
			t, fixture.broadcast.db, "outbox_events",
			"project_id = ? AND event_type = ? AND deduplication_key = ?",
			testProjectID, eventType, key,
		); got != 1 {
			t.Fatalf("second-generation %s rows = %d, want 1", eventType, got)
		}
	}
	assertCanonicalReorgReservationState(
		t, fixture, models.WithdrawalStatusConfirmed,
		models.WithdrawalReservationStatusConsumed,
		models.WithdrawalReservationStatusConsumed,
		EVMNonceAllocationStatusConfirmed,
	)
}

func reverseCanonicalOutbound(t *testing.T, fixture canonicalSettlementFixture, workerID string) {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(fixture.broadcast.db, workerID)
	if err != nil {
		t.Fatal(err)
	}
	now := databaseTime(t, fixture.broadcast.db)
	if err := fixture.broadcast.db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&models.ChainTransaction{}).
			Where("id = ? AND state <> 'reverted'", fixture.transaction.ID).
			Updates(map[string]any{
				"state":              models.ChainTransactionStateReverted,
				"inclusion_block_id": nil, "inclusion_position": nil, "inclusion_block_hash": nil,
				"current_confirmation_count":   int64(0),
				"remaining_confirmation_count": fixture.transaction.RequiredConfirmationCount,
				"progress_percent":             int16(0), "required_position": nil, "processed_position": nil,
				"confirmation_calculated_at": now, "scanner_stale": true, "scanner_lag": nil,
				"reverted_at": now, "updated_at": now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("mark canonical outbound transaction reverted: rows=%d", result.RowsAffected)
		}
		if err := processor.ReverseReorgTx(t.Context(), tx, fixture.transaction.ID, now); err != nil {
			return err
		}
		return tx.Model(&models.ChainEvent{}).
			Where("chain_transaction_id = ?", fixture.transaction.ID).
			Updates(map[string]any{
				"status":     models.ChainEventStatusOrphaned,
				"finality":   models.ChainFinalityProvisional,
				"updated_at": now,
			}).Error
	}); err != nil {
		t.Fatalf("atomically project canonical outbound reorg: %v", err)
	}
}

func projectCanonicalReorg(t *testing.T, fixture canonicalSettlementFixture, workerID string) {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(fixture.broadcast.db, workerID)
	if err != nil {
		t.Fatal(err)
	}
	now := databaseTime(t, fixture.broadcast.db)
	if err := fixture.broadcast.db.Transaction(func(tx *gorm.DB) error {
		return processor.ReverseReorgTx(t.Context(), tx, fixture.transaction.ID, now)
	}); err != nil {
		t.Fatalf("project canonical outbound reorg: %v", err)
	}
}

func projectCanonicalReorgConcurrently(t *testing.T, fixture canonicalSettlementFixture, replicas int) {
	t.Helper()
	errs := make(chan error, replicas)
	var workers sync.WaitGroup
	for replica := range replicas {
		workers.Add(1)
		go func() {
			defer workers.Done()
			processor, err := confirmationworker.NewProcessor(
				fixture.broadcast.db, fmt.Sprintf("reorg-replay-%d", replica),
			)
			if err == nil {
				now := time.Now().UTC()
				err = fixture.broadcast.db.Transaction(func(tx *gorm.DB) error {
					return processor.ReverseReorgTx(t.Context(), tx, fixture.transaction.ID, now)
				})
			}
			errs <- err
		}()
	}
	workers.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent canonical reorg replay: %v", err)
		}
	}
}

func assertCanonicalReorgCase(
	t *testing.T,
	fixture canonicalSettlementFixture,
	formerWithdrawal models.WithdrawalStatus,
	formerTransaction models.ChainTransactionState,
) canonicalReorgCaseRow {
	t.Helper()
	var rows []canonicalReorgCaseRow
	if err := fixture.broadcast.db.Raw(`
		SELECT id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
		       chain_transaction_id, signed_transaction_intent_id,
		       evm_nonce_allocation_id, generation, status, tx_hash,
		       former_withdrawal_status, former_transaction_state,
		       former_inclusion_block_id, former_inclusion_position,
		       former_inclusion_block_hash, reason_code, audit_event_id
		  FROM outbound_canonical_reorg_cases
		 WHERE withdrawal_id = ?
		 ORDER BY generation
	`, fixture.broadcast.prepared.WithdrawalID).Scan(&rows).Error; err != nil {
		t.Fatalf("load outbound canonical reorg cases: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("outbound canonical reorg cases = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.ID == uuid.Nil || row.WithdrawalID != fixture.broadcast.prepared.WithdrawalID ||
		row.ProjectID != testProjectID || row.BlockchainID != fixture.transaction.BlockchainID ||
		row.ChainTransactionID != fixture.transaction.ID ||
		row.SignedTransactionIntent != fixture.broadcast.prepared.SignedTransactionIntentID ||
		row.EVMNonceAllocationID != fixture.broadcast.prepared.NonceAllocationID ||
		row.Generation != int64(fixture.broadcast.lease.AttemptCount) || row.Status != "open" ||
		row.TxHash != fixture.transaction.TxHash || row.FormerWithdrawalStatus != string(formerWithdrawal) ||
		row.FormerTransactionState != string(formerTransaction) ||
		row.FormerInclusionBlockID == nil || *row.FormerInclusionBlockID != fixture.block.ID ||
		row.FormerInclusionPosition == nil || *row.FormerInclusionPosition != fixture.block.Position ||
		row.FormerInclusionBlockHash == nil || fixture.block.BlockHash == nil ||
		*row.FormerInclusionBlockHash != strings.ToLower(*fixture.block.BlockHash) ||
		row.ReasonCode != "canonical_chain_reorg" || row.AuditEventID == uuid.Nil {
		t.Fatalf("outbound canonical reorg case = %#v", row)
	}
	if got := canonicalReorgCount(t, fixture.broadcast.db, "audit_events", "id = ?", row.AuditEventID); got != 1 {
		t.Fatalf("canonical reorg audit rows = %d, want 1", got)
	}
	return row
}

func assertCanonicalReorgOutbox(t *testing.T, fixture canonicalSettlementFixture, caseRow canonicalReorgCaseRow) {
	t.Helper()
	var transaction models.ChainTransaction
	if err := fixture.broadcast.db.Select("canonicality_generation").
		First(&transaction, "id = ?", fixture.transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.CanonicalityGeneration <= 0 {
		t.Fatalf("reverted transaction canonicality generation = %d", transaction.CanonicalityGeneration)
	}
	transactionKey := fmt.Sprintf(
		"chain-transaction:%s:reverted:%s:canonicality-generation:%d:%s",
		fixture.transaction.ID, *caseRow.FormerInclusionBlockHash,
		transaction.CanonicalityGeneration, testProjectID,
	)
	withdrawalKey := fmt.Sprintf(
		"withdrawal:%s:reorg_detected:%d:%s",
		fixture.broadcast.prepared.WithdrawalID, caseRow.Generation, *caseRow.FormerInclusionBlockHash,
	)
	for eventType, key := range map[string]string{
		"transaction.reverted":      transactionKey,
		"withdrawal.reorg_detected": withdrawalKey,
	} {
		if got := canonicalReorgCount(
			t, fixture.broadcast.db, "outbox_events",
			"project_id = ? AND event_type = ? AND deduplication_key = ?",
			testProjectID, eventType, key,
		); got != 1 {
			t.Fatalf("%s exact outbox rows = %d, want 1 (key %q)", eventType, got, key)
		}
	}
	assertCanonicalityOutboxPayload(
		t, fixture.broadcast.db, transactionKey,
		transaction.CanonicalityGeneration, caseRow.Generation,
		"former_inclusion_block_hash", *caseRow.FormerInclusionBlockHash,
	)
}

func assertCanonicalityOutboxPayload(
	t *testing.T,
	db *gorm.DB,
	key string,
	canonicalityGeneration, reorgGeneration int64,
	coordinateField, coordinate string,
) {
	t.Helper()
	var payload struct {
		CanonicalityGeneration string `gorm:"column:canonicality_generation"`
		ReorgGeneration        string `gorm:"column:reorg_generation"`
		Coordinate             string `gorm:"column:coordinate"`
	}
	result := db.Raw(`
		SELECT payload->>'canonicality_generation' AS canonicality_generation,
		       payload->>'reorg_generation' AS reorg_generation,
		       payload->>? AS coordinate
		  FROM outbox_events
		 WHERE project_id = ? AND deduplication_key = ?
	`, coordinateField, testProjectID, key).Scan(&payload)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("load canonicality outbox payload %q: rows=%d err=%v", key, result.RowsAffected, result.Error)
	}
	if payload.CanonicalityGeneration != fmt.Sprintf("%d", canonicalityGeneration) ||
		payload.ReorgGeneration != fmt.Sprintf("%d", reorgGeneration) || payload.Coordinate != coordinate {
		t.Fatalf("canonicality outbox payload %q = %#v", key, payload)
	}
}

func assertCanonicalReorgReservationState(
	t *testing.T,
	fixture canonicalSettlementFixture,
	withdrawalStatus models.WithdrawalStatus,
	principalStatus, feeStatus models.WithdrawalReservationStatus,
	nonceStatus EVMNonceAllocationStatus,
) {
	t.Helper()
	var withdrawal models.Withdrawal
	if err := fixture.broadcast.db.First(&withdrawal, "id = ?", fixture.broadcast.prepared.WithdrawalID).Error; err != nil {
		t.Fatal(err)
	}
	if withdrawal.Status != withdrawalStatus || withdrawal.ChainTransactionID == nil ||
		*withdrawal.ChainTransactionID != fixture.transaction.ID {
		t.Fatalf("reorg changed durable withdrawal terminal/link state: %#v", withdrawal)
	}
	var reservations []WithdrawalReservation
	if err := fixture.broadcast.db.Where("withdrawal_id = ?", withdrawal.ID).Order("purpose").Find(&reservations).Error; err != nil {
		t.Fatal(err)
	}
	if len(reservations) != 2 {
		t.Fatalf("reorg reservations = %d, want 2", len(reservations))
	}
	statusByPurpose := make(map[models.WithdrawalReservationPurpose]models.WithdrawalReservationStatus)
	for _, reservation := range reservations {
		statusByPurpose[reservation.Purpose] = reservation.Status
	}
	if statusByPurpose[models.WithdrawalReservationPurposePrincipal] != principalStatus ||
		statusByPurpose[models.WithdrawalReservationPurposeNetworkFee] != feeStatus {
		t.Fatalf("reorg reservation states = %#v, want principal=%s fee=%s", statusByPurpose, principalStatus, feeStatus)
	}
	var allocation EVMNonceAllocation
	if err := fixture.broadcast.db.First(&allocation, "id = ?", fixture.broadcast.prepared.NonceAllocationID).Error; err != nil {
		t.Fatal(err)
	}
	if allocation.Status != nonceStatus {
		t.Fatalf("reorg nonce allocation status = %s, want %s", allocation.Status, nonceStatus)
	}
}

func assertCanonicalReorgAccountFences(
	t *testing.T,
	fixture canonicalSettlementFixture,
	caseID uuid.UUID,
	wantAccounts int64,
) {
	t.Helper()
	var rows struct {
		Purposes       int64 `gorm:"column:purposes"`
		Accounts       int64 `gorm:"column:accounts"`
		FrozenAccounts int64 `gorm:"column:frozen_accounts"`
	}
	if err := fixture.broadcast.db.Raw(`
		SELECT COUNT(*) AS purposes,
		       COUNT(DISTINCT fence.project_asset_account_id) AS accounts,
		       COUNT(DISTINCT account.id) FILTER (
		         WHERE account.status = 'frozen'
		           AND account.status_reason_code = 'outbound_canonical_reorg'
		       ) AS frozen_accounts
		  FROM outbound_canonical_reorg_account_fences AS fence
		  JOIN project_asset_accounts AS account
		    ON account.id = fence.project_asset_account_id
		   AND account.project_id = fence.project_id
		   AND account.blockchain_id = fence.blockchain_id
		   AND account.chain_asset_id = fence.chain_asset_id
		 WHERE fence.case_id = ?
	`, caseID).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows.Purposes != 2 || rows.Accounts != wantAccounts || rows.FrozenAccounts != wantAccounts {
		t.Fatalf(
			"canonical reorg purpose/account/frozen fences = %d/%d/%d, want 2/%d/%d",
			rows.Purposes, rows.Accounts, rows.FrozenAccounts, wantAccounts, wantAccounts,
		)
	}
}

func assertCanonicalReorgExactPostingPairs(
	t *testing.T,
	fixture canonicalSettlementFixture,
	caseID uuid.UUID,
	want int,
) {
	t.Helper()
	var pairs []canonicalReorgPostingPair
	if err := fixture.broadcast.db.Raw(`
		SELECT original.id AS original_id,
		       original.project_asset_account_id AS original_account_id,
		       original.direction AS original_direction,
		       original.amount::text AS original_amount,
		       reversal.id AS reversal_id,
		       reversal.project_asset_account_id AS reversal_account_id,
		       reversal.direction AS reversal_direction,
		       reversal.amount::text AS reversal_amount,
		       reversal.role AS reversal_role,
		       reversal.source_type AS reversal_source
		  FROM project_asset_postings AS original
		  JOIN project_asset_postings AS reversal
		    ON reversal.reverses_posting_id = original.id
		  JOIN outbound_canonical_reorg_posting_links AS link
		    ON link.case_id = ?
		   AND link.posting_id = reversal.id
		   AND link.role = 'orphan_reversal'
		 WHERE original.withdrawal_id = ?
		   AND original.source_type = 'withdrawal_settlement'
		 ORDER BY original.role, original.id
	`, caseID, fixture.broadcast.prepared.WithdrawalID).Scan(&pairs).Error; err != nil {
		t.Fatalf("load exact canonical reorg posting pairs: %v", err)
	}
	if len(pairs) != want {
		t.Fatalf("canonical reorg posting pairs = %d, want %d", len(pairs), want)
	}
	for _, pair := range pairs {
		if pair.OriginalID == uuid.Nil || pair.ReversalID == uuid.Nil ||
			pair.OriginalDirection != "debit" || pair.ReversalDirection != "credit" ||
			pair.OriginalAccountID != pair.ReversalAccountID ||
			pair.OriginalAmount != pair.ReversalAmount ||
			pair.ReversalRole != "reversal" || pair.ReversalSource != "reversal" {
			t.Fatalf("inexact canonical reorg posting pair = %#v", pair)
		}
	}
}

func assertCanonicalReorgReplayCardinality(
	t *testing.T,
	fixture canonicalSettlementFixture,
	caseRow canonicalReorgCaseRow,
	wantReversals int64,
) {
	t.Helper()
	for table, query := range map[string]string{
		"cases":          "outbound_canonical_reorg_cases",
		"account fences": "outbound_canonical_reorg_account_fences",
		"posting links":  "outbound_canonical_reorg_posting_links",
	} {
		where := "case_id = ?"
		args := []any{caseRow.ID}
		want := wantReversals
		switch table {
		case "cases":
			where, args, want = "id = ?", []any{caseRow.ID}, 1
		case "account fences":
			want = 2
		}
		if got := canonicalReorgCount(t, fixture.broadcast.db, query, where, args...); got != want {
			t.Fatalf("replayed canonical reorg %s = %d, want %d", table, got, want)
		}
	}
	var reversalPostings int64
	if err := fixture.broadcast.db.Raw(`
		SELECT COUNT(*)
		  FROM outbound_canonical_reorg_posting_links AS link
		  JOIN project_asset_postings AS posting ON posting.id = link.posting_id
		 WHERE link.case_id = ?
		   AND link.role = 'orphan_reversal'
		   AND posting.source_type = 'reversal'
	`, caseRow.ID).Scan(&reversalPostings).Error; err != nil {
		t.Fatal(err)
	}
	if reversalPostings != wantReversals {
		t.Fatalf("replayed canonical reorg reversal postings = %d, want %d", reversalPostings, wantReversals)
	}
	if got := canonicalReorgCount(t, fixture.broadcast.db, "audit_events", "id = ?", caseRow.AuditEventID); got != 1 {
		t.Fatalf("replayed canonical reorg audits = %d, want 1", got)
	}
	assertCanonicalReorgOutbox(t, fixture, caseRow)
}

func canonicalReorgCount(t *testing.T, db *gorm.DB, table, where string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := db.Table(table).Where(where, args...).Count(&count).Error; err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

func seedNativeCanonicalReorgFixture(t *testing.T, succeeded bool) canonicalSettlementFixture {
	t.Helper()
	preparation := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, preparation, preparation.nativeAssetID, "1.5")
	fundPreparationAccount(t, preparation, preparation.nativeAssetID, "3")
	execution := claimPreparationWithdrawal(t, preparation, withdrawalID, 2*time.Minute)
	prepared, err := preparation.store.PrepareSignedAttempt(
		t.Context(), execution.Lease, testWallet(t, strings.Repeat("1", 64)),
		SignedAttemptEstimate{
			ObservedPendingNonce: 7, GasLimit: 21_000,
			LegacyGasPrice: big.NewInt(1_000_000_000), ProviderID: preparationProviderID,
		},
	)
	if err != nil {
		t.Fatalf("prepare native canonical reorg withdrawal: %v", err)
	}
	if err := preparation.store.AcceptBroadcast(t.Context(), prepared, prepared.TxHash); err != nil {
		t.Fatalf("accept native canonical reorg broadcast: %v", err)
	}
	broadcast := broadcastFixture{
		db: preparation.db, store: preparation.store, prepared: prepared, lease: execution.Lease,
	}

	now := databaseTime(t, broadcast.db)
	required := int64(1)
	policy := models.ConfirmationPolicy{
		ID: uuid.New(), BlockchainID: preparation.blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "native-reorg-test", ChangeReason: "native reorg fixture",
		ActivatedAt: now.Add(-time.Minute), CreatedAt: now.Add(-2 * time.Minute),
	}
	createModel(t, broadcast.db, &policy)
	position := int64(100)
	blockHash := "0x" + strings.Repeat("d", 64)
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: preparation.blockchainID, Position: position,
		BlockHash: &blockHash, Status: models.ChainBlockStatusCanonical,
		Finality:  models.ChainFinalityConfirmed,
		Metadata:  datatypes.JSON([]byte(`{"native_reorg_test":true}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, broadcast.db, &block)
	current, remaining, progress, processed := int64(1), int64(0), int16(100), position
	fee := testutil.MustParseExactAmount(settlementFeeAmount)
	recipient := strings.ToLower(storeDestination)
	transaction := models.ChainTransaction{
		ID: uuid.New(), BlockchainID: preparation.blockchainID, TxHash: prepared.TxHash,
		InclusionBlockID: &block.ID, InclusionPosition: &position, InclusionBlockHash: &blockHash,
		State: models.ChainTransactionStateConfirmed, Succeeded: &succeeded,
		EffectivePolicyID: policy.ID, EffectivePolicyVersion: 1,
		ConfirmationMode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CurrentConfirmationCount: &current, RemainingConfirmationCount: &remaining,
		ProgressPercent: &progress, RequiredPosition: &position, ProcessedPosition: &processed,
		ConfirmationCalculatedAt: now, ScannerStale: false,
		Fee: &fee, RawFee: stringPointer(settlementFeeAtomic),
		SenderAddress: stringPointer(preparation.signerAddress), RecipientAddress: &recipient,
		ConfirmedAt: &now, Metadata: datatypes.JSON([]byte(`{"source":"node_receipt"}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, broadcast.db, &transaction)
	seedNativeCanonicalSettlementEvents(t, broadcast, transaction, block, now)
	return canonicalSettlementFixture{broadcast: broadcast, transaction: transaction, block: block}
}

func seedNativeCanonicalSettlementEvents(
	t *testing.T,
	broadcast broadcastFixture,
	transaction models.ChainTransaction,
	block models.ChainBlock,
	now time.Time,
) {
	t.Helper()
	if transaction.SenderAddress == nil {
		t.Fatal("native canonical reorg transaction has no sender")
	}
	sender := strings.ToLower(*transaction.SenderAddress)
	recipient := strings.ToLower(storeDestination)
	principalEvent := models.ChainEvent{
		ID: uuid.New(), BlockchainID: transaction.BlockchainID,
		ChainTransactionID: &transaction.ID, BlockID: &block.ID,
		BlockPosition: &block.Position, BlockHash: block.BlockHash,
		EventKey: "evm:" + transaction.TxHash + ":native", TxID: transaction.TxHash,
		EventKind: "evm_native_transfer", Source: models.ChainEventSourceNode,
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityConfirmed,
		AllowlistRevision: 1, EventTime: &now,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, broadcast.db, &principalEvent)
	principal := testutil.MustParseExactAmount(broadcast.prepared.PrincipalAmount)
	assetID := canonicalSettlementAssetID(t, broadcast.db, broadcast.prepared.WithdrawalID)
	createModel(t, broadcast.db, &[]models.ChainEffect{
		{
			ID: uuid.New(), BlockchainID: transaction.BlockchainID, EventID: principalEvent.ID,
			EffectKey: "from:" + sender, EffectIndex: 0,
			ChainAssetID: assetID, Address: sender, Amount: principal.Neg(),
			RawAmount: "-" + broadcast.prepared.PrincipalAmountAtomic,
			Kind:      models.ChainEffectKindBalanceDelta,
			Metadata:  datatypes.JSON([]byte(`{}`)), CreatedAt: now,
		},
		{
			ID: uuid.New(), BlockchainID: transaction.BlockchainID, EventID: principalEvent.ID,
			EffectKey: "to:" + recipient, EffectIndex: 1,
			ChainAssetID: assetID, Address: recipient, Amount: principal,
			RawAmount: broadcast.prepared.PrincipalAmountAtomic,
			Kind:      models.ChainEffectKindBalanceDelta,
			Metadata:  datatypes.JSON([]byte(`{}`)), CreatedAt: now,
		},
	})

	feeEvent := models.ChainEvent{
		ID: uuid.New(), BlockchainID: transaction.BlockchainID,
		ChainTransactionID: &transaction.ID, BlockID: &block.ID,
		BlockPosition: &block.Position, BlockHash: block.BlockHash,
		EventKey: "evm:" + transaction.TxHash + ":fee", TxID: transaction.TxHash,
		EventKind: "evm_transaction_fee", Source: models.ChainEventSourceNode,
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityConfirmed,
		AllowlistRevision: 1, EventTime: &now,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, broadcast.db, &feeEvent)
	fee := testutil.MustParseExactAmount(settlementFeeAmount)
	createModel(t, broadcast.db, &models.ChainEffect{
		ID: uuid.New(), BlockchainID: transaction.BlockchainID, EventID: feeEvent.ID,
		EffectKey: "payer:" + sender, EffectIndex: 0,
		ChainAssetID: assetID, Address: sender, Amount: fee.Neg(),
		RawAmount: "-" + settlementFeeAtomic, Kind: models.ChainEffectKindFee,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
	})
}
