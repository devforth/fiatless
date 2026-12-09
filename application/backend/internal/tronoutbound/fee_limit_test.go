package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
)

// Tron mainnet through TronGrid: USDT on 2026-11-12 at energy factor 34000 (2026-11-15), USDD on 2026-11-15 at 0; a
// transfer into a holder, and into an address that holds none. Neither calls another contract.
const usdtFactor = 34_000

var (
	usdtIntoHolder    = Energy{Used: 64_285, Penalty: 49_635}
	usdtIntoNewHolder = Energy{Used: 130_285, Penalty: 100_635}
	usddIntoHolder    = Energy{Used: 12_723}
	usddIntoNewHolder = Energy{Used: 27_723}
)

func pricedAt(energyPerUnit int64) FeePrices {
	prices := stubPrices
	prices.EnergyPerUnit = energyPerUnit
	return prices
}

// USDT sits at the highest factor: its base there, a 64th for a nested call's share, at the day's price.
func TestATronTokenPayoutSignsANewHoldersEnergyAtTodaysPrice(t *testing.T) {
	for price, want := range map[int64]int64{
		// 29,650 base energy at 4.4 is 130,460, and 2,039 more is 132,499.
		100: 132_499 * 100,
		// 2024-09-19 to 2025-08-29: past the 15 TRX default, which then burned and failed.
		210: 132_499 * 210,
	} {
		limit, err := TRC20FeeLimitSun(pricedAt(price), usdtFactor, usdtIntoHolder, &usdtIntoNewHolder)
		if err != nil || limit.Int64() != want {
			t.Fatalf("at %d sun the fee limit is %v (%v), want %d", price, limit, err, want)
		}
	}
	// The dearer of the two, whichever simulation it came from.
	limit, err := TRC20FeeLimitSun(pricedAt(100), usdtFactor, usdtIntoNewHolder, &usdtIntoHolder)
	if err != nil || limit.Int64() != 132_499*100 {
		t.Fatalf("the destination's dearer simulation gives %v (%v), want %d", limit, err, 132_499*100)
	}
}

// A token below the highest factor reaches one period's rise at most before its payout expires: USDD at 0 signs 1.2
// of its energy, where 4.4 would have it wait past 121 sun and the 15 TRX signed before paid it up to 541.
func TestATokenBelowTheHighestFactorSignsOnlyOnePeriodsRise(t *testing.T) {
	t.Parallel()
	foreign := usddIntoNewHolder
	foreign.Foreign = true
	lowered := pricedAt(100)
	lowered.EnergyMaxFactor = 20_000
	for name, test := range map[string]struct {
		prices         FeePrices
		factor         int64
		own, newHolder Energy
		want           int64
	}{
		// 27,723 at 1.2 is 33,268, and 520 more.
		"USDD at factor 0": {pricedAt(210), 0, usddIntoHolder, usddIntoNewHolder, 33_788 * 210},
		// A call into another contract runs at that contract's factor, which no read gave: 121,982 and 1,906 more.
		"a call elsewhere": {pricedAt(210), 0, usddIntoHolder, foreign, 123_888 * 210},
		// A read below what the simulation was charged is stale.
		"a stale read": {pricedAt(100), 0, usdtIntoHolder, usdtIntoNewHolder, 132_499 * 100},
		// Governance lowering the highest factor does not lower a token already above it before it decays.
		"a highest factor lowered": {lowered, usdtFactor, usdtIntoHolder, usdtIntoNewHolder, 132_499 * 100},
	} {
		if limit, err := TRC20FeeLimitSun(test.prices, test.factor, test.own, &test.newHolder); err != nil ||
			limit.Int64() != test.want {
			t.Fatalf("%s: the fee limit is %v (%v), want %d", name, limit, err, test.want)
		}
	}
}

// What java-tron's VM.play charges a run of opcodes at a factor: each opcode's penalty is floored.
func charged(base []int64, factor int64) Energy {
	var energy Energy
	for _, op := range base {
		total := op * (10_000 + factor) / 10_000
		energy.Used += total
		energy.Penalty += total - op
	}
	return energy
}

// A rise read off energy_used undercounts the opcodes whose penalty floored to nothing; the base at the factor the
// opcodes can reach covers the next period at every factor a token can stand at, read, read stale or not readable.
func TestTheFeeLimitCoversTheNextMaintenancePeriodAtEveryFactor(t *testing.T) {
	t.Parallel()
	ops := func(writes ...int64) []int64 {
		return append(slices.Repeat([]int64{3}, 1_500), writes...)
	}
	holder, newHolder := ops(5_000, 5_000), ops(5_000, 20_000)
	prices := pricedAt(100)
	undercounted := false
	for factor := int64(0); factor <= prices.EnergyMaxFactor; factor += 250 {
		// ContractStateCapsule.catchUpToCycle: one rise at most, capped at the highest factor.
		next := min(prices.EnergyMaxFactor,
			(factor+10_000)*(10_000+prices.EnergyIncreaseFactor)/10_000-10_000)
		own, held := charged(holder, factor), charged(newHolder, factor)
		elsewhere := held
		elsewhere.Foreign = true
		burns := charged(newHolder, next).Used * prices.EnergyPerUnit
		for name, read := range map[string]struct {
			factor int64
			held   Energy
		}{"read": {factor, held}, "read stale": {0, held}, "run elsewhere": {factor, elsewhere}} {
			limit, err := TRC20FeeLimitSun(prices, read.factor, own, &read.held)
			if err != nil {
				t.Fatal(err)
			}
			if limit.Int64() < burns {
				t.Fatalf("at factor %d %s, the fee limit %s is below the %d the next period burns", factor, name,
					limit, burns)
			}
		}
		naive := (held.Used*(10_000+prices.EnergyIncreaseFactor) + 9_999) / 10_000
		undercounted = undercounted || naive < charged(newHolder, next).Used
	}
	if !undercounted {
		t.Fatal("premise: energy_used times the rise covered every factor, so this test proves nothing")
	}
}

