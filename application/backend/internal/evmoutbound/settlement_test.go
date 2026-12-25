package evmoutbound

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const (
	settlementFeeAmount = "0.000021"
	settlementFeeAtomic = "21000000000000"
)

type canonicalSettlementFixture struct {
	broadcast   broadcastFixture
	transaction models.ChainTransaction
	block       models.ChainBlock
}

func TestProcessNextCanonicalWithdrawalSuccessSettlesExactPrincipalAndFee(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress)

	result, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
	if err != nil {
		t.Fatalf("settle confirmed withdrawal: %v", err)
	}
	if !result.Linked || !result.Settled || result.Status != models.WithdrawalStatusConfirmed ||
		result.WithdrawalID != fixture.broadcast.prepared.WithdrawalID ||
		result.ChainTransactionID != fixture.transaction.ID {
		t.Fatalf("settlement result = %+v", result)
	}
	assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusConfirmed, 2, 0, 2, 1)

	if _, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker"); !errors.Is(err, ErrNoCanonicalWithdrawal) {
		t.Fatalf("terminal replay error = %v, want ErrNoCanonicalWithdrawal", err)
	}
	assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusConfirmed, 2, 0, 2, 1)
}

func TestProcessNextCanonicalWithdrawalFailedReceiptConsumesOnlyFee(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(t, models.ChainTransactionStateConfirmed, false, false, true, testSignerAddress)

	result, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
	if err != nil {
		t.Fatalf("settle failed withdrawal receipt: %v", err)
	}
	if !result.Settled || result.Status != models.WithdrawalStatusFailed {
		t.Fatalf("failed settlement result = %+v", result)
	}
	assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusFailed, 1, 1, 1, 1)

	var withdrawal models.Withdrawal
	if err := fixture.broadcast.db.First(&withdrawal, "id = ?", fixture.broadcast.prepared.WithdrawalID).Error; err != nil {
		t.Fatal(err)
	}
	if withdrawal.FailureCode == nil || *withdrawal.FailureCode != "protocol_execution_failed" {
		t.Fatalf("failed withdrawal evidence = %#v", withdrawal)
	}
}

func TestProcessNextCanonicalWithdrawalLinksDetectedTransactionOnce(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(t, models.ChainTransactionStateDetected, true, true, true, testSignerAddress)

	result, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
	if err != nil {
		t.Fatalf("link detected withdrawal: %v", err)
	}
	if !result.Linked || result.Settled || result.Status != models.WithdrawalStatusConfirming {
		t.Fatalf("link result = %+v", result)
	}
	assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusConfirming, 0, 0, 0, 0)
	var confirmingEvents int64
	if err := fixture.broadcast.db.Model(&models.OutboxEvent{}).
		Where("deduplication_key = ?", canonicalSettlementEventKey(fixture.broadcast.prepared.WithdrawalID, models.WithdrawalStatusConfirming)).
		Count(&confirmingEvents).Error; err != nil {
		t.Fatal(err)
	}
	if confirmingEvents != 1 {
		t.Fatalf("confirming outbox events = %d, want 1", confirmingEvents)
	}
	if _, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker"); !errors.Is(err, ErrNoCanonicalWithdrawal) {
		t.Fatalf("unadvanced confirmation replay error = %v, want ErrNoCanonicalWithdrawal", err)
	}
}

func TestProcessNextCanonicalWithdrawalEvidenceConflictRollsBack(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		includeTransfer bool
		includeFee      bool
		sender          string
		refusal         string
	}{
		{name: "missing fee", includeTransfer: true, includeFee: false, sender: testSignerAddress,
			refusal: "fee settlement requires the exact canonical signer fee effect"},
		{name: "wrong signer", includeTransfer: true, includeFee: true, sender: "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			refusal: ErrCanonicalSettlementConflict.Error()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedCanonicalSettlementFixture(
				t, models.ChainTransactionStateConfirmed, true,
				test.includeTransfer, test.includeFee, test.sender,
			)
			_, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
			if err == nil || !strings.Contains(err.Error(), test.refusal) {
				t.Fatalf("conflicting canonical evidence answered %v, want %s", err, test.refusal)
			}
			if strings.Contains(err.Error(), broadcastSignedSecret) || strings.Contains(err.Error(), "kms://secret") {
				t.Fatalf("settlement error exposed signed evidence: %v", err)
			}
			assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusBroadcast, 0, 0, 0, 0)
		})
	}
}

