package evmoutbound

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A payout that names another version than the one that landed is its lane's to resolve: the confirming step links
// only the hash the payout names, and the confirmation does not wait on it.
func TestTheConfirmingStepLinksOnlyTheVersionAPayoutNames(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateDetected, true, true, true, testSignerAddress,
	)
	seedCanonicalReorgCheckpoint(t, fixture)
	testutil.MustExec(t, fixture.broadcast.db, `UPDATE withdrawals SET tx_hash = ? WHERE id = ?`,
		"0x"+strings.Repeat("9", 64), fixture.broadcast.prepared.WithdrawalID)

	processor, err := confirmationworker.NewProcessor(fixture.broadcast.db, "named-version-confirmations")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(t.Context(), fixture.transaction.BlockchainID, canonicalReorgStream); err != nil {
		t.Fatalf("confirm the landed version: %v", err)
	}
	var transaction models.ChainTransaction
	if err := fixture.broadcast.db.First(&transaction, "id = ?", fixture.transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	var withdrawal models.Withdrawal
	if err := fixture.broadcast.db.First(&withdrawal, "id = ?", fixture.broadcast.prepared.WithdrawalID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed ||
		withdrawal.Status != models.WithdrawalStatusBroadcast || withdrawal.ChainTransactionID != nil {
		t.Fatalf("transaction %s and payout %s linked to %v, want the transaction confirmed and the payout unlinked",
			transaction.State, withdrawal.Status, withdrawal.ChainTransactionID)
	}
}