// One more write from zero at the factor the token's opcodes can reach, here also above a highest factor governance
// lowered, or at a factor no read gave.
func TestATokenThatRefusesANewHolderSignsOneMoreWriteFromZero(t *testing.T) {
	t.Parallel()
	own := Energy{Used: 40_000, Penalty: 30_000}
	elsewhere := own
	elsewhere.Foreign = true
	for name, test := range map[string]struct {
		maxFactor, factor int64
		own               Energy
		want              int64
	}{
		// 10,000 base at 4.4 is 44,000, plus 15,000 at 4.4, and a 64th: 111,719.
		"rising to the highest": {34_000, 30_000, own, 111_719 * 100},
		// The token charges 3.0 against a highest of 2.0: 40,000 used, 60,000 more, and a 64th.
		"above a lowered highest": {20_000, 30_000, own, 101_563 * 100},
		"run elsewhere":           {20_000, 0, elsewhere, 101_563 * 100},
		// USDD's 12,723 at 1.2 is 15,268, 15,000 more is 18,000, and a 64th: its new holder's own figure.
		"USDD at factor 0": {34_000, 0, usddIntoHolder, 33_788 * 100},
	} {
		prices := pricedAt(100)
		prices.EnergyMaxFactor = test.maxFactor
		limit, err := TRC20FeeLimitSun(prices, test.factor, test.own, nil)
		if err != nil || limit.Int64() != test.want {
			t.Fatalf("%s: the fee limit is %v (%v), want %d", name, limit, err, test.want)
		}
	}
}

// A direct caller's fee limit the hold cannot cover beside its bandwidth is refused before anything is written.
func TestAFeeLimitTheHoldCannotCoverIsNeverSigned(t *testing.T) {
	_, err := (&Store{lane: &outbound.Store{}}).PrepareSignedTransaction(context.Background(), Lease{}, stubSigner{},
		SigningRequest{
			ExpirationAfter: time.Minute, MaximumFeeSun: big.NewInt(15_400_000),
			FeeLimitSun: 15_400_000 - trc20BandwidthCeilingSun + 1,
		})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("a fee limit one sun past the hold's room = %v, want ErrInvalidRequest", err)
	}
}

func TestAFeeLimitIsNeverPricedFromUnusableAnswers(t *testing.T) {
	t.Parallel()
	falling := pricedAt(100)
	falling.EnergyIncreaseFactor = -1
	for name, test := range map[string]struct {
		prices         FeePrices
		factor         int64
		own, newHolder Energy
		refusal        error
	}{
		"no energy used":            {pricedAt(100), 0, Energy{}, usdtIntoNewHolder, errUnusableEnergy},
		"a penalty above the use":   {pricedAt(100), 0, Energy{Used: 10, Penalty: 11}, usdtIntoNewHolder, errUnusableEnergy},
		"a negative penalty":        {pricedAt(100), 0, Energy{Used: 10, Penalty: -1}, usdtIntoNewHolder, errUnusableEnergy},
		"a new holder's empty run":  {pricedAt(100), 0, usdtIntoHolder, Energy{Used: 5, Penalty: 5}, errUnusableEnergy},
		"no energy price":           {pricedAt(0), 0, usdtIntoHolder, usdtIntoNewHolder, errUnusablePrices},
		"a negative highest factor": {FeePrices{EnergyPerUnit: 100, EnergyMaxFactor: -1}, 0, usdtIntoHolder, usdtIntoNewHolder, errUnusablePrices},
		"a negative rise":           {falling, 0, usddIntoHolder, usddIntoNewHolder, errUnusablePrices},
		"a negative token factor":   {pricedAt(100), -1, usddIntoHolder, usddIntoNewHolder, errUnusablePrices},
	} {
		if limit, err := TRC20FeeLimitSun(test.prices, test.factor, test.own, &test.newHolder); !errors.Is(err, test.refusal) {
			t.Fatalf("%s: priced %v (%v), want %v", name, limit, err, test.refusal)
		}
	}
	if _, err := TRC20FeeLimitSun(pricedAt(100), 0, Energy{}, nil); !errors.Is(err, errUnusableEnergy) {
		t.Fatalf("a refused new holder beside an empty run: %v, want the unusable energy refusal", err)
	}
	// A factor no contract can stand at prices past any limit, never past an int64 into a small one.
	limit, err := TRC20FeeLimitSun(pricedAt(100), 1<<62, usddIntoHolder, &usddIntoNewHolder)
	if err != nil || limit.Cmp(big.NewInt(15_000_000)) <= 0 {
		t.Fatalf("a factor of 2^62 priced %v (%v), want far past 15 TRX", limit, err)
	}
}