func TestProcessNextCanonicalWithdrawalConcurrentSingleSettlement(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress)
	start := make(chan struct{})
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	for _, worker := range []string{"settlement-a", "settlement-b"} {
		workers.Go(func() {
			<-start
			_, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), worker)
			errs <- err
		})
	}
	close(start)
	workers.Wait()
	close(errs)

	succeeded, noWork := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrNoCanonicalWithdrawal):
			noWork++
		default:
			t.Fatalf("concurrent settlement error = %v", err)
		}
	}
	if succeeded != 1 || noWork != 1 {
		t.Fatalf("concurrent settlement success/no-work = %d/%d, want 1/1", succeeded, noWork)
	}
	assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusConfirmed, 2, 0, 2, 1)
}

func seedCanonicalSettlementFixture(
	t *testing.T,
	state models.ChainTransactionState,
	succeeded, includeTransfer, includeFee bool,
	sender string,
) canonicalSettlementFixture {
	t.Helper()
	return seedCanonicalSettlementFixtureCharging(
		t, state, succeeded, includeTransfer, includeFee, sender, settlementFeeAmount, settlementFeeAtomic)
}

func seedCanonicalSettlementFixtureCharging(
	t *testing.T,
	state models.ChainTransactionState,
	succeeded, includeTransfer, includeFee bool,
	sender, feeAmount, feeAtomic string,
) canonicalSettlementFixture {
	t.Helper()
	return seedCanonicalSettlementFixtureFrom(
		t, seedBroadcastFixture(t), state, succeeded, includeTransfer, includeFee, sender, feeAmount, feeAtomic)
}

func seedCanonicalSettlementFixtureFrom(
	t *testing.T,
	broadcast broadcastFixture,
	state models.ChainTransactionState,
	succeeded, includeTransfer, includeFee bool,
	sender, feeAmount, feeAtomic string,
) canonicalSettlementFixture {
	t.Helper()
	if err := broadcast.store.AcceptBroadcast(t.Context(), broadcast.prepared, broadcast.prepared.TxHash); err != nil {
		t.Fatalf("accept settlement fixture broadcast: %v", err)
	}

	now := databaseTime(t, broadcast.db)
	policyID := uuid.New()
	required := int64(1)
	policy := models.ConfirmationPolicy{
		ID: policyID, BlockchainID: canonicalSettlementBlockchainID(t, broadcast.db, broadcast.prepared.WithdrawalID), Version: 1,
		RequiredConfirmationCount: &required,
		CreatedBy:                 "settlement-test", ChangeReason: "settlement fixture", ActivatedAt: now.Add(-time.Minute),
		CreatedAt: now.Add(-2 * time.Minute),
	}
	createModel(t, broadcast.db, &policy)

	position := int64(100)
	blockHash := "0x" + strings.Repeat("c", 64)
	finality := models.ChainFinalityConfirmed
	if state != models.ChainTransactionStateConfirmed {
		finality = models.ChainFinalityProvisional
	}
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: policy.BlockchainID, Position: position,
		BlockHash: &blockHash, Status: models.ChainBlockStatusCanonical,
		Metadata: datatypes.JSON([]byte(`{"settlement_test":true}`)), CreatedAt: now, UpdatedAt: now,
		ParentHash: new("fixture-parent"), BlockTime: new(time.Now().UTC()),
	}
	createModel(t, broadcast.db, &block)

	fee := testutil.MustParseExactAmount(feeAmount)
	current, remaining := int64(0), int64(1)
	progress := int16(0)
	processed := position - 1
	var confirmedAt *time.Time
	if state == models.ChainTransactionStateConfirmed {
		current, remaining, progress, processed = 1, 0, 100, position
		confirmedAt = &now
	}
	recipient := strings.ToLower(storeDestination)
	transaction := models.ChainTransaction{
		ID: uuid.New(), BlockchainID: policy.BlockchainID, TxHash: broadcast.prepared.TxHash,
		InclusionBlockID: &block.ID, InclusionPosition: &position, InclusionBlockHash: &blockHash,
		State: state, Succeeded: &succeeded,
		EffectivePolicyID: policyID, EffectivePolicyVersion: 1,
		RequiredConfirmationCount: &required,
		CurrentConfirmationCount:  &current, RemainingConfirmationCount: &remaining,
		ProgressPercent: &progress, RequiredPosition: &position, ProcessedPosition: &processed,
		ConfirmationCalculatedAt: now, ScannerStale: false,
		Fee: &fee, RawFee: new(feeAtomic), SenderAddress: new(sender),
		RecipientAddress: &recipient, ConfirmedAt: confirmedAt,
		Metadata: datatypes.JSON([]byte(`{"source":"node_receipt"}`)), CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, broadcast.db, &transaction)
	seedCanonicalSettlementEvents(t, broadcast, transaction, block, finality, includeTransfer, includeFee, now, feeAtomic)
	return canonicalSettlementFixture{broadcast: broadcast, transaction: transaction, block: block}
}

