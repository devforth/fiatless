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
	t.Parallel()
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
	withdrawal, err := store.GetWithdrawal(t.Context(), persisted.ID)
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
	// The confirmation that resolved the case links the payout in the same step, as its lane would.
	if persisted.Status != models.WithdrawalStatusConfirming || persisted.ChainTransactionID == nil ||
		*persisted.ChainTransactionID != fixture.transaction.ID {
		t.Fatalf("resolved prelink persisted withdrawal = status:%s transaction:%v", persisted.Status, persisted.ChainTransactionID)
	}
	var announced []string
	if err := fixture.broadcast.db.Raw(`
		SELECT payload->'amounts'->0->>'asset_id' || ' ' || (payload->'amounts'->0->>'amount')
		  FROM outbox_events WHERE aggregate_id = ? AND event_type = 'transaction.confirmed'`,
		fixture.transaction.ID.String()).Scan(&announced).Error; err != nil {
		t.Fatal(err)
	}
	if paid := persisted.ChainAssetID.String() + " -" + persisted.RawAmount; len(announced) != 1 || announced[0] != paid {
		t.Fatalf("the re-inclusion's transaction.confirmed amounts = %v, want one carrying the payout's %s", announced, paid)
	}
	withdrawal, err = store.GetWithdrawal(t.Context(), persisted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if withdrawal.EffectiveStatus != string(models.WithdrawalStatusConfirming) ||
		withdrawal.ChainTransactionID == nil || *withdrawal.ChainTransactionID != fixture.transaction.ID ||
		withdrawal.TxHash == nil || *withdrawal.TxHash != fixture.transaction.TxHash ||
		withdrawal.Transaction == nil || withdrawal.Transaction.ID != fixture.transaction.ID {
		t.Fatalf("resolved prelink external reorg withdrawal = %#v", withdrawal)
	}
}
