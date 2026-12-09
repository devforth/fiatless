package confirmationworker

import (
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/shopspring/decimal"
)

// After a restore a transfer the restored database never signed may be a payout recovery-match-payout settles: the
// treasury branch posts nothing while the recovery is open, so the ledger takes it once, either way.
func TestTheTreasuryBranchPostsNothingWhileARecoveryIsOpen(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "100"},
	}})
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)

	accept := testutil.OpenRecoveryHold(t, f.db)
	spend, _ := f.record(t, treasuryTransaction{position: 30, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-10"},
		{address: f.network.foreign, amount: "10"},
		{address: f.network.treasury, amount: "-1.1", fee: true},
	}})
	f.drain(t)
	if got := f.posted(t, spend); len(got) != 0 {
		t.Fatalf("the branch posted %q during the recovery", got)
	}
	if incidents := f.incidents(t); len(incidents) != 0 {
		t.Fatalf("the branch raised %+v during the recovery", incidents)
	}

	accept()
	f.drain(t)
	if got, want := f.posted(t, spend), []string{
		f.network.treasury + " debit 10", f.network.treasury + " debit 1.1",
	}; !slices.Equal(got, want) {
		t.Fatalf("postings after the recovery = %q, want %q", got, want)
	}
	if incidents := f.incidents(t); len(incidents) != 1 || incidents[0].TransactionID != spend ||
		!incidents[0].Amount.Equal(decimal.RequireFromString("-11.1")) {
		t.Fatalf("incidents after the recovery = %+v, want one outside_outflow of -11.1", incidents)
	}
}

// A gate opened during a recovery would read a backlog the branch is holding back as history.
func TestNoTreasuryGateOpensWhileARecoveryIsOpen(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "100"},
	}})
	f.completeHistory(t, 1, f.assetID)
	accept := testutil.OpenRecoveryHold(t, f.db)
	f.drain(t)
	if position, opened := f.gate(t, f.assetID); opened {
		t.Fatalf("the gate opened at %d during the recovery", position)
	}
	accept()
	f.drain(t)
	if _, opened := f.gate(t, f.assetID); !opened {
		t.Fatal("the gate stayed shut after the recovery")
	}
}
