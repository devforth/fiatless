// Package bitcoinutxo is Bitcoin's durable outpoint reservation lane: what the
// nonce lane is on an account-model chain. Two transactions spending the same
// outpoint are mutually exclusive on chain, so signing both produces a
// withdrawal that can never settle. The durable invariants live in the schema
// (outpoint unique per network, at most one reservation pointer per coin, and
// a deferred constraint trigger checking the reservation's totals against its
// coins at commit); this package holds no safety property the database does
// not also hold. It never sees a private key.
package bitcoinutxo

import (
	"errors"
	"fmt"
	"sort"

	"fiatless/pkg/blockchains/bitcoin/txsize"

	"github.com/google/uuid"
)

// maxSupplySat is 21 million BTC. It bounds every amount this package handles so
// a corrupt row is refused rather than summed into a nonsensical total.
const maxSupplySat int64 = 2_100_000_000_000_000

// maxSelectedInputs bounds one reservation: a standard transaction may not
// exceed 100_000 vbytes, and refusing at a stated limit is a legible operator
// signal (consolidate) rather than a transaction the network declines to relay.
const maxSelectedInputs = 200

var (
	// ErrInsufficientFunds means the candidate set cannot cover the payment plus
	// its fee; the caller should wait or consolidate, not retry immediately.
	ErrInsufficientFunds = errors.New("bitcoin reservation: insufficient available funds")

	// ErrTooManyInputs means funding this payment needs more coins than one
	// standard transaction can carry.
	ErrTooManyInputs = errors.New("bitcoin reservation: payment needs more inputs than one transaction may hold")

	// ErrDustPayment means the payment itself is too small to be a relayable
	// output; waiting changes nothing, so it must not be retried.
	ErrDustPayment = errors.New("bitcoin reservation: payment is below the dust limit for its recipient script")
)

// Candidate is one spendable coin offered to the selector. It carries no key.
type Candidate struct {
	ID           uuid.UUID
	TxID         string
	Vout         uint32
	Address      string
	ScriptPubKey []byte
	AmountSat    int64
}

// Outpoint is the coin's identity on chain.
func (c Candidate) Outpoint() string { return fmt.Sprintf("%s:%d", c.TxID, c.Vout) }

// SelectionRequest describes the payment a selection must fund.
type SelectionRequest struct {
	Candidates []Candidate
	// TargetSat is what must reach the recipient; the fee is computed on top of
	// it, never taken out of it.
	TargetSat          int64
	RecipientScript    []byte
	ChangeScript       []byte
	FeeRateSatPerVByte int64
}

// Selection is a funded set of coins and the arithmetic that justifies it:
// InputSat = TargetSat + FeeSat + ChangeSat, exactly, asserted before return.
type Selection struct {
	Coins     []Candidate
	InputSat  int64
	FeeSat    int64
	ChangeSat int64
}

// HasChange reports whether the transaction carries a change output; false
// also covers a leftover too small to relay, which goes to fee.
func (s Selection) HasChange() bool { return s.ChangeSat > 0 }

// Select chooses coins to fund a payment, largest first, which minimises the
// input count and the fee; the consolidation sweep answers the fragmentation
// it leaves behind.
//
// ponytail: largest-first, O(n) over a bounded candidate window. A
// branch-and-bound selector (Core's) would produce changeless transactions
// more often; swap it in if fee cost or privacy is measured to matter.
func Select(request SelectionRequest) (Selection, error) {
	if err := validateSelectionRequest(request); err != nil {
		return Selection{}, err
	}

	candidates, err := sortedDistinctCandidates(request.Candidates)
	if err != nil {
		return Selection{}, err
	}

	recipientOnly := [][]byte{request.RecipientScript}
	withChange := [][]byte{request.RecipientScript, request.ChangeScript}
	changeDust := txsize.DustLimit(request.ChangeScript)

	inputScripts := make([][]byte, 0, len(candidates))
	selected := make([]Candidate, 0, len(candidates))
	inputSat := int64(0)

	for _, candidate := range candidates {
		if len(selected) == maxSelectedInputs {
			return Selection{}, fmt.Errorf("%w (limit %d)", ErrTooManyInputs, maxSelectedInputs)
		}
		selected = append(selected, candidate)
		inputScripts = append(inputScripts, candidate.ScriptPubKey)
		inputSat += candidate.AmountSat
		if inputSat > maxSupplySat {
			return Selection{}, errors.New("bitcoin reservation: candidate coins exceed the total supply")
		}

		priced, funded, err := price(
			selected, inputScripts, inputSat, request, recipientOnly, withChange, changeDust)
		if err != nil {
			return Selection{}, err
		}
		if funded {
			return priced, nil
		}
	}

	return Selection{}, fmt.Errorf(
		"%w (%d sat available across %d coins, %d sat requested)",
		ErrInsufficientFunds, inputSat, len(selected), request.TargetSat)
}

