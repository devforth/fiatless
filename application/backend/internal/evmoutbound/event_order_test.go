package evmoutbound

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Linked and settled at once, confirming and its outcome share a transaction; a merchant must still end at the outcome.
func TestAnEVMPayoutFirstSeenConfirmedEndsAtItsOutcomeInEveryDeliveryOrder(t *testing.T) {
	t.Parallel()
	for _, chain := range []struct{ code, reference string }{{"ethereum", "11155111"}, {"bsc", "97"}} {
		for _, test := range []struct {
			succeeded bool
			status    models.WithdrawalStatus
		}{
			{succeeded: true, status: models.WithdrawalStatusConfirmed},
			{succeeded: false, status: models.WithdrawalStatusFailed},
		} {
			t.Run(chain.code+"/"+string(test.status), func(t *testing.T) {
				fixture := seedCanonicalSettlementFixtureFrom(t, seedBroadcastFixtureOn(t, chain.code, chain.reference),
					models.ChainTransactionStateConfirmed, test.succeeded, test.succeeded, true, testSignerAddress,
					settlementFeeAmount, settlementFeeAtomic)
				result, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
				if err != nil || !result.Linked || !result.Settled || result.Status != test.status {
					t.Fatalf("premise: settlement = %+v, %v; want linked and settled %s at once", result, err, test.status)
				}
				want := []string{"payout." + string(test.status) + "/" + string(test.status)}
				if got := testutil.MerchantEndStates(t, fixture.broadcast.db, "withdrawal",
					fixture.broadcast.prepared.WithdrawalID.String()); !slices.Equal(got, want) {
					t.Fatalf("a merchant applying the docs' rule ends at %v, want only %v", got, want)
				}
			})
		}
	}
}

// The outbox moved the broadcast a millisecond past the payout's latest event; replaying the accepted send still matches.
func TestAnEVMBroadcastTheOutboxMovedStillReplays(t *testing.T) {
	t.Parallel()
	fixture := seedBroadcastFixture(t)
	// Stands in for a payout event saved less than a millisecond before the broadcast's own time.
	latest := databaseTime(t, fixture.db).Add(time.Minute)
	createModel(t, fixture.db, &models.OutboxEvent{
		ID: uuid.New(), DeduplicationKey: "test:latest", EventType: "payout.queued", AggregateType: "withdrawal",
		AggregateID: fixture.prepared.WithdrawalID.String(),
		Payload:     datatypes.JSON([]byte(`{"status":"queued"}`)),
		OccurredAt:  latest, CreatedAt: latest,
	})
	for _, attempt := range []string{"accept", "replay"} {
		if err := fixture.store.AcceptBroadcast(t.Context(), fixture.prepared, fixture.prepared.TxHash); err != nil {
			t.Fatalf("%s the broadcast: %v", attempt, err)
		}
	}
	var moved bool
	if err := fixture.db.Raw(`SELECT occurred_at = ?::timestamptz + interval '1 millisecond' FROM outbox_events
		WHERE deduplication_key = ?`, latest, withdrawalBroadcastEventKey(fixture.prepared.WithdrawalID)).
		Scan(&moved).Error; err != nil || !moved {
		t.Fatalf("premise: the outbox did not move the broadcast a millisecond past the payout's latest event (%v)", err)
	}
}
