package evmoutbound

import (
	"slices"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// Linked and settled at once, confirming and its outcome share a transaction; a merchant must still end at the outcome.
func TestAnEVMPayoutFirstSeenConfirmedEndsAtItsOutcomeInEveryDeliveryOrder(t *testing.T) {
	for _, test := range []struct {
		succeeded bool
		status    models.WithdrawalStatus
	}{
		{succeeded: true, status: models.WithdrawalStatusConfirmed},
		{succeeded: false, status: models.WithdrawalStatusFailed},
	} {
		t.Run(string(test.status), func(t *testing.T) {
			fixture := seedCanonicalSettlementFixture(t, models.ChainTransactionStateConfirmed,
				test.succeeded, test.succeeded, true, testSignerAddress)
			result, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
			if err != nil || !result.Linked || !result.Settled || result.Status != test.status {
				t.Fatalf("premise: settlement = %+v, %v; want linked and settled %s at once", result, err, test.status)
			}
			want := []string{"withdrawal." + string(test.status) + "/" + string(test.status)}
			if got := testutil.MerchantEndStates(t, fixture.broadcast.db, "withdrawal",
				fixture.broadcast.prepared.WithdrawalID.String()); !slices.Equal(got, want) {
				t.Fatalf("a merchant applying the docs' rule ends at %v, want only %v", got, want)
			}
		})
	}
}
