package evmoutbound

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// What a reorg must leave of a payout: its status, its linked transaction's state, its settlement postings, the
// reversals and frozen accounts of its network, and whether outbound.OffChain names it.
func reorgedBooks(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	var books string
	if err := db.Raw(`
		SELECT withdrawal.status || '/' || COALESCE(landed.state, '-') || ' settled=' ||
		       (SELECT count(*) FROM ledger_postings AS posting
		         WHERE posting.withdrawal_id = withdrawal.id AND posting.source_type = 'withdrawal_settlement')
		       || ' reversals=' ||
		       (SELECT count(*) FROM ledger_postings AS posting
		         WHERE posting.blockchain_id = withdrawal.blockchain_id AND posting.source_type = 'reversal')
		       || ' frozen=' ||
		       (SELECT count(*) FROM ledger_accounts AS account
		         WHERE account.blockchain_id = withdrawal.blockchain_id AND account.status = 'frozen')
		       || ' off_chain=' || `+outbound.OffChain("withdrawal")+`
		  FROM withdrawals AS withdrawal
		  LEFT JOIN chain_transactions AS landed ON landed.id = withdrawal.chain_transaction_id
		 WHERE withdrawal.id = ?`, withdrawalID).Scan(&books).Error; err != nil {
		t.Fatal(err)
	}
	return books
}

// A reorg takes the block of a payout its lane linked and has not settled: its holds and its nonce stay, nothing is
// posted or frozen, and once the same transaction lands again it settles once and the payout behind it is claimed.
func TestAReorgOfALinkedPayoutKeepsItsHoldsUntilItLandsAgain(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateDetected, true, true, true, testSignerAddress,
	)
	db, withdrawalID := fixture.broadcast.db, fixture.broadcast.prepared.WithdrawalID
	settle := func() CanonicalSettlementResult {
		t.Helper()
		result, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "linked-reorg")
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if linked := settle(); !linked.Linked || linked.Status != models.WithdrawalStatusConfirming {
		t.Fatalf("link the detected payout: %+v", linked)
	}
	checkpointID := seedCanonicalReorgCheckpoint(t, fixture)
	reverseCanonicalOutbound(t, fixture, "linked-reorg")
	assertCanonicalReorgReservationState(
		t, fixture, models.WithdrawalStatusConfirming,
		models.WithdrawalReservationStatusActive,
		models.WithdrawalReservationStatusActive,
		EVMNonceAllocationStatusBroadcast,
	)
	if got, want := reorgedBooks(t, db, withdrawalID),
		"confirming/reverted settled=0 reversals=0 frozen=0 off_chain=false"; got != want {
		t.Fatalf("the reorged payout is %s, want %s", got, want)
	}
	if _, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(
		t.Context(), "linked-reorg"); !errors.Is(err, ErrNoCanonicalWithdrawal) {
		t.Fatalf("settlement took a reverted transaction: %v", err)
	}

	reincludeCanonicalOutbound(t, fixture, checkpointID, fixture.block.Position+1, "0x"+strings.Repeat("e", 64))
	confirmReincluded(t, fixture)
	if settled := settle(); !settled.Settled || settled.Status != models.WithdrawalStatusConfirmed {
		t.Fatalf("settle the payout that landed again: %+v", settled)
	}
	if got, want := reorgedBooks(t, db, withdrawalID),
		"confirmed/confirmed settled=2 reversals=0 frozen=0 off_chain=false"; got != want {
		t.Fatalf("the payout that landed again is %s, want %s", got, want)
	}
	if _, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(
		t.Context(), "linked-reorg"); !errors.Is(err, ErrNoCanonicalWithdrawal) {
		t.Fatalf("a payout that landed again was settled twice: %v", err)
	}
	assertPayoutTransactionUnannounced(t, fixture)
}

