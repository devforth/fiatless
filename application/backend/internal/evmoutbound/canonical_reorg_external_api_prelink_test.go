package evmoutbound

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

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
		nil,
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
		withdrawal.EffectiveStatus != "reorged" ||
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
	// A payout's transaction pays no customer: its payout.* events say what it did, and no transaction.* event.
	var announced int64
	if err := fixture.broadcast.db.Raw(`SELECT count(*) FROM outbox_events
		WHERE aggregate_type = 'chain_transaction' AND aggregate_id = ?`, fixture.transaction.ID.String()).
		Scan(&announced).Error; err != nil || announced != 0 {
		t.Fatalf("the re-inclusion sent %d transaction.* events (err %v), want none", announced, err)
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
	if amounts := withdrawal.Transaction.Amounts; len(amounts) != 1 || amounts[0].ChainAssetID != persisted.ChainAssetID ||
		amounts[0].Amount.String() != "-"+persisted.Amount.String() {
		t.Fatalf("the re-inclusion's amounts = %+v, want the payout's -%s", amounts, persisted.Amount)
	}
}
