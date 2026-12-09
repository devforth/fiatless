package solanaoutbound

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// A queued payout that kept an earlier send's holds is failed only once ingestion has read past its blockhash.
func TestThePayoutDoorWaitsUntilASolanaSendIsProvenAbsent(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)
	f.requeueWithHolds(t)
	var (
		failed ops.FailedPayout
		err    error
	)
	door := func() {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			for range quarantine.Threshold {
				if err := quarantine.Fail(runtime, quarantine.Item{
					Lane: quarantine.Payout, ID: f.withdrawalID, BlockchainID: f.blockchainID,
				}, "payout_claim_refused"); err != nil {
					t.Fatal(err)
				}
			}
			failed, err = ops.FailPayout(context.Background(), runtime, ops.FailPayoutRequest{
				WithdrawalID: f.withdrawalID, Operator: "operator@example.test", Reason: "the mint was closed",
			})
		})
	}
	door()
	var refusal *ops.FailPayoutRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.FailPayoutSendMayLand {
		t.Fatalf("while the blockhash is live: %v, want %s", err, ops.FailPayoutSendMayLand)
	}
	if got := f.status(t) + " holds=" + f.activeHolds(t); got != "queued holds=2" {
		t.Fatalf("the refused door left %s, want queued with both holds", got)
	}

	f.recordIngestedHeight(t, pastExpiry)
	door()
	if err != nil || failed.ReleasedHolds != 2 {
		t.Fatalf("once ingestion read past the blockhash: %+v, %v; want failed with both holds released", failed, err)
	}
	if got := f.status(t) + " holds=" + f.activeHolds(t); got != "failed holds=0" {
		t.Fatalf("the payout is %s, want failed with no holds", got)
	}
}
