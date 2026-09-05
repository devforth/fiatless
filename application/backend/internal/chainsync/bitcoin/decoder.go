// Package bitcoin decodes canonical Bitcoin observations into the chain-neutral
// scan contract.
//
// A transaction has N inputs, M outputs and no sender, so SenderAddress is
// left empty (SQL NULL), the effects are N debits and M credits that differ by
// exactly the miner fee, and an input is decodable only once the Source has
// resolved its prevout to an address and a value.
package bitcoin

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
)

// EventKindTransfer is this chain's single canonical event kind: the fee is
// implied by the effects and recorded on the transaction row, not emitted as
// its own event.
const EventKindTransfer = "bitcoin_transfer"

var (
	ErrInvalidConfiguration = errors.New("invalid Bitcoin decoder configuration")
	ErrInvalidObservation   = errors.New("invalid Bitcoin observation")
)

// bitcoinDecimals is fixed by the protocol: 1 BTC is 10^8 satoshis.
const bitcoinDecimals = 8

// maxMoneySat is the whole supply; an observation above it is a broken node.
const maxMoneySat = int64(21_000_000) * 100_000_000

// Asset binds the decoder to the native chain asset it credits and debits.
type Asset struct {
	ChainAssetID uuid.UUID
}

// Input is one spent outpoint with its previous output already resolved by the
// Source (Bitcoin Core >= 25, `getblock` verbosity 3). Address may legitimately
// be empty: a bare-multisig or non-standard script has none, and the value then
// counts toward the fee without an effect.
type Input struct {
	PrevTxID string
	PrevVout uint32
	Address  string
	ValueSat int64
}

// Output is one created outpoint.
type Output struct {
	Index    uint32
	Address  string
	ValueSat int64
}

// Observation is one Bitcoin transaction as the node reported it.
type Observation struct {
	TxID             string
	TransactionIndex uint64
	BlockHash        string
	BlockNumber      uint64
	BlockTime        time.Time
	// IsCoinbase marks the block's first transaction: no real inputs, no fee.
	IsCoinbase bool
	Inputs     []Input
	Outputs    []Output
}

type Decoder struct {
	native Asset
}

func NewDecoder(native Asset) (*Decoder, error) {
	if native.ChainAssetID == uuid.Nil {
		return nil, fmt.Errorf("%w: native chain asset ID is required", ErrInvalidConfiguration)
	}
	return &Decoder{native: native}, nil
}

// Decode maps one observation onto the canonical contract.
func (d *Decoder) Decode(observation Observation) (scan.DecodedTransaction, error) {
	if d == nil || d.native.ChainAssetID == uuid.Nil {
		return scan.DecodedTransaction{}, fmt.Errorf(
			"%w: decoder is not initialized", ErrInvalidConfiguration)
	}

	txID, err := normalizeHash("transaction id", observation.TxID)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	blockHash, err := normalizeHash("block hash", observation.BlockHash)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	if len(observation.Outputs) == 0 {
		// Every transaction has at least one output; zero means a truncated read.
		return scan.DecodedTransaction{}, fmt.Errorf(
			"%w: transaction %s carries no outputs", ErrInvalidObservation, txID)
	}

	effects, inputTotal, outputTotal, err := d.effects(observation)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}

	fee, rawFee, err := d.fee(observation, inputTotal, outputTotal)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}

	return scan.DecodedTransaction{
		TxHash:           txID,
		BlockHash:        blockHash,
		BlockNumber:      observation.BlockNumber,
		TransactionIndex: observation.TransactionIndex,
		// No single sender exists; the shared mapper writes "" as SQL NULL.
		SenderAddress:    "",
		RecipientAddress: nil,
		// An included transaction succeeded by definition; there is no revert.
		Succeeded: true,
		Fee:       fee,
		RawFee:    rawFee,
		Events: []scan.Event{{
			EventKey:  txID,
			TxID:      txID,
			EventKind: EventKindTransfer,
			Effects:   effects,
		}},
	}, nil
}

