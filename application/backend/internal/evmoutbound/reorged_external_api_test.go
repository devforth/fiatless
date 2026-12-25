package evmoutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// A reorg takes a confirmed payout's block: the merchant still reads it confirmed, its transaction reverted, and the
// asset's balance is what the payout left, still payable.
func TestAReorgedPayoutReadsConfirmedAndItsBalanceStaysPayable(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress,
	)
	settled, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "api-reorg-settlement")
	if err != nil || !settled.Settled || settled.Status != models.WithdrawalStatusConfirmed {
		t.Fatalf("settle API reorg fixture: result=%+v err=%v", settled, err)
	}
	networkID := fixture.transaction.BlockchainID
	testutil.SeedDepositWallet(t, fixture.broadcast.db, networkID, "canonical-reorg-api")
	store, err := repositories.NewSQLExternalAPIStore(fixture.broadcast.db, []uuid.UUID{networkID}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	read := func() (*repositories.WithdrawalRecord, repositories.ExternalLedgerBalanceRecord) {
		t.Helper()
		withdrawal, err := store.GetWithdrawal(t.Context(), settled.WithdrawalID)
		if err != nil {
			t.Fatal(err)
		}
		balances, err := store.GetLedgerBalances(t.Context(), networkID)
		if err != nil {
			t.Fatal(err)
		}
		return withdrawal, externalReorgBalanceForAsset(t, balances, withdrawal.AssetID)
	}
	_, before := read()
	if !before.Spendable || before.Available.String() == "0" {
		t.Fatalf("premise: the settled payout left %+v, want a payable balance", before)
	}
	reverseCanonicalOutbound(t, fixture, "api-reorg-projector")

	withdrawal, after := read()
	if withdrawal.Status != models.WithdrawalStatusConfirmed || withdrawal.Transaction == nil ||
		withdrawal.Transaction.State != models.ChainTransactionStateReverted {
		t.Fatalf("the reorged payout reads %+v, want confirmed on a reverted transaction", withdrawal)
	}
	if !after.Spendable || after.Confirmed.String() != before.Confirmed.String() ||
		after.Available.String() != before.Available.String() || after.Held.String() != before.Held.String() {
		t.Fatalf("the reorg moved the balance from %+v to %+v", before, after)
	}
}

func externalReorgBalanceForAsset(
	t *testing.T,
	balances []repositories.ExternalLedgerBalanceRecord,
	assetID uuid.UUID,
) repositories.ExternalLedgerBalanceRecord {
	t.Helper()
	for _, balance := range balances {
		if balance.ChainAssetID == assetID {
			return balance
		}
	}
	t.Fatalf("asset %s absent from balances: %#v", assetID, balances)
	return repositories.ExternalLedgerBalanceRecord{}
}
