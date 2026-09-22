package bitcoinutxo

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/pkg/blockchains/bitcoin/txsize"
)

// coin is one deposit-address UTXO. It reuses selection_test.go's script helper
// so the size arithmetic here is measured against the same script
// classification production runs on.
func coin(seed byte, sats int64) Candidate {
	return Candidate{
		ID: uuid.New(), TxID: "0x" + strings.Repeat("ab", 32),
		Vout: uint32(seed), Address: "tb1qdeposit", ScriptPubKey: p2wpkhScript(seed),
		AmountSat: sats,
	}
}

// TestAConsolidationTakesItsFeeOutOfTheSweptTotal is the property that separates
// this from Select: there is no promise to deliver a specific amount, so the fee
// is subtracted rather than added.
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
	// The output is the total minus the fee, and the fee is the rate times the
	// size of exactly this transaction — computed here independently.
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

// TestASweepThatCannotPayForItselfWaits. Fragmented dust becomes worth sweeping
// when the fee rate falls or more coins arrive, so this is a wait, not a
// failure — and it must not be confused with insufficient funds, which a
// consolidation cannot have.
func TestASweepThatCannotPayForItselfWaits(t *testing.T) {
	treasury := p2wpkhScript(9)
	// One small coin at a punishing rate: the fee exceeds what it holds.
	if _, err := Consolidate([]Candidate{coin(1, 500)}, treasury, 500, 0); !errors.Is(
		err, ErrNotWorthSweeping) {
		t.Fatalf("got %v, want ErrNotWorthSweeping", err)
	}
}

// TestASweepBelowTheDustLimitIsRefused. An output below dust is not small, it is
// unrelayable — every node drops the transaction and the send reports success.
func TestASweepBelowTheDustLimitIsRefused(t *testing.T) {
	treasury := p2wpkhScript(9)
	dust := txsize.DustLimit(treasury)
	// Sized so the output lands just under the dust limit rather than negative,
	// which would be caught by the earlier arm and prove nothing about this one.
	scripts := [][]byte{p2wpkhScript(1)}
	fee := int64(3 * txsize.TransactionVBytes(scripts, [][]byte{treasury}))
	selection, err := Consolidate([]Candidate{coin(1, fee+dust-1)}, treasury, 3, 0)
	if !errors.Is(err, ErrNotWorthSweeping) {
		t.Fatalf("got (%+v, %v), want ErrNotWorthSweeping", selection, err)
	}
	if !strings.Contains(err.Error(), "dust limit") {
		t.Fatalf("refused with %q, which is not the dust arm", err)
	}
	// One satoshi more and it is exactly at the limit, which is allowed. Without
	// this the test would pass against a Consolidate that refused everything.
	if _, err := Consolidate([]Candidate{coin(1, fee+dust)}, treasury, 3, 0); err != nil {
		t.Fatalf("a sweep exactly at the dust limit was refused: %v", err)
	}
}

// TestTheMinimumIsAPolicyFloorAboveDust.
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
		// None of these may be ErrNotWorthSweeping, which the lane reads as
		// "wait": no amount of waiting fixes a missing script or a zero rate.
		_, err := test.run()
		if err == nil || !strings.Contains(err.Error(), test.want) ||
			errors.Is(err, ErrNotWorthSweeping) {
			t.Fatalf("%s: err = %v, want %q", test.name, err, test.want)
		}
	}
}

// TestADuplicateOutpointIsRefused. Two rows naming one coin would let the
// arithmetic count the same satoshis twice, and the signed transaction would
// then be short by that amount — paid to a miner.
func TestADuplicateOutpointIsRefused(t *testing.T) {
	treasury := p2wpkhScript(9)
	duplicate := coin(1, 400_000)
	_, err := Consolidate([]Candidate{duplicate, duplicate}, treasury, 10, 0)
	if err == nil ||
		!strings.Contains(err.Error(), duplicate.Outpoint()+" appears twice") {
		t.Fatalf("a duplicated outpoint gave %v, want the repeated-outpoint refusal", err)
	}
}
