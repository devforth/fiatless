package sweeps

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A balance verdict holds a wallet as long as it had been still, but never past a week of quiet
// periods; a fee verdict holds one quiet period, however still the wallet. Every wallet has been still for 30 days: the
// balance verdict 2 days old holds, the one 8 days old and the fee's just over an hour old are read again.
func TestABalanceVerdictHoldsAsLongAsTheWalletWasStillUpToAWeek(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, evmPlannerSeed())
	f.sweepOnly(t, f.native)
	recent, _ := f.wallet(t)
	old, _ := f.wallet(t)
	capped, _ := f.wallet(t)
	testutil.WithTriggersDisabled(t, f.db, "deposit_wallets", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE deposit_wallets SET created_at = now() - interval '30 days'
			WHERE blockchain_id = ?`, f.network)
	})
	// Its validation trigger stamps updated_at on every update, as it does for a person's change.
	testutil.WithTriggersDisabled(t, f.db, "chain_sweep_policies", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_sweep_policies SET created_at = now() - interval '30 days',
			updated_at = now() - interval '30 days' WHERE blockchain_id = ?`, f.network)
	})
	for wallet, row := range map[uuid.UUID]struct {
		verdict Verdict
		age     string
	}{recent: {VerdictZeroBalance, "2 days"}, old: {VerdictZeroBalance, "8 days"},
		capped: {VerdictFeeAboveCap, "61 minutes"}} {
		testutil.MustExec(t, f.db, `INSERT INTO sweep_verdicts (deposit_wallet_id, chain_asset_id, verdict, decided_at)
			VALUES (?, ?, ?, now() - ?::interval)`, wallet, f.native, string(row.verdict), row.age)
	}
	node := newPlannerEVMNode(f.seed.treasury)
	// Automatic: Sweep now would price the fee verdict again whatever its age.
	f.tick(t, f.evmFamily(node))
	if node.reads != 2 || f.verdict(t, capped, f.native) != string(VerdictZeroBalance) {
		t.Fatalf("verdicts on wallets still for 30 days: %d reads and the fee's is %q, want the 8-day balance and the "+
			"61-minute fee read again", node.reads, f.verdict(t, capped, f.native))
	}
	outcome, err := f.planner(t, f.evmFamily(node)).RunNow(context.Background(), f.network)
	if err != nil || node.reads != 2 || outcome.Reasons[ReasonBelowMinimum] != 3 {
		t.Fatalf("Sweep now over the same wallets: %+v (%v) after %d reads, want all held below the minimum and no read more",
			outcome, err, node.reads)
	}
}

// A node's error is logged: a provider URL in it is cut to its host, since its path may carry a key.
func TestANodeErrorNeverPrintsTheProvidersPath(t *testing.T) {
	t.Parallel()
	err := &NodeError{Cause: errors.New(`Post "https://node.example/v3/secret-key": dial tcp: refused`)}
	if text := err.Error(); strings.Contains(text, "secret-key") || !strings.Contains(text, "https://node.example") {
		t.Fatalf("a node error printed %q", text)
	}
}
