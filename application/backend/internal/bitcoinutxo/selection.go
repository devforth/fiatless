// Package bitcoinutxo reserves Bitcoin outpoints so no two signed transactions spend the same coin.
package bitcoinutxo

import (
	"errors"
	"fmt"
	"sort"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/txsize"

	"github.com/google/uuid"
)

// 21 million BTC in satoshis; anything larger is a corrupt row.
const maxSupplySat int64 = 2_100_000_000_000_000

// Keeps a transaction under the 100,000-vbyte standardness limit.
const maxSelectedInputs = 200

var (
	ErrInsufficientFunds = errors.New("bitcoin reservation: insufficient available funds")

	ErrTooManyInputs = errors.New("bitcoin reservation: payment needs more inputs than one transaction may hold")

	// Waiting changes nothing, so this must not be retried.
	ErrDustPayment = errors.New("bitcoin reservation: payment is below the dust limit for its recipient script")
)

type Candidate struct {
	ID           uuid.UUID
	TxID         string
	Vout         uint32
	Address      string
	ScriptPubKey []byte
	AmountSat    int64
}

func (c Candidate) Outpoint() string { return fmt.Sprintf("%s:%d", c.TxID, c.Vout) }

type SelectionRequest struct {
	Candidates []Candidate
	// Reaches the recipient in full; the fee is added on top, never taken out.
	TargetSat          int64
	RecipientScript    []byte
	ChangeScript       []byte
	FeeRateSatPerVByte int64
}

// InputSat = TargetSat + FeeSat + ChangeSat exactly; finish asserts it.
type Selection struct {
	Coins     []Candidate
	InputSat  int64
	FeeSat    int64
	ChangeSat int64
}

func (s Selection) HasChange() bool { return s.ChangeSat > 0 }

// Largest first; Core's branch-and-bound would avoid change more often if fee cost or privacy come to matter.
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

// Prices a FIXED coin set: a retry must spend the same outpoints, though its fee may change.
func Price(coins []Candidate, request SelectionRequest) (Selection, error) {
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

func price(
	selected []Candidate,
	inputScripts [][]byte,
	inputSat int64,
	request SelectionRequest,
	recipientOnly, withChange [][]byte,
	changeDust int64,
) (Selection, bool, error) {
	feeWithoutChange := request.FeeRateSatPerVByte *
		int64(txsize.TransactionVBytes(inputScripts, recipientOnly))
	if inputSat < request.TargetSat+feeWithoutChange {
		return Selection{}, false, nil
	}

	feeWithChange := request.FeeRateSatPerVByte *
		int64(txsize.TransactionVBytes(inputScripts, withChange))
	change := inputSat - request.TargetSat - feeWithChange
	if change >= changeDust {
		priced, err := finish(selected, inputSat, feeWithChange, change, request.TargetSat)
		return priced, true, err
	}

	// Dust change goes to miners, so the fee is the whole remainder or the totals disagree with the signed tx.
	priced, err := finish(selected, inputSat, inputSat-request.TargetSat, 0, request.TargetSat)
	return priced, true, err
}

// Past this point any mismatch between inputs and outputs is paid to a miner.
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
	if request.FeeRateSatPerVByte <= 0 {
		return errors.New("bitcoin selection requires a positive fee rate")
	}
	if len(request.RecipientScript) == 0 || len(request.ChangeScript) == 0 {
		return errors.New("bitcoin selection requires a recipient and a change script")
	}
	// Refuse dust before reserving: a signed reservation cannot be released, so the send would fail forever.
	if dust := txsize.DustLimit(request.RecipientScript); request.TargetSat < dust {
		return fmt.Errorf("%w (%d sat, limit %d)", ErrDustPayment, request.TargetSat, dust)
	}
	if len(request.Candidates) == 0 {
		return fmt.Errorf("%w (no candidate coins)", ErrInsufficientFunds)
	}
	return nil
}

// A repeated outpoint would be summed twice, so it is refused.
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
	// Stable: equal amounts keep query order, so a window always yields the same selection.
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].AmountSat > out[j].AmountSat
	})
	return out, nil
}

var ErrNotWorthSweeping = errors.New(
	"bitcoin consolidation: the coins do not justify their own fee")

// A coin worth no more than its own input fee only shrinks the sweep, so dust cannot crowd out real coins.
func worthSpending(coins []Candidate, feeRateSatPerVByte int64) []Candidate {
	kept := make([]Candidate, 0, len(coins))
	for _, coin := range coins {
		if coin.AmountSat > feeRateSatPerVByte*int64(txsize.InputVBytes(coin.ScriptPubKey)) {
			kept = append(kept, coin)
		}
	}
	return kept
}

// Unlike Select, the fee comes out of the swept total, and there is no change: it would leave coins on a deposit address.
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

	feeSat := feeRateSatPerVByte *
		int64(txsize.TransactionVBytes(inputScripts, [][]byte{recipientScript}))
	treasurySat := inputSat - feeSat
	if treasurySat <= 0 {
		return Selection{}, fmt.Errorf(
			"%w (%d sat across %d coins against a %d sat fee)",
			ErrNotWorthSweeping, inputSat, len(ordered), feeSat)
	}
	if dust := txsize.DustLimit(recipientScript); treasurySat < dust {
		return Selection{}, fmt.Errorf(
			"%w: %d sat would reach the treasury, below the %d sat dust limit",
			ErrNotWorthSweeping, treasurySat, dust)
	}
	// ck_bitcoin_sweep_intents_fee_below_principal would refuse it; as a wait, a re-price falls back to the old bytes.
	if feeSat >= treasurySat {
		return Selection{}, fmt.Errorf(
			"%w: a %d sat fee to move %d sat", ErrNotWorthSweeping, feeSat, treasurySat)
	}
	if treasurySat < minimumSweepSat {
		return Selection{}, fmt.Errorf(
			"%w: %d sat would reach the treasury, below the %d sat minimum",
			ErrNotWorthSweeping, treasurySat, minimumSweepSat)
	}

	return finish(ordered, inputSat, feeSat, 0, treasurySat)
}
