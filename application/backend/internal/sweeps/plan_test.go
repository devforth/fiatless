package sweeps

import (
	"math/big"
	"testing"
)

func units(value int64) *big.Int { return big.NewInt(value) }

// The rule every family's plan row is checked against: ceiling = retain + fee + amount, an amount at the minimum is
// below it, and a fee another account pays (Solana's treasury, a token's native) is no term at all.
func TestTheAmountRuleConservesTheCeiling(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name                     string
		ceiling, minimum, retain int64
		fee                      *big.Int
		wantVerdict              Verdict
		wantAmount               int64
	}{
		{"an empty wallet", 0, 10, 0, units(5), VerdictZeroBalance, 0},
		{"one above the minimum after retain and fee", 116, 10, 100, units(5), VerdictTransfer, 11},
		{"exactly the minimum after retain and fee", 115, 10, 100, units(5), VerdictBelowThreshold, 0},
		{"a fee that takes it below", 112, 10, 100, units(5), VerdictBelowThreshold, 0},
		{"a retain above the balance", 50, 1, 100, nil, VerdictBelowThreshold, 0},
		{"a fee the source does not pay", 116, 10, 100, nil, VerdictTransfer, 16},
	} {
		verdict, amount := Amount(units(c.ceiling), units(c.minimum), units(c.retain), c.fee)
		if verdict != c.wantVerdict || amount.Cmp(units(c.wantAmount)) != 0 {
			t.Fatalf("%s: %s of %s, want %s of %d", c.name, verdict, amount, c.wantVerdict, c.wantAmount)
		}
		if verdict != VerdictTransfer {
			continue
		}
		spent := new(big.Int).Add(units(c.retain), amount)
		if c.fee != nil {
			spent.Add(spent, c.fee)
		}
		if spent.Cmp(units(c.ceiling)) != 0 {
			t.Fatalf("%s: retain, fee and amount spend %s of a %d ceiling", c.name, spent, c.ceiling)
		}
	}
}

// A balance at or below its minimum after retain asks the node nothing.
func TestOnlyABalanceAboveItsMinimumIsPriced(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		ceiling, minimum, retain int64
		want                     bool
	}{
		{0, 0, 0, false}, {110, 10, 100, false}, {111, 10, 100, true}, {50, 1, 100, false},
	} {
		if got := NeedsFee(units(c.ceiling), units(c.minimum), units(c.retain)); got != c.want {
			t.Fatalf("ceiling %d, minimum %d, retain %d: priced %t, want %t", c.ceiling, c.minimum, c.retain, got, c.want)
		}
	}
}

// The treasury tops a token's source up by what its native lacks for the token leg's fee ceiling, never more.
func TestTheTopUpIsWhatTheSourceLacksForItsTokenLeg(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ tokenFee, native, want int64 }{
		{100, 0, 100}, {100, 30, 70}, {100, 99, 1}, {100, 100, 0}, {100, 150, 0},
	} {
		if got := TopUpShortfall(units(c.tokenFee), units(c.native)); got.Cmp(units(c.want)) != 0 {
			t.Fatalf("a %d fee over %d native tops up %s, want %d", c.tokenFee, c.native, got, c.want)
		}
	}
}

// A wrong zero here silently skips a funded wallet, so every boundary is asserted.
func TestHeadCovers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		head, confirmed *big.Int
		want            bool
	}{
		{"head above confirmed is a later deposit", units(500), units(100), true},
		{"head equal to confirmed", units(100), units(100), true},
		{"head below confirmed cannot happen under the address lane mutex", units(99), units(100), false},
		{"negative head", units(-1), units(0), false},
		{"negative confirmed", units(0), units(-1), false},
		{"nil head", nil, units(0), false},
		{"nil confirmed", units(0), nil, false},
	} {
		if got := HeadCovers(tc.head, tc.confirmed); got != tc.want {
			t.Fatalf("%s: HeadCovers(%v, %v) = %v, want %v", tc.name, tc.head, tc.confirmed, got, tc.want)
		}
	}
}

// The EVM ceiling: the lower of what the ledger confirmed and what the node holds at the block.
func TestTheCeilingIsTheLowerReading(t *testing.T) {
	t.Parallel()
	left, right := units(7), units(5)
	if got := Lower(left, right); got.Cmp(right) != 0 || Lower(right, left).Cmp(right) != 0 {
		t.Fatalf("the lower of 7 and 5 is %s", got)
	}
	if got := Lower(left, right); got == right {
		t.Fatal("the ceiling aliases a reading it was read from")
	}
}