// Price computes the fee and change for a FIXED set of coins: a retry must
// spend the same outpoints as the attempt before it while the fee may change
// (a fee bump). It shares the arithmetic with Select so the two cannot disagree.
func Price(coins []Candidate, request SelectionRequest) (Selection, error) {
	// The shared validator expects the coins on the request.
	request.Candidates = coins
	if err := validateSelectionRequest(request); err != nil {
		return Selection{}, err
	}
	ordered, err := sortedDistinctCandidates(coins)
	if err != nil {
		return Selection{}, err
	}
	inputScripts := make([][]byte, 0, len(ordered))
	inputSat := int64(0)
	for _, coin := range ordered {
		inputScripts = append(inputScripts, coin.ScriptPubKey)
		inputSat += coin.AmountSat
		if inputSat > maxSupplySat {
			return Selection{}, errors.New("bitcoin pricing: coins exceed the total supply")
		}
	}
	priced, funded, err := price(
		ordered, inputScripts, inputSat, request,
		[][]byte{request.RecipientScript},
		[][]byte{request.RecipientScript, request.ChangeScript},
		txsize.DustLimit(request.ChangeScript))
	if err != nil {
		return Selection{}, err
	}
	if !funded {
		return Selection{}, fmt.Errorf(
			"%w (%d sat held across %d coins cannot cover %d sat plus its fee)",
			ErrInsufficientFunds, inputSat, len(ordered), request.TargetSat)
	}
	return priced, nil
}

// price is the fee-and-change arithmetic for one candidate prefix. The second
// return reports whether these inputs can fund the payment at all.
func price(
	selected []Candidate,
	inputScripts [][]byte,
	inputSat int64,
	request SelectionRequest,
	recipientOnly, withChange [][]byte,
	changeDust int64,
) (Selection, bool, error) {
	// The cheapest form is one output and no change; if that is unaffordable,
	// nothing helps.
	feeWithoutChange := request.FeeRateSatPerVByte *
		int64(txsize.TransactionVBytes(inputScripts, recipientOnly))
	if inputSat < request.TargetSat+feeWithoutChange {
		return Selection{}, false, nil
	}

	// A change output pays for itself and for the input that will one day spend it.
	feeWithChange := request.FeeRateSatPerVByte *
		int64(txsize.TransactionVBytes(inputScripts, withChange))
	change := inputSat - request.TargetSat - feeWithChange
	if change >= changeDust {
		priced, err := finish(selected, inputSat, feeWithChange, change, request.TargetSat)
		return priced, true, err
	}

	// The leftover is dust and goes to miners, so the fee this reservation must
	// cover is the whole remainder, or its totals disagree with the signed transaction.
	priced, err := finish(selected, inputSat, inputSat-request.TargetSat, 0, request.TargetSat)
	return priced, true, err
}

// finish asserts the value identity before handing back a selection; past this
// point a shortfall between inputs and outputs is paid to a miner.
func finish(
	coins []Candidate, inputSat, feeSat, changeSat, targetSat int64,
) (Selection, error) {
	if feeSat < 0 || changeSat < 0 {
		return Selection{}, fmt.Errorf(
			"bitcoin selection produced a negative fee (%d) or change (%d)", feeSat, changeSat)
	}
	if inputSat != targetSat+feeSat+changeSat {
		return Selection{}, fmt.Errorf(
			"bitcoin selection does not balance: %d in, %d target + %d fee + %d change",
			inputSat, targetSat, feeSat, changeSat)
	}
	return Selection{
		Coins: coins, InputSat: inputSat, FeeSat: feeSat, ChangeSat: changeSat,
	}, nil
}

func validateSelectionRequest(request SelectionRequest) error {
	if request.TargetSat <= 0 || request.TargetSat > maxSupplySat {
		return fmt.Errorf(
			"bitcoin selection target must be between 1 and %d sat, got %d",
			maxSupplySat, request.TargetSat)
	}
	// A zero fee rate builds a transaction no node will relay.
	if request.FeeRateSatPerVByte <= 0 {
		return errors.New("bitcoin selection requires a positive fee rate")
	}
	if len(request.RecipientScript) == 0 || len(request.ChangeScript) == 0 {
		return errors.New("bitcoin selection requires a recipient and a change script")
	}
	// The recipient output obeys the same dust rule as change. On Bitcoin a
	// dust payment is unrecoverable: the send is refused and the withdrawal
	// requeues onto the same coins forever, because a signed reservation cannot
	// be released. Refusing before anything is reserved is the cheap point.
	if dust := txsize.DustLimit(request.RecipientScript); request.TargetSat < dust {
		return fmt.Errorf("%w (%d sat, limit %d)", ErrDustPayment, request.TargetSat, dust)
	}
	if len(request.Candidates) == 0 {
		return fmt.Errorf("%w (no candidate coins)", ErrInsufficientFunds)
	}
	return nil
}

