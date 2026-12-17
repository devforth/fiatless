package bitcoinutxo

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/txsize"
)

func coin(seed byte, sats int64) Candidate {
	return Candidate{
		ID: uuid.New(), TxID: strings.Repeat("ab", 32),
		Vout: uint32(seed), Address: "tb1qdeposit", ScriptPubKey: p2wpkhScript(seed),
		AmountSat: sats,
	}
}

func TestAConsolidationTakesItsFeeOutOfTheSweptTotal(t *testing.T) {
	coins := []Candidate{coin(1, 400_000), coin(2, 600_000)}
	treasury := p2wpkhScript(9)

	selection, err := Consolidate(coins, treasury, 10, 0)
	if err != nil {
		t.Fatalf("consolidate: %v", err)
	}
	if selection.InputSat != 1_000_000 {
		t.Fatalf("inputs = %d, want 1000000", selection.InputSat)
	}
	if selection.ChangeSat != 0 {
		t.Fatalf("a consolidation produced %d sat of change; it must have none",
			selection.ChangeSat)
	}
	scripts := [][]byte{coins[0].ScriptPubKey, coins[1].ScriptPubKey}
	wantFee := int64(10 * txsize.TransactionVBytes(scripts, [][]byte{treasury}))
	if selection.FeeSat != wantFee {
		t.Fatalf("fee = %d, want %d", selection.FeeSat, wantFee)
	}
	if got := selection.InputSat - selection.FeeSat; got != 1_000_000-wantFee {
		t.Fatalf("the treasury would receive %d, want %d", got, 1_000_000-wantFee)
	}
	if len(selection.Coins) != 2 {
		t.Fatalf("swept %d coins, want both", len(selection.Coins))
	}
}

func TestASweepThatCannotPayForItselfWaits(t *testing.T) {
	treasury := p2wpkhScript(9)
	if _, err := Consolidate([]Candidate{coin(1, 500)}, treasury, 500, 0); !errors.Is(
		err, ErrNotWorthSweeping) {
		t.Fatalf("got %v, want ErrNotWorthSweeping", err)
	}
}

func TestASweepBelowTheDustLimitIsRefused(t *testing.T) {
	treasury := p2wpkhScript(9)
	dust := txsize.DustLimit(treasury)
	// Just under dust, not negative: a negative output is refused by an earlier arm.
	// 2 sat/vB keeps the fee under the dust-sized principal, so only the dust arm decides.
	scripts := [][]byte{p2wpkhScript(1)}
	fee := int64(2 * txsize.TransactionVBytes(scripts, [][]byte{treasury}))
	selection, err := Consolidate([]Candidate{coin(1, fee+dust-1)}, treasury, 2, 0)
	if !errors.Is(err, ErrNotWorthSweeping) {
		t.Fatalf("got (%+v, %v), want ErrNotWorthSweeping", selection, err)
	}
	if !strings.Contains(err.Error(), "dust limit") {
		t.Fatalf("refused with %q, which is not the dust arm", err)
	}
	// Inclusive boundary: without it a Consolidate that refused everything would pass.
	if _, err := Consolidate([]Candidate{coin(1, fee+dust)}, treasury, 2, 0); err != nil {
		t.Fatalf("a sweep exactly at the dust limit was refused: %v", err)
	}
}

// The schema refuses a fee at or above the principal; as a wait it spends no attempt.
func TestASweepWhoseFeeIsNoSmallerThanItsPrincipalWaits(t *testing.T) {
	treasury := p2wpkhScript(9)
	fee := int64(10 * txsize.TransactionVBytes([][]byte{p2wpkhScript(1)}, [][]byte{treasury}))
	selection, err := Consolidate([]Candidate{coin(1, 2*fee)}, treasury, 10, 0)
	if !errors.Is(err, ErrNotWorthSweeping) || !strings.Contains(err.Error(), "fee to move") {
		t.Fatalf("a %d sat fee to move %d sat gave (%+v, %v), want the fee arm's ErrNotWorthSweeping",
			fee, fee, selection, err)
	}
	if _, err := Consolidate([]Candidate{coin(1, 2*fee+1)}, treasury, 10, 0); err != nil {
		t.Fatalf("a fee one sat under the principal was refused: %v", err)
	}
}

func TestTheMinimumIsAPolicyFloorAboveDust(t *testing.T) {
	treasury := p2wpkhScript(9)
	coins := []Candidate{coin(1, 400_000), coin(2, 600_000)}
	if _, err := Consolidate(coins, treasury, 10, 5_000_000); !errors.Is(
		err, ErrNotWorthSweeping) {
		t.Fatalf("got %v, want ErrNotWorthSweeping", err)
	}
	if _, err := Consolidate(coins, treasury, 10, 900_000); err != nil {
		t.Fatalf("a sweep above the minimum was refused: %v", err)
	}
}

func TestConsolidateRefusesUnusableInput(t *testing.T) {
	treasury := p2wpkhScript(9)
	good := []Candidate{coin(1, 400_000)}
	const badRate = "bitcoin consolidation fee rate must be positive"
	for _, test := range []struct {
		name string
		run  func() (Selection, error)
		want string
	}{
		{
			name: "no coins",
			run:  func() (Selection, error) { return Consolidate(nil, treasury, 10, 0) },
			want: "no coins offered",
		},
		{
			name: "no script",
			run:  func() (Selection, error) { return Consolidate(good, nil, 10, 0) },
			want: "bitcoin consolidation requires a treasury script",
		},
		{
			name: "zero rate",
			run:  func() (Selection, error) { return Consolidate(good, treasury, 0, 0) },
			want: badRate,
		},
		{
			name: "negative rate",
			run:  func() (Selection, error) { return Consolidate(good, treasury, -1, 0) },
			want: badRate,
		},
		{
			name: "negative min",
			run:  func() (Selection, error) { return Consolidate(good, treasury, 10, -1) },
			want: "bitcoin consolidation minimum must not be negative",
		},
		{
			name: "too many coins",
			run: func() (Selection, error) {
				many := make([]Candidate, maxSelectedInputs+1)
				for index := range many {
					many[index] = coin(byte(index%251), 100_000)
					many[index].Vout = uint32(index)
				}
				return Consolidate(many, treasury, 10, 0)
			},
			want: ErrTooManyInputs.Error(),
		},
	} {
		// Not ErrNotWorthSweeping: the lane waits on that, and waiting never fixes these.
		_, err := test.run()
		if err == nil || !strings.Contains(err.Error(), test.want) ||
			errors.Is(err, ErrNotWorthSweeping) {
			t.Fatalf("%s: err = %v, want %q", test.name, err, test.want)
		}
	}
}

// Exactly its input fee is not enough: such a coin adds nothing to the treasury.
func TestACoinWorthNoMoreThanItsInputFeeIsLeftOut(t *testing.T) {
	cost := int64(10 * txsize.InputVBytes(p2wpkhScript(1)))
	kept := worthSpending([]Candidate{coin(1, cost), coin(2, cost+1)}, 10)
	if len(kept) != 1 || kept[0].AmountSat != cost+1 {
		t.Fatalf("kept %+v, want only the coin one sat above its %d sat input fee", kept, cost)
	}
}

func TestADuplicateOutpointIsRefused(t *testing.T) {
	treasury := p2wpkhScript(9)
	duplicate := coin(1, 400_000)
	_, err := Consolidate([]Candidate{duplicate, duplicate}, treasury, 10, 0)
	if err == nil ||
		!strings.Contains(err.Error(), duplicate.Outpoint()+" appears twice") {
		t.Fatalf("a duplicated outpoint gave %v, want the repeated-outpoint refusal", err)
	}
}