// A settled payout keeps its outcome and its books through one reorg and the next; all that says it left the chain is
// that its transaction is reverted, and that ends when the same bytes land again.
func TestAReorgOfASettledPayoutKeepsItsBooks(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		seed     func(*testing.T) canonicalSettlementFixture
		status   models.WithdrawalStatus
		postings int
	}{
		"a token payout that paid": {func(t *testing.T) canonicalSettlementFixture {
			return seedCanonicalSettlementFixture(
				t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress)
		}, models.WithdrawalStatusConfirmed, 2},
		"a token payout that failed": {func(t *testing.T) canonicalSettlementFixture {
			return seedCanonicalSettlementFixture(
				t, models.ChainTransactionStateConfirmed, false, false, true, testSignerAddress)
		}, models.WithdrawalStatusFailed, 1},
		"a native payout that paid": {func(t *testing.T) canonicalSettlementFixture {
			return seedNativeCanonicalReorgFixture(t, true)
		}, models.WithdrawalStatusConfirmed, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := test.seed(t)
			db, withdrawalID := fixture.broadcast.db, fixture.broadcast.prepared.WithdrawalID
			settled, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "reorg-books")
			if err != nil || !settled.Settled || settled.Status != test.status {
				t.Fatalf("settle the payout: %+v %v", settled, err)
			}
			checkpointID := seedCanonicalReorgCheckpoint(t, fixture)
			books := func(state string, offChain bool) string {
				return fmt.Sprintf("%s/%s settled=%d reversals=0 frozen=0 off_chain=%t",
					test.status, state, test.postings, offChain)
			}
			for round := range 2 {
				reverseCanonicalOutbound(t, fixture, "reorg-books")
				if got, want := reorgedBooks(t, db, withdrawalID), books("reverted", true); got != want {
					t.Fatalf("reorg %d left the payout %s, want %s", round+1, got, want)
				}
				reincludeCanonicalOutbound(t, fixture, checkpointID, fixture.block.Position+int64(round)+1,
					"0x"+strings.Repeat(string("ef"[round]), 64))
				confirmReincluded(t, fixture)
				if got, want := reorgedBooks(t, db, withdrawalID), books("confirmed", false); got != want {
					t.Fatalf("landing %d left the payout %s, want %s", round+1, got, want)
				}
			}
			assertPayoutTransactionUnannounced(t, fixture)
		})
	}
}

func confirmReincluded(t *testing.T, fixture canonicalSettlementFixture) {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(fixture.broadcast.db, "reinclusion")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), fixture.transaction.BlockchainID, canonicalReorgStream); err != nil {
		t.Fatalf("confirm the transaction that landed again: %v", err)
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
		Status:    models.ChainBlockStatusCanonical,
		Metadata:  datatypes.JSON([]byte(`{"reappearance_test":true}`)),
		CreatedAt: now, UpdatedAt: now,
		BlockTime: new(time.Now().UTC()),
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
		if events.RowsAffected == 0 {
			return errors.New("the transaction that lands again has no events")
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

func assertPayoutTransactionUnannounced(t *testing.T, fixture canonicalSettlementFixture) {
	t.Helper()
	if got := canonicalReorgCount(
		t, fixture.broadcast.db, "outbox_events", "aggregate_type = 'chain_transaction' AND aggregate_id = ?",
		fixture.transaction.ID.String(),
	); got != 0 {
		t.Fatalf("the payout's transaction has %d transaction.* events, want none", got)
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
	seedNonceCursor(t, preparation, 7)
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
		RequiredConfirmationCount: &required,
		CreatedBy:                 "native-reorg-test", ChangeReason: "native reorg fixture",
		ActivatedAt: now.Add(-time.Minute), CreatedAt: now.Add(-2 * time.Minute),
	}
	createModel(t, broadcast.db, &policy)
	position := int64(100)
	blockHash := "0x" + strings.Repeat("d", 64)
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: preparation.blockchainID, Position: position,
		BlockHash: &blockHash, Status: models.ChainBlockStatusCanonical,
		Metadata:  datatypes.JSON([]byte(`{"native_reorg_test":true}`)),
		CreatedAt: now, UpdatedAt: now,
		ParentHash: new("fixture-parent"), BlockTime: new(time.Now().UTC()),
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
		RequiredConfirmationCount: &required,
		CurrentConfirmationCount:  &current, RemainingConfirmationCount: &remaining,
		ProgressPercent: &progress, RequiredPosition: &position, ProcessedPosition: &processed,
		ConfirmationCalculatedAt: now, ScannerStale: false,
		Fee: &fee, RawFee: new(settlementFeeAtomic),
		SenderAddress: new(preparation.signerAddress), RecipientAddress: &recipient,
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
