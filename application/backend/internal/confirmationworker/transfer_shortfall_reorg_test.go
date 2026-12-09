package confirmationworker

import (
	"errors"
	"strings"
	"testing"

	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A failed payout a reorg re-included as a success its token skimmed: it confirms at what the treasury paid, beside the
// incident naming what the destination lacks, as a first settlement of that transfer would.
func TestAFailedPayoutReincludedShortConfirmsBesideItsIncident(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	first := settleTronPayout(t, &f, 42, 420_000, false)
	metaID, walletID := uuid.New(), uuid.New()
	testutil.SeedCustodyRoot(t, f.db, metaID, f.blockchainID, f.signer.Address())
	testutil.MustExec(t, f.db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, ?, ?, 0, 'm/44''/195''/0''/0/0')`, walletID, f.signer.Address(), metaID)

	f.rewind(t, first.Block)
	again := f.payoutAt(t, 70, 765_000, true)
	skimmed := 0
	for event := range again.Events {
		for index, effect := range again.Events[event].Effects {
			if effect.Address != f.signer.Address() && effect.Amount.Coefficient().Sign() > 0 {
				again.Events[event].Effects[index].Amount = testutil.MustParseExactAmount("2.4")
				again.Events[event].Effects[index].RawAmount = "2400000"
				skimmed++
			}
		}
	}
	if skimmed != 1 {
		t.Fatalf("premise: skimmed %d credits, want the destination's one", skimmed)
	}
	writeAsScanner(t, f.db, f.blockchainID, again)
	f.confirmAt(t, 70)

	if got := flippedPayout(t, f.db, f.withdrawalID); got != "confirmed/- cases=1/1 frozen=0 confirmed=1 failed=1" {
		t.Fatalf("the re-included payout is %q", got)
	}
	if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != "3.265" {
		t.Fatalf("the re-included payout charges %s, want the 2.5 the treasury paid and the 0.765 fee", charged)
	}
	var incident string
	if err := f.db.Raw(`
		SELECT string_agg(kind || ' ' || trim_scale(amount)::text || ' at ' || wallet_id::text, ',')
		  FROM treasury_incidents WHERE chain_transaction_id = ?`, f.transactionID).Scan(&incident).Error; err != nil {
		t.Fatal(err)
	}
	if want := "transfer_shortfall -0.1 at " + walletID.String(); incident != want {
		t.Fatalf("incidents = %q, want %q", incident, want)
	}
}

// A failed payout a reorg re-included as a success whose transfer is neither paid nor short: refused every cycle, its
// case open, until an operator rules; the next cycle settles it as ruled and ends the case.
func TestAFailedPayoutReincludedUnclearSettlesOnlyAsRuled(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ outcome, after, charged string }{
		{"delivered", "confirmed/- cases=1/1 frozen=0 confirmed=1 failed=1", "3.265"},
		{"failed", "failed/protocol_execution_failed cases=1/1 frozen=0 confirmed=0 failed=1", "0.765"},
	} {
		t.Run(test.outcome, func(t *testing.T) {
			f := seedTronNetwork(t)
			settleTronPayoutMoving(t, &f, "0")
			// 2.4 of the payout's 2.5 left the treasury and reached the destination.
			writeAsScanner(t, f.db, f.blockchainID, f.payoutMovingAt(t, 70, 765_000, true, "2400000"))
			testutil.MoveCheckpoint(t, f.db, f.blockchainID, chaintron.Stream, 70)
			_, required, _ := confirmationPolicyHead(t, f.db, f.blockchainID)
			testutil.BuryCheckpointBlock(t, f.db, f.blockchainID, chaintron.Stream, int64(required))
			for pass := 0; pass < 2; pass++ {
				_, err := drainAsRuntime(t, f.db, f.blockchainID, chaintron.Stream)
				var parked *TransactionError
				if !errors.As(err, &parked) || parked.TransactionID != f.transactionID || !strings.Contains(err.Error(),
					"Tron principal settlement requires exact canonical paired transfer effects") {
					t.Fatalf("pass %d = %v, want the re-inclusion parked on its unclear transfer", pass, err)
				}
			}
			if got := flippedPayout(t, f.db, f.withdrawalID); got !=
				"failed/protocol_execution_failed cases=0/1 frozen=1 confirmed=0 failed=1" {
				t.Fatalf("the refused payout is %q, want it failed with its case open", got)
			}

			if ruled, err := ruleAsRuntime(t, f, test.outcome); err != nil || ruled.Movement != "unclear" ||
				ruled.ChainTransactionID != f.transactionID {
				t.Fatalf("rule = %+v, %v; want the re-inclusion ruled", ruled, err)
			}
			if _, err := drainAsRuntime(t, f.db, f.blockchainID, chaintron.Stream); err != nil {
				t.Fatalf("drain as ruled: %v", err)
			}
			if got := flippedPayout(t, f.db, f.withdrawalID); got != test.after {
				t.Fatalf("the ruled payout is %q, want %q", got, test.after)
			}
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.charged {
				t.Fatalf("the ruled payout charges %s, want %s", charged, test.charged)
			}
			_, err := ruleAsRuntime(t, f, "delivered")
			testutil.RequireRefusal(t, err, "23514", rulingRefused, "rule a payout whose reorg case ended")
		})
	}
}

// A confirmed payout back on chain keeps its settlement without one, so its case takes no ruling.
func TestTheSettlementDoorLeavesAConfirmedPayoutsReopenedCase(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	settleTronPayoutMoving(t, &f, "2500000")
	writeAsScanner(t, f.db, f.blockchainID, f.payoutMovingAt(t, 70, 765_000, true, "2400000"))
	_, err := ruleAsRuntime(t, f, "failed")
	testutil.RequireRefusal(t, err, "23514", rulingRefused, "rule a confirmed payout's re-inclusion")
}

const rulingRefused = "a settlement ruling needs a refused payout's own landed transaction and its audit event"

// The settlement door, as the role the CLI runs as.
func ruleAsRuntime(t *testing.T, f tronReorgFixture, outcome string) (ops.RuledSettlement, error) {
	t.Helper()
	var (
		ruled ops.RuledSettlement
		err   error
	)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		ruled, err = ops.RuleSettlement(t.Context(), runtime, ops.RuleSettlementRequest{
			WithdrawalID: f.withdrawalID, Outcome: outcome, Operator: "operator@example.test",
			Reason: "Tronscan shows the re-included transfer",
		})
	})
	return ruled, err
}