func canonicalSettlementBlockchainID(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) uuid.UUID {
	t.Helper()
	var rawID string
	if err := db.Raw("SELECT blockchain_id FROM withdrawals WHERE id = ?", withdrawalID).Scan(&rawID).Error; err != nil {
		t.Fatal(err)
	}
	id, err := uuid.Parse(rawID)
	if err != nil {
		t.Fatalf("parse settlement fixture blockchain ID: %v", err)
	}
	if id == uuid.Nil {
		t.Fatal("settlement fixture withdrawal has no blockchain")
	}
	return id
}

func seedCanonicalSettlementEvents(
	t *testing.T,
	broadcast broadcastFixture,
	transaction models.ChainTransaction,
	block models.ChainBlock,
	finality models.ChainFinality,
	includeTransfer, includeFee bool,
	now time.Time,
	feeAtomic string,
) {
	t.Helper()
	if includeTransfer {
		event := models.ChainEvent{
			ID: uuid.New(), BlockchainID: transaction.BlockchainID,
			ChainTransactionID: &transaction.ID, BlockID: &block.ID,
			BlockPosition: &block.Position, BlockHash: block.BlockHash,
			EventKey: "evm:" + transaction.TxHash + ":transfer", TxID: transaction.TxHash,
			EventKind: "evm_erc20_transfer", Source: models.ChainEventSourceNode,
			Status: models.ChainEventStatusCanonical, Finality: finality, AllowlistRevision: 1,
			EventTime: &now, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
		}
		createModel(t, broadcast.db, &event)
		principal := testutil.MustParseExactAmount(broadcast.prepared.PrincipalAmount)
		effects := []models.ChainEffect{
			{
				ID: uuid.New(), BlockchainID: transaction.BlockchainID, EventID: event.ID,
				EffectKey: "from:" + testSignerAddress, EffectIndex: 0,
				ChainAssetID: canonicalSettlementAssetID(t, broadcast.db, broadcast.prepared.WithdrawalID),
				Address:      testSignerAddress, Amount: principal.Neg(),
				RawAmount: "-" + broadcast.prepared.PrincipalAmountAtomic,
				Kind:      models.ChainEffectKindBalanceDelta, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
			},
			{
				ID: uuid.New(), BlockchainID: transaction.BlockchainID, EventID: event.ID,
				EffectKey: "to:" + strings.ToLower(storeDestination), EffectIndex: 1,
				ChainAssetID: canonicalSettlementAssetID(t, broadcast.db, broadcast.prepared.WithdrawalID),
				Address:      strings.ToLower(storeDestination), Amount: principal,
				RawAmount: broadcast.prepared.PrincipalAmountAtomic,
				Kind:      models.ChainEffectKindBalanceDelta, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
			},
		}
		createModel(t, broadcast.db, &effects)
	}
	if includeFee {
		event := models.ChainEvent{
			ID: uuid.New(), BlockchainID: transaction.BlockchainID,
			ChainTransactionID: &transaction.ID, BlockID: &block.ID,
			BlockPosition: &block.Position, BlockHash: block.BlockHash,
			EventKey: "evm:" + transaction.TxHash + ":fee", TxID: transaction.TxHash,
			EventKind: "evm_transaction_fee", Source: models.ChainEventSourceNode,
			Status: models.ChainEventStatusCanonical, Finality: finality, AllowlistRevision: 1,
			EventTime: &now, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
		}
		createModel(t, broadcast.db, &event)
		fee := *transaction.Fee
		effect := models.ChainEffect{
			ID: uuid.New(), BlockchainID: transaction.BlockchainID, EventID: event.ID,
			EffectKey: "payer:" + testSignerAddress, EffectIndex: 0,
			ChainAssetID: canonicalSettlementFeeAssetID(t, broadcast.db, broadcast.prepared.WithdrawalID),
			Address:      testSignerAddress, Amount: fee.Neg(), RawAmount: "-" + feeAtomic,
			Kind: models.ChainEffectKindFee, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
		}
		createModel(t, broadcast.db, &effect)
	}
}

