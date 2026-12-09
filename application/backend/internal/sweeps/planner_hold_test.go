package sweeps

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// DES-161's bounds: a balance verdict holds a wallet as long as it had been still, but never past a week of quiet
// periods. Both wallets have been still for 30 days; one verdict is 2 days old (held), the other 8 (read again).
func TestABalanceVerdictHoldsAsLongAsTheWalletWasStillUpToAWeek(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, evmPlannerSeed())
	recent, _ := f.wallet(t, f.native)
	old, _ := f.wallet(t, f.native)
	testutil.WithTriggersDisabled(t, f.db, "deposit_wallet_requested_assets", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE deposit_wallet_requested_assets SET created_at = now() - interval '30 days'
			WHERE blockchain_id = ?`, f.network)
	})
	// Its validation trigger stamps updated_at on every update, as it does for a person's change.
	testutil.WithTriggersDisabled(t, f.db, "chain_sweep_policies", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_sweep_policies SET created_at = now() - interval '30 days',
			updated_at = now() - interval '30 days' WHERE blockchain_id = ?`, f.network)
	})
	for wallet, age := range map[string]string{recent.String(): "2 days", old.String(): "8 days"} {
		testutil.MustExec(t, f.db, `INSERT INTO sweep_verdicts (deposit_wallet_id, chain_asset_id, verdict, decided_at)
			VALUES (?::uuid, ?, 'zero_balance', now() - ?::interval)`, wallet, f.native, age)
	}
	node := newPlannerEVMNode(f.seed.treasury)
	outcome, err := f.planner(t, f.evmFamily(node)).RunNow(context.Background(), f.network)
	if err != nil || node.reads != 1 || outcome.Reasons[ReasonBelowMinimum] != 2 {
		t.Fatalf("verdicts 2 and 8 days old on wallets still for 30: %+v (%v) after %d reads, want the older read",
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
