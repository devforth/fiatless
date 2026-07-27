// Package bitcoinutxo is Bitcoin's durable outpoint reservation lane.
//
// It exists for the same reason the EVM nonce lane does. On an account-model
// chain two concurrent sends collide on a nonce; on a UTXO chain they collide on
// an OUTPOINT. Two transactions spending the same outpoint are mutually exclusive
// on chain — one confirms and the other is invalid forever — so a lane that lets
// both be signed has produced a withdrawal that can never settle while its funds
// are already committed elsewhere.
//
// The durable invariants live in migration 41, not here: the outpoint is unique
// per network, a coin carries at most one reservation pointer by construction,
// and the reservation's denormalised totals are checked against its coins by a
// deferred constraint trigger at commit. This package is the Go path onto those
// tables and holds no safety property the database does not also hold.
//
// It never sees a private key. Selecting which coins to spend and signing a
// transaction that spends them are separate concerns, and the reservation must be
// takeable by a worker that cannot sign.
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

// maxSelectedInputs bounds one reservation.
//
// A standard Bitcoin transaction may not exceed 100_000 vbytes, and a wallet
// that has accumulated thousands of small coins will hit that ceiling before it
// funds a large withdrawal. Refusing at a stated limit turns that into a legible
// operator signal — consolidate — rather than a transaction the network silently
// declines to relay.
const maxSelectedInputs = 200

var (
	// ErrInsufficientFunds means the candidate set cannot cover the payment plus
	// its own fee. It is distinct from a failure because the caller's correct
	// response is to wait or consolidate, not to retry immediately.
	ErrInsufficientFunds = errors.New("bitcoin reservation: insufficient available funds")

	// ErrTooManyInputs means funding this payment needs more coins than one
	// standard transaction can carry.
	ErrTooManyInputs = errors.New("bitcoin reservation: payment needs more inputs than one transaction may hold")

	// ErrDustPayment means the payment itself is too small to be a relayable
	// output. It is NOT ErrInsufficientFunds and must not be retried: waiting
	// changes nothing, because the amount is what makes the transaction
	// unrelayable, and every attempt builds the same refused output.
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
	// TargetSat is what must REACH the recipient. The fee is computed on top of
	// it, never taken out of it: a withdrawal that quietly delivers less than it
	// promised is a broken payment, not a cheaper one.
	TargetSat          int64
	RecipientScript    []byte
	ChangeScript       []byte
	FeeRateSatPerVByte int64
}

// Selection is a funded set of coins and the arithmetic that justifies it.
//
// InputSat = TargetSat + FeeSat + ChangeSat, exactly. That identity is asserted
// before this value is returned, because it is the one equation whose violation
// pays the difference to a miner.
type Selection struct {
	Coins     []Candidate
	InputSat  int64
	FeeSat    int64
	ChangeSat int64
}

// HasChange reports whether the transaction should carry a change output.
//
// A false result does not mean the inputs matched the payment exactly: it means
// the leftover was too small to be a relayable output, so it goes to fee. That
// case is normal and the extra fee is bounded by the dust limit.
func (s Selection) HasChange() bool { return s.ChangeSat > 0 }

// Select chooses coins to fund a payment, largest first.
//
// Largest-first minimises the input count and therefore the fee, which is the
// right default for a withdrawal lane where the alternative is a customer paying
// for our fragmentation. Its known cost is that it leaves small coins behind and
// the set fragments over time; the consolidation sweep, not the selector, is what
// answers that.
//
// ponytail: largest-first, O(n) over a bounded candidate window. A
// branch-and-bound selector (Core's) would produce changeless transactions more
// often and leak less about wallet structure; swap it in here if fee cost or
// privacy is measured to matter.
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

// Price computes the fee and change for a FIXED set of coins.
//
// It exists because a retry must spend the SAME outpoints as the attempt before
// it — the chain is what guarantees only one of them can confirm — while the fee
// may legitimately change, which is what a fee bump is. Selecting again would
// risk a different set, so the coins are held fixed and only the arithmetic runs.
//
// It shares that arithmetic with Select rather than restating it: two routes to a
// fee that could disagree is money leaving with no record of why.
func Price(coins []Candidate, request SelectionRequest) (Selection, error) {
	// The coins arrive as their own parameter because they are fixed rather than
	// chosen; the shared validator still expects to find them on the request, and
	// without this it rejects every call as having no candidates.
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
	// The cheapest form this payment can take is one output and no change. If
	// the inputs cannot cover even that, no arrangement of outputs helps.
	feeWithoutChange := request.FeeRateSatPerVByte *
		int64(txsize.TransactionVBytes(inputScripts, recipientOnly))
	if inputSat < request.TargetSat+feeWithoutChange {
		return Selection{}, false, nil
	}

	// A change output pays for itself and for the input that will one day spend
	// it, so it is only worth creating when what is left after that larger fee
	// is still a relayable amount.
	feeWithChange := request.FeeRateSatPerVByte *
		int64(txsize.TransactionVBytes(inputScripts, withChange))
	change := inputSat - request.TargetSat - feeWithChange
	if change >= changeDust {
		priced, err := finish(selected, inputSat, feeWithChange, change, request.TargetSat)
		return priced, true, err
	}

	// The leftover is dust. Bitcoin cannot express it as an output, so it is paid
	// to miners — and the fee this reservation must cover is therefore the WHOLE
	// remainder, not the estimate. Reporting the estimate would leave the
	// reservation's totals disagreeing with the transaction the signer builds.
	priced, err := finish(selected, inputSat, inputSat-request.TargetSat, 0, request.TargetSat)
	return priced, true, err
}