func canonicalSettlementAssetID(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) uuid.UUID {
	t.Helper()
	var rawID string
	if err := db.Raw("SELECT chain_asset_id FROM withdrawals WHERE id = ?", withdrawalID).Scan(&rawID).Error; err != nil {
		t.Fatal(err)
	}
	id, err := uuid.Parse(rawID)
	if err != nil {
		t.Fatalf("parse settlement fixture asset ID: %v", err)
	}
	return id
}

func canonicalSettlementFeeAssetID(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) uuid.UUID {
	t.Helper()
	var rawID string
	if err := db.Raw(`
		SELECT reservation.chain_asset_id
		  FROM withdrawal_reservations AS reservation
		 WHERE reservation.withdrawal_id = ? AND reservation.purpose = 'network_fee'
	`, withdrawalID).Scan(&rawID).Error; err != nil {
		t.Fatal(err)
	}
	id, err := uuid.Parse(rawID)
	if err != nil {
		t.Fatalf("parse settlement fixture fee asset ID: %v", err)
	}
	return id
}

func assertCanonicalSettlementState(
	t *testing.T,
	fixture canonicalSettlementFixture,
	status models.WithdrawalStatus,
	consumed, released, postings, terminalEvents int64,
) {
	t.Helper()
	var withdrawal models.Withdrawal
	if err := fixture.broadcast.db.First(&withdrawal, "id = ?", fixture.broadcast.prepared.WithdrawalID).Error; err != nil {
		t.Fatal(err)
	}
	if withdrawal.Status != status {
		t.Fatalf("withdrawal status = %q, want %q", withdrawal.Status, status)
	}
	terminal := status == models.WithdrawalStatusConfirmed || status == models.WithdrawalStatusFailed
	if status == models.WithdrawalStatusConfirming || terminal {
		if withdrawal.ChainTransactionID == nil || *withdrawal.ChainTransactionID != fixture.transaction.ID {
			t.Fatalf("withdrawal transaction link = %v, want %s", withdrawal.ChainTransactionID, fixture.transaction.ID)
		}
	}
	var gotConsumed, gotReleased, gotPostings int64
	fixture.broadcast.db.Model(&testutil.WithdrawalReservation{}).
		Where("withdrawal_id = ? AND status = 'consumed'", withdrawal.ID).Count(&gotConsumed)
	fixture.broadcast.db.Model(&testutil.WithdrawalReservation{}).
		Where("withdrawal_id = ? AND status = 'released'", withdrawal.ID).Count(&gotReleased)
	fixture.broadcast.db.Model(&models.LedgerPosting{}).
		Where("withdrawal_id = ? AND source_type = 'withdrawal_settlement'", withdrawal.ID).Count(&gotPostings)
	if gotConsumed != consumed || gotReleased != released || gotPostings != postings {
		t.Fatalf("settlement counts consumed/released/postings = %d/%d/%d, want %d/%d/%d",
			gotConsumed, gotReleased, gotPostings, consumed, released, postings)
	}
	var allocationStatus string
	if err := fixture.broadcast.db.Raw("SELECT status FROM evm_nonce_allocations WHERE id = ?", fixture.broadcast.prepared.NonceAllocationID).
		Scan(&allocationStatus).Error; err != nil {
		t.Fatal(err)
	}
	wantAllocation := "broadcast"
	if terminal {
		wantAllocation = "confirmed"
	}
	if allocationStatus != wantAllocation {
		t.Fatalf("allocation status = %q, want %q", allocationStatus, wantAllocation)
	}
	if terminalEvents >= 0 {
		var count int64
		if terminal {
			fixture.broadcast.db.Model(&models.OutboxEvent{}).
				Where("deduplication_key = ?", canonicalSettlementEventKey(withdrawal.ID, status)).Count(&count)
		}
		if count != terminalEvents {
			t.Fatalf("terminal settlement events = %d, want %d", count, terminalEvents)
		}
	}
}

func canonicalSettlementEventKey(withdrawalID uuid.UUID, status models.WithdrawalStatus) string {
	return "withdrawal:" + withdrawalID.String() + ":withdrawal." + string(status)
}