// sortedDistinctCandidates orders coins largest first and refuses a repeated
// outpoint: a duplicate means the caller built its list wrongly, and summing
// it twice would make a reservation believe it holds value it does not.
func sortedDistinctCandidates(candidates []Candidate) ([]Candidate, error) {
	seen := make(map[string]struct{}, len(candidates))
	out := make([]Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.ID == uuid.Nil {
			return nil, errors.New("bitcoin selection candidate has no id")
		}
		if candidate.AmountSat <= 0 || candidate.AmountSat > maxSupplySat {
			return nil, fmt.Errorf(
				"bitcoin selection candidate %s has an unusable amount %d",
				candidate.Outpoint(), candidate.AmountSat)
		}
		if len(candidate.ScriptPubKey) == 0 {
			return nil, fmt.Errorf(
				"bitcoin selection candidate %s has no scriptPubKey", candidate.Outpoint())
		}
		outpoint := candidate.Outpoint()
		if _, duplicate := seen[outpoint]; duplicate {
			return nil, fmt.Errorf(
				"bitcoin selection candidate %s appears twice", outpoint)
		}
		seen[outpoint] = struct{}{}
		out = append(out, candidate)
	}
	// Stable, so equal amounts keep their query order (by id) and the same
	// window always yields the same selection.
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].AmountSat > out[j].AmountSat
	})
	return out, nil
}

// ErrNotWorthSweeping means the coins offered cannot pay for their own
// consolidation, or barely can; the right response is to wait, since the fee
// rate falls and coins arrive on their own.
var ErrNotWorthSweeping = errors.New(
	"bitcoin consolidation: the coins do not justify their own fee")

// Consolidate prices a sweep of a FIXED set of coins into one output. Unlike
// Select, the fee comes out of the swept total and the output is what is left;
// there is no change output, because change would leave coins on a deposit
// address. minimumSweepSat is the caller's policy: it trades fee cost against
// how long dust is left lying around.
func Consolidate(
	coins []Candidate, recipientScript []byte, feeRateSatPerVByte, minimumSweepSat int64,
) (Selection, error) {
	if len(coins) == 0 {
		return Selection{}, fmt.Errorf("%w: no coins offered", ErrInsufficientFunds)
	}
	if len(coins) > maxSelectedInputs {
		return Selection{}, fmt.Errorf("%w (limit %d)", ErrTooManyInputs, maxSelectedInputs)
	}
	if len(recipientScript) == 0 {
		return Selection{}, errors.New("bitcoin consolidation requires a treasury script")
	}
	if feeRateSatPerVByte <= 0 {
		return Selection{}, fmt.Errorf(
			"bitcoin consolidation fee rate must be positive, got %d", feeRateSatPerVByte)
	}
	if minimumSweepSat < 0 {
		return Selection{}, fmt.Errorf(
			"bitcoin consolidation minimum must not be negative, got %d", minimumSweepSat)
	}
	ordered, err := sortedDistinctCandidates(coins)
	if err != nil {
		return Selection{}, err
	}

	inputScripts := make([][]byte, 0, len(ordered))
	inputSat := int64(0)
	for _, coin := range ordered {
		inputScripts = append(inputScripts, coin.ScriptPubKey)
		inputSat += coin.AmountSat
		if inputSat > maxSupplySat {
			return Selection{}, errors.New(
				"bitcoin consolidation: coins exceed the total supply")
		}
	}

	// The same vsize routine the withdrawal lane prices against.
	feeSat := feeRateSatPerVByte *
		int64(txsize.TransactionVBytes(inputScripts, [][]byte{recipientScript}))
	treasurySat := inputSat - feeSat
	if treasurySat <= 0 {
		return Selection{}, fmt.Errorf(
			"%w (%d sat across %d coins against a %d sat fee)",
			ErrNotWorthSweeping, inputSat, len(ordered), feeSat)
	}
	// Below the dust limit no node relays the transaction; the sweep would never move.
	if dust := txsize.DustLimit(recipientScript); treasurySat < dust {
		return Selection{}, fmt.Errorf(
			"%w: %d sat would reach the treasury, below the %d sat dust limit",
			ErrNotWorthSweeping, treasurySat, dust)
	}
	if treasurySat < minimumSweepSat {
		return Selection{}, fmt.Errorf(
			"%w: %d sat would reach the treasury, below the %d sat minimum",
			ErrNotWorthSweeping, treasurySat, minimumSweepSat)
	}

	// The identity, through the same helper the withdrawal path uses.
	return finish(ordered, inputSat, feeSat, 0, treasurySat)
}