// effects emits one debit per spent input and one credit per created output,
// plus the two totals whose difference is the fee.
func (d *Decoder) effects(
	observation Observation,
) (decoded []scan.Effect, inputTotal, outputTotal int64, err error) {
	effects := make([]scan.Effect, 0, len(observation.Inputs)+len(observation.Outputs))
	index := 0

	if !observation.IsCoinbase {
		seen := make(map[string]struct{}, len(observation.Inputs))
		for _, input := range observation.Inputs {
			prevTxID, hashErr := normalizeHash("input previous transaction id", input.PrevTxID)
			if hashErr != nil {
				return nil, 0, 0, hashErr
			}
			// A repeated outpoint would double-count the debit.
			outpoint := fmt.Sprintf("%s:%d", prevTxID, input.PrevVout)
			if _, duplicate := seen[outpoint]; duplicate {
				return nil, 0, 0, fmt.Errorf(
					"%w: outpoint %s is spent twice in one transaction",
					ErrInvalidObservation, outpoint)
			}
			seen[outpoint] = struct{}{}

			// Value first, address second: Bitcoin Core emits no address for P2PK
			// and bare-multisig outputs, so an input spending one legitimately has
			// none, and refusing it would halt ingestion on a legal block. The
			// value still counts toward the fee.
			value, valueErr := boundedSat("input", input.ValueSat)
			if valueErr != nil {
				return nil, 0, 0, valueErr
			}
			total, sumErr := addSat(inputTotal, value)
			if sumErr != nil {
				return nil, 0, 0, sumErr
			}
			inputTotal = total

			address, addrErr := normalizeAddress("input", input.Address)
			if addrErr != nil {
				// Spent by a script that has no address.
				continue
			}
			// Zero-value outputs are consensus-valid and spendable, so a
			// zero-value input is reachable; it moves nothing.
			if value == 0 {
				continue
			}

			amount, amountErr := satAmount(value)
			if amountErr != nil {
				return nil, 0, 0, amountErr
			}
			effects = append(effects, scan.Effect{
				EffectKey:    "in:" + outpoint,
				EffectIndex:  index,
				ChainAssetID: d.native.ChainAssetID,
				Address:      address,
				Amount:       amount.Neg(),
				RawAmount:    "-" + decimalString(value),
				Kind:         models.ChainEffectKindBalanceDelta,
			})
			index++
		}
	}

	for _, output := range observation.Outputs {
		value, valueErr := boundedSat("output", output.ValueSat)
		if valueErr != nil {
			return nil, 0, 0, valueErr
		}
		total, sumErr := addSat(outputTotal, value)
		if sumErr != nil {
			return nil, 0, 0, sumErr
		}
		outputTotal = total

		address, addrErr := normalizeAddress("output", output.Address)
		if addrErr != nil {
			// A bare script, data carrier or non-standard output has no address;
			// it still counts toward the total or the fee would be overstated.
			continue
		}
		// OP_RETURN carries data, not money.
		if value == 0 {
			continue
		}

		amount, amountErr := satAmount(value)
		if amountErr != nil {
			return nil, 0, 0, amountErr
		}
		effects = append(effects, scan.Effect{
			EffectKey:    fmt.Sprintf("out:%d", output.Index),
			EffectIndex:  index,
			ChainAssetID: d.native.ChainAssetID,
			Address:      address,
			Amount:       amount,
			RawAmount:    decimalString(value),
			Kind:         models.ChainEffectKindBalanceDelta,
		})
		index++
	}
	return effects, inputTotal, outputTotal, nil
}

// fee is inputs minus outputs, and is absent on a coinbase, which creates the
// subsidy rather than paying anything.
func (d *Decoder) fee(
	observation Observation, inputTotal, outputTotal int64,
) (*ledger.ExactAmount, *string, error) {
	if observation.IsCoinbase {
		return nil, nil, nil
	}
	if inputTotal < outputTotal {
		// Outputs exceeding inputs is money from nothing: a truncated read.
		return nil, nil, fmt.Errorf(
			"%w: transaction %s spends %d sat but creates %d",
			ErrInvalidObservation, observation.TxID, inputTotal, outputTotal)
	}
	feeSat := inputTotal - outputTotal
	amount, err := satAmount(feeSat)
	if err != nil {
		return nil, nil, err
	}
	raw := decimalString(feeSat)
	return &amount, &raw, nil
}

// normalizeHash turns the RPC's bare lowercase hex into the 0x-prefixed
// spelling every hash in this database uses.
func normalizeHash(label, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s is empty", ErrInvalidObservation, label)
	}
	trimmed = strings.TrimPrefix(trimmed, "0x")
	if len(trimmed) != 64 {
		return "", fmt.Errorf(
			"%w: %s is %d hex characters, want 64", ErrInvalidObservation, label, len(trimmed))
	}
	lowered := strings.ToLower(trimmed)
	for _, r := range lowered {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return "", fmt.Errorf("%w: %s is not hexadecimal", ErrInvalidObservation, label)
		}
	}
	if lowered == strings.Repeat("0", 64) {
		return "", fmt.Errorf("%w: %s is the zero hash", ErrInvalidObservation, label)
	}
	return "0x" + lowered, nil
}

// normalizeAddress trims and validates without folding case: base58check is
// case-significant, and a folded address matches nothing.
func normalizeAddress(label, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s address is empty", ErrInvalidObservation, label)
	}
	return trimmed, nil
}

// boundedSat admits zero (OP_RETURN outputs are consensus-valid) and refuses
// only the impossible.
func boundedSat(label string, value int64) (int64, error) {
	if value < 0 {
		return 0, fmt.Errorf("%w: %s value %d is negative", ErrInvalidObservation, label, value)
	}
	if value > maxMoneySat {
		return 0, fmt.Errorf(
			"%w: %s value %d exceeds the total supply", ErrInvalidObservation, label, value)
	}
	return value, nil
}

func addSat(running, value int64) (int64, error) {
	if running > math.MaxInt64-value {
		return 0, fmt.Errorf("%w: satoshi total overflows int64", ErrInvalidObservation)
	}
	total := running + value
	if total > maxMoneySat {
		return 0, fmt.Errorf(
			"%w: satoshi total %d exceeds the total supply", ErrInvalidObservation, total)
	}
	return total, nil
}

func satAmount(value int64) (ledger.ExactAmount, error) {
	return ledger.ExactAmountFromAtomic(big.NewInt(value), bitcoinDecimals)
}

func decimalString(value int64) string {
	return big.NewInt(value).String()
}
