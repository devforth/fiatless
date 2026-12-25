package evmoutbound

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

// A reorg takes the block before the payout's lane linked it: the payout reads as broadcast under its own hash, and the
// confirmation of the next landing links it.
func TestAPayoutReorgedBeforeItsLinkIsLinkedOnceItLandsAgain(t *testing.T) {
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
	if withdrawal.Status != models.WithdrawalStatusBroadcast || withdrawal.ChainTransactionID != nil ||
		withdrawal.TxHash == nil || *withdrawal.TxHash != fixture.transaction.TxHash {
		t.Fatalf("prelink external reorg withdrawal = %#v", withdrawal)
	}

	reincludeCanonicalOutbound(
		t, fixture, checkpointID, fixture.block.Position+1, "0x"+strings.Repeat("7", 64),
	)
	confirmReincluded(t, fixture)
	if err := fixture.broadcast.db.First(&persisted, "id = ?", persisted.ID).Error; err != nil {
		t.Fatal(err)
	}
	// The confirmation links the payout in the same step, as its lane would.
	if persisted.Status != models.WithdrawalStatusConfirming || persisted.ChainTransactionID == nil ||
		*persisted.ChainTransactionID != fixture.transaction.ID {
		t.Fatalf("the payout that landed again = status:%s transaction:%v", persisted.Status, persisted.ChainTransactionID)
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
	if withdrawal.Status != models.WithdrawalStatusConfirming ||
		withdrawal.ChainTransactionID == nil || *withdrawal.ChainTransactionID != fixture.transaction.ID ||
		withdrawal.TxHash == nil || *withdrawal.TxHash != fixture.transaction.TxHash ||
		withdrawal.Transaction == nil || withdrawal.Transaction.ID != fixture.transaction.ID {
		t.Fatalf("the payout that landed again reads = %#v", withdrawal)
	}
	if amounts := withdrawal.Transaction.Amounts; len(amounts) != 1 || amounts[0].ChainAssetID != persisted.ChainAssetID ||
		amounts[0].Amount.String() != "-"+persisted.Amount.String() {
		t.Fatalf("the re-inclusion's amounts = %+v, want the payout's -%s", amounts, persisted.Amount)
	}
}
