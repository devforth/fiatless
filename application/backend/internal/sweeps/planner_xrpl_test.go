package sweeps

import (
	"context"
	"testing"
)

// XRPL answers without a row: an address nobody funded holds nothing (XRPL-07), and a treasury that requires a
// destination tag refuses every consolidation, which carries none; neither charges anything.
func TestXRPLAnswersAnUnfundedAddressAndATreasuryThatRefuses(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, xrplPlannerSeed())
	unfunded, _ := f.wallet(t, f.native)
	funded, fundedAddress := f.wallet(t, f.native)
	f.credit(t, funded, f.native, "25")
	source := XRPLAccount{BalanceDrops: 25_000_000, ReserveBaseDrops: 1_000_000, ReserveIncrementDrops: 200_000}
	node := &plannerXRPLNode{reference: f.seed.reference, accounts: map[string]XRPLAccount{
		fundedAddress: source, f.seed.treasury: {BalanceDrops: 50_000_000, Flags: 0x00020000}}}
	if err := f.planner(t, f.xrplFamily(node)).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if empty, refused := f.verdict(t, unfunded, f.native), f.verdict(t, funded, f.native); empty !=
		string(VerdictZeroBalance) || refused != string(VerdictTreasuryRefuses) || len(f.rows(t)) != 0 {
		t.Fatalf("an unfunded address answered %q, a refusing treasury %q, rows %+v", empty, refused, f.rows(t))
	}
}
