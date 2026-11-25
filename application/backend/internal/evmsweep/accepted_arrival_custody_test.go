package evmsweep

import (
	"errors"
	"strings"
	"testing"

	"fiatless/internal/depositrecon"
	"fiatless/internal/ops"
	"fiatless/internal/testutil"
	"fiatless/pkg/chainhash"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Our top-up, linked after it confirmed, counts at the token-only address before the worker posts it: beside it a
// stranger's 10 TRX and a spend of 0.2 no lane of ours made leave 10.20042 there, so accepting the 10 is refused,
// though the 10 alone would fit.
func TestAnAcceptCountsALinkedTopUpTheLedgerHasNotPostedYet(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLands(t, gasHash)
	if result := f.settle(t); !result.Settled {
		t.Fatalf("the top-up settled as %+v", result)
	}
	deposit, stranger := f.deposit.Address(), newTronSweepKey(t).Address()
	for _, move := range []struct{ fill, from, to, amount string }{
		{"5a", stranger, deposit, "10"}, {"5b", deposit, stranger, "0.2"},
	} {
		hash, err := chainhash.Transaction(chainhash.Tron, strings.Repeat(move.fill, 32))
		if err != nil {
			t.Fatal(err)
		}
		f.advanceHead(t)
		f.confirm(t, hash, move.from, uuid.Nil, 0)
		f.principalLands(t, hash, move.from, move.to, move.amount, f.nativeAsset)
	}

	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			return depositrecon.FollowArrivals(tx, depositrecon.Pair{DepositWalletID: f.depositID, ChainAssetID: f.nativeAsset})
		}); err != nil {
			t.Fatalf("raise the arrival: %v", err)
		}
		var incident uuid.UUID
		if err := runtime.Raw(`SELECT id FROM unrequested_arrival_incidents WHERE deposit_wallet_id = ? AND status = 'open'`,
			f.depositID).Row().Scan(&incident); err != nil {
			t.Fatalf("premise: an open incident for the stranger's TRX: %v", err)
		}
		var review string
		if err := runtime.Raw(`SELECT unrequested_arrival_review(?, ?)`, f.depositID, f.nativeAsset).Row().
			Scan(&review); err != nil {
			t.Fatal(err)
		}
		_, _, err = ops.ResolveArrival(t.Context(), runtime, ops.ResolveArrivalRequest{IncidentID: incident,
			Outcome: ops.ArrivalAccept, ExpectedAmount: "10", Review: review, Operator: "operator:alice",
			Reason: "TRX at a USDT address"})
	})
	var refusal *ops.UnrequestedArrivalRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.ArrivalNotInCustody || !strings.Contains(err.Error(),
		"the ledger would count 10.40042 TRX at the address, which holds 10.20042 TRX confirmed") {
		t.Fatalf("accept: %v; want it refused, naming the 10.40042 counted against the 10.20042 held", err)
	}
}
