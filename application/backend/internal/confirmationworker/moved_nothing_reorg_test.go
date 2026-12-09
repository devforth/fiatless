package confirmationworker

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Settles the payout on an inclusion moving valueSun; "0" is a success that moved nothing.
func settleTronPayoutMoving(t *testing.T, f *tronReorgFixture, valueSun string) {
	t.Helper()
	f.txHash = f.broadcastPayout(t)
	first := f.payoutMovingAt(t, 42, 420_000, true, valueSun)
	f.transactionID = writeAsScanner(t, f.db, f.blockchainID, first)
	f.confirmAt(t, 42)
	if err := f.store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the Tron withdrawal: %v", err)
	}
	f.rewind(t, first.Block)
}

// A Tron success that moved nothing is a failure through every reorg; the receipt's success alone never confirms it.
func TestATronPayoutThatMovedNothingKeepsThatOutcomeThroughAReorg(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, first, again string
		charged, after     string
	}{
		{"moved nothing, then nothing again", "0", "0", "0.765",
			"failed/protocol_execution_failed cases=1/1 frozen=0 confirmed=0 failed=1"},
		{"paid, then moved nothing", "2500000", "0", "0.765",
			"failed/protocol_execution_failed cases=1/1 frozen=0 confirmed=1 failed=1"},
		{"moved nothing, then paid", "0", "2500000", "3.265",
			"confirmed/- cases=1/1 frozen=0 confirmed=1 failed=1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedTronNetwork(t)
			settleTronPayoutMoving(t, &f, test.first)
			writeAsScanner(t, f.db, f.blockchainID, f.payoutMovingAt(t, 70, 765_000, true, test.again))
			f.confirmAt(t, 70)

			if got := flippedPayout(t, f.db, f.withdrawalID); got != test.after {
				t.Fatalf("the re-included payout is %q, want %q", got, test.after)
			}
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.charged {
				t.Fatalf("the re-included payout charges %s, want %s", charged, test.charged)
			}
		})
	}
}

// Re-included and not yet confirmed, a success that moved nothing did not land the other way: its case waits.
func TestASettledPayoutReincludedMovingNothingKeepsItsCase(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	settleTronPayoutMoving(t, &f, "0")
	writeAsScanner(t, f.db, f.blockchainID, f.payoutMovingAt(t, 70, 765_000, true, "0"))

	var caseID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM outbound_canonical_reorg_cases WHERE withdrawal_id = ?`,
		f.withdrawalID).Row().Scan(&caseID); err != nil {
		t.Fatal(err)
	}
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_, err = ops.SupersedeReorgCase(t.Context(), runtime, ops.SupersedeReorgCaseRequest{
			CaseID: caseID, Operator: "owner@example.test", Reason: "re-included",
		})
	})
	testutil.RequireRefusal(t, err, "23514", "a settled payout's reorg case ends only when its transaction "+
		"confirms again", "end the case of a failed payout re-included the way it failed")
}
