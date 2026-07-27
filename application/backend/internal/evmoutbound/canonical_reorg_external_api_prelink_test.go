package evmoutbound

import (
	"strings"
	"testing"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/models"
	"fiatless/internal/repositories"

	"github.com/google/uuid"
)

func TestCanonicalReorgExternalAPIExposesCaseTransactionBeforeWithdrawalLink(t *testing.T) {
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateDetected, true, true, true, testSignerAddress,
	)
	checkpointID := seedCanonicalReorgCheckpoint(t, fixture)
	reverseCanonicalOutbound(t, fixture, "prelink-api-reorg-projector")

	var persisted models.Withdrawal
	if err := fixture.broadcast.db.First(
		&persisted, "id = ?", fixture.broadcast.prepared.WithdrawalID,
	).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.WithdrawalStatusBroadcast || persisted.ChainTransactionID != nil {
		t.Fatalf("prelink persisted withdrawal = status:%s transaction:%v", persisted.Status, persisted.ChainTransactionID)
	}

	networkID := fixture.transaction.BlockchainID
	store, err := repositories.NewSQLExternalAPIStore(
		fixture.broadcast.db,
		[]uuid.UUID{networkID},
		map[uuid.UUID]string{networkID: "evm_hex"},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	withdrawal, err := store.GetWithdrawal(t.Context(), testProjectID, persisted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if withdrawal.Status != models.WithdrawalStatusBroadcast ||
		withdrawal.LastSettledStatus != models.WithdrawalStatusBroadcast ||
		withdrawal.EffectiveStatus != "reconciliation_required" ||
		withdrawal.ChainTransactionID == nil || *withdrawal.ChainTransactionID != fixture.transaction.ID ||
		withdrawal.TxHash == nil || *withdrawal.TxHash != fixture.transaction.TxHash ||
		withdrawal.Transaction == nil || withdrawal.Transaction.ID != fixture.transaction.ID {
		t.Fatalf("prelink external reorg withdrawal = %#v", withdrawal)
	}

	reincluded := reincludeCanonicalOutbound(
		t, fixture, checkpointID, fixture.block.Position+1, "0x"+strings.Repeat("7", 64),
	)
	processor, err := confirmationworker.NewProcessor(fixture.broadcast.db, "prelink-api-reappearance")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), networkID, canonicalReorgStream); err != nil {
		t.Fatalf("confirm prelink exact reappearance: %v", err)
	}
	var resolved models.OutboundCanonicalReorgCase
	if err := fixture.broadcast.db.First(
		&resolved, "withdrawal_id = ? AND generation = 1", persisted.ID,
	).Error; err != nil {
		t.Fatal(err)
	}
	if resolved.Status != models.OutboundCanonicalReorgStatusResolved ||
		resolved.ReappearedAt == nil || resolved.ResolvedAt == nil || reincluded.BlockHash == nil {
		t.Fatalf("resolved prelink canonical reorg = %#v", resolved)
	}
	if err := fixture.broadcast.db.First(&persisted, "id = ?", persisted.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.WithdrawalStatusBroadcast || persisted.ChainTransactionID != nil {
		t.Fatalf("resolved prelink persisted withdrawal = status:%s transaction:%v", persisted.Status, persisted.ChainTransactionID)
	}
	withdrawal, err = store.GetWithdrawal(t.Context(), testProjectID, persisted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if withdrawal.EffectiveStatus != string(models.WithdrawalStatusBroadcast) ||
		withdrawal.ChainTransactionID == nil || *withdrawal.ChainTransactionID != fixture.transaction.ID ||
		withdrawal.TxHash == nil || *withdrawal.TxHash != fixture.transaction.TxHash ||
		withdrawal.Transaction == nil || withdrawal.Transaction.ID != fixture.transaction.ID {
		t.Fatalf("resolved prelink external reorg withdrawal = %#v", withdrawal)
	}
}
