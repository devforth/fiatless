// Package bitcoin decodes UTXO transactions: a debit per input, a credit per output, no sender.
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

// The only event kind: the fee is implied by the effects, never its own event.
const EventKindTransfer = "bitcoin_transfer"

var (
	ErrInvalidConfiguration = errors.New("invalid Bitcoin decoder configuration")
	ErrInvalidObservation   = errors.New("invalid Bitcoin observation")
)

const bitcoinDecimals = 8

const maxMoneySat = int64(21_000_000) * 100_000_000

type Asset struct {
	ChainAssetID uuid.UUID
}

// The prevout is resolved by the Source (getblock verbosity 3, Bitcoin Core >= 25).
type Input struct {
	PrevTxID string
	PrevVout uint32
	Address  string
	ValueSat int64
}

type Output struct {
	Index    uint32
	Address  string
	ValueSat int64
}

type Observation struct {
	TxID             string
	TransactionIndex uint64
	BlockHash        string
	BlockNumber      uint64
	BlockTime        time.Time
	IsCoinbase       bool
	Inputs           []Input
	Outputs          []Output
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
		// No single sender; the mapper stores "" as SQL NULL.
		SenderAddress:    "",
		RecipientAddress: nil,
		// Bitcoin has no reverts: an included transaction succeeded.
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
			outpoint := fmt.Sprintf("%s:%d", prevTxID, input.PrevVout)
			if _, duplicate := seen[outpoint]; duplicate {
				return nil, 0, 0, fmt.Errorf(
					"%w: outpoint %s is spent twice in one transaction",
					ErrInvalidObservation, outpoint)
			}
			seen[outpoint] = struct{}{}

			// Count the value before the address: P2PK and bare-multisig prevouts have no address, and
			// refusing one would halt ingestion on a legal block.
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
				continue
			}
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
			// Already counted in outputTotal; skipping it earlier would overstate the fee.
			continue
		}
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

func (d *Decoder) fee(
	observation Observation, inputTotal, outputTotal int64,
) (*ledger.ExactAmount, *string, error) {
	if observation.IsCoinbase {
		return nil, nil, nil
	}
	if inputTotal < outputTotal {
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

// The RPC returns bare hex; Bitcoin hashes are stored 0x-prefixed.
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

// Never fold case: base58check is case-significant.
func normalizeAddress(label, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s address is empty", ErrInvalidObservation, label)
	}
	return trimmed, nil
}

// Zero is valid (OP_RETURN outputs).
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