// finish asserts the value identity before handing back a selection.
//
// This is the last point at which a mistake is still cheap. Past it the numbers
// become a durable reservation and then a signed transaction, and any shortfall
// between inputs and outputs is paid to a miner with no record of why.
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
	// A zero fee rate builds a transaction no node will relay, and it would look
	// like a successful selection right up until the send silently never
	// propagated.
	if request.FeeRateSatPerVByte <= 0 {
		return errors.New("bitcoin selection requires a positive fee rate")
	}
	if len(request.RecipientScript) == 0 || len(request.ChangeScript) == 0 {
		return errors.New("bitcoin selection requires a recipient and a change script")
	}
	// The RECIPIENT output obeys the same dust rule as change, and nothing else
	// in this lane checks it — the change path does, the payment path did not.
	//
	// On Bitcoin that omission is unrecoverable rather than merely wasteful. A
	// payment below the limit builds an output no node will relay, the send is
	// refused, and the withdrawal requeues onto the SAME coins because migration
	// 42 forbids releasing a signed reservation. Every retry then rebuilds the
	// identical dust output until the attempt count runs out, and the coins stay
	// held with no path back to the selectable set. Refusing before anything is
	// reserved is the only point at which this is still cheap.
	if dust := txsize.DustLimit(request.RecipientScript); request.TargetSat < dust {
		return fmt.Errorf("%w (%d sat, limit %d)", ErrDustPayment, request.TargetSat, dust)
	}
	if len(request.Candidates) == 0 {
		return fmt.Errorf("%w (no candidate coins)", ErrInsufficientFunds)
	}
	return nil
}

// sortedDistinctCandidates orders coins largest first and refuses a repeated
// outpoint.
//
// The unique index in migration 41 already makes one outpoint one row, so a
// duplicate here means the caller built its candidate list wrongly — by unioning
// two queries, say. Summing it twice would produce a reservation that believes it
// holds value it does not, which is exactly the failure the whole lane exists to
// prevent, so it is refused rather than deduplicated.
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
	// STABLE, so equal amounts keep their query order — which is ordered by id,
	// making the same candidate window always yield the same selection. A
	// selector that could return different coins for identical inputs makes a
	// reservation impossible to reason about after the fact.
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].AmountSat > out[j].AmountSat
	})
	return out, nil
}

// ErrNotWorthSweeping means the coins offered cannot pay for their own
// consolidation, or barely can.
//
// It is a distinct error because the right response is to WAIT, not to retry and
// not to fail the lane. Fragmented dust becomes worth sweeping when the fee rate
// falls or when more coins arrive, and both happen on their own.
var ErrNotWorthSweeping = errors.New(
	"bitcoin consolidation: the coins do not justify their own fee")

// Consolidate prices a sweep of a FIXED set of coins into one output.
//
// # Why this is not Select with a computed target
//
// Select funds a payment: the target is what must REACH the recipient and the
// fee is added on top. A consolidation has no such promise to keep — it moves
// the project's own coins between the project's own addresses — so the fee comes
// OUT of the swept total and the output is whatever is left. Expressing that
// through Select would mean choosing a target of "total minus the fee", and the
// fee depends on the transaction, which depends on the target: circular, and the
// usual way to break the circle is to guess.
//
// There is no change output, and that is the point rather than an optimisation.
// Change would mean leaving coins behind on a deposit address, which is the
// exact fragmentation this lane exists to remove.
//
// minimumSweepSat is the floor the output must clear to be worth doing. It is a
// caller's policy rather than a constant here because it trades fee cost against
// how long dust is left lying around, and that is a deployment's decision.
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

	// The same vsize routine the withdrawal lane prices against, so the two
	// cannot disagree about what a transaction of this shape costs.
	feeSat := feeRateSatPerVByte *
		int64(txsize.TransactionVBytes(inputScripts, [][]byte{recipientScript}))
	treasurySat := inputSat - feeSat
	if treasurySat <= 0 {
		return Selection{}, fmt.Errorf(
			"%w (%d sat across %d coins against a %d sat fee)",
			ErrNotWorthSweeping, inputSat, len(ordered), feeSat)
	}
	// Below the dust limit the output is not merely small — no node will relay a
	// transaction carrying it, so the sweep would report success and never move.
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

	// The identity, asserted through the same helper the withdrawal path uses:
	// inputs = target + fee + change, with the target being the treasury output
	// and no change by construction.
	return finish(ordered, inputSat, feeSat, 0, treasurySat)
}
