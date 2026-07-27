// Package bitcoin decodes canonical Bitcoin observations into the chain-neutral
// scan contract.
//
// # Why Bitcoin needs its own shape rather than another account-model decoder
//
// Every decoder before this one describes a transfer: one sender, one recipient,
// one amount. A Bitcoin transaction has N inputs and M outputs and no sender at
// all — the closest thing is "whoever controlled these N outpoints", which is a
// set, not an address. Three consequences run through this file:
//
//  1. DecodedTransaction.SenderAddress is left EMPTY, which the shared mapper
//     writes as SQL NULL. Naming the first input's address would be a summary
//     that reads as a fact, and `chain_transactions.sender_address` is a column
//     other code joins on.
//  2. Effects do not net to zero. Inputs exceed outputs by exactly the miner
//     fee, and that is the transaction's true double entry. Account-model
//     decoders emit a matched -x/+x pair; this one emits N debits and M credits.
//  3. An input is only decodable if its PREVOUT has been resolved to an address
//     and a value. That resolution is the Source's job, not this file's — see
//     the Observation type — because a decoder is pure and the prevout lives in
//     an earlier block.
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

// EventKindTransfer is this chain's canonical event kind. Each family namespaces
// its own ("evm_native_transfer", "tron_native_transfer") so a query can tell
// which decoder produced a row.
//
// Bitcoin emits ONE kind, not a transfer plus a separate fee event as the
// account-model decoders do. The fee is not a distinct movement here: it is
// exactly what the inputs spent and the outputs did not claim, so it is already
// implied by the effects and recorded on the transaction row.
const EventKindTransfer = "bitcoin_transfer"

var (
	ErrInvalidConfiguration = errors.New("invalid Bitcoin decoder configuration")
	ErrInvalidObservation   = errors.New("invalid Bitcoin observation")
)

// bitcoinDecimals is fixed by the protocol: 1 BTC is 10^8 satoshis, and every
// amount on the wire is an integer count of them. It is a constant rather than
// configuration because a network that disagreed would not be Bitcoin.
const bitcoinDecimals = 8

// maxMoneySat is the whole supply. Any observation above it is a node answering
// nonsense, and quietly accepting one would credit a wallet with money that
// cannot exist.
const maxMoneySat = int64(21_000_000) * 100_000_000

// Asset binds the decoder to the native chain asset it credits and debits.
type Asset struct {
	ChainAssetID uuid.UUID
}

// Input is one spent outpoint with its PREVIOUS output already resolved.
//
// Address and ValueSat do not appear in the spending transaction — they live in
// the output being spent, in an earlier block. The Source resolves them (Bitcoin
// Core ≥ 25 returns them inline via `getblock` verbosity 3) and fails with
// ErrPrevoutUnavailable rather than inventing them, because an unresolved input
// is a debit this system would silently fail to record.
//
// Address may still be legitimately EMPTY once resolved — a bare-multisig or
// non-standard script has no address — and that is NOT an error: see the input
// loop in effects, which counts the value toward the fee and emits no effect.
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
	// IsCoinbase marks the block's first transaction, which creates value rather
	// than moving it: it has no real inputs and pays no fee.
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
//
// It is total in the sense that matters: every path either returns a complete
// DecodedTransaction or an error. There is no arm that returns a transaction
// with some effects quietly dropped, because a dropped effect is money this
// system never learns about.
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
		// Every Bitcoin transaction has at least one output. Zero means the
		// observation was truncated, and a truncated observation decoded as
		// "nothing was received" is the silent kind of wrong.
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
		// DELIBERATELY EMPTY. A Bitcoin transaction has no single sender, and the
		// shared mapper turns an empty string into SQL NULL precisely so a chain
		// can say so. Naming an input's address here would put a guess in a
		// column that other code treats as authoritative.
		SenderAddress:    "",
		RecipientAddress: nil,
		// A confirmed Bitcoin transaction in a block succeeded by definition:
		// there is no revert, and an invalid transaction is simply not included.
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

// effects emits one debit per spent input and one credit per created output.
//
// The two totals are returned alongside because the fee is their difference and
// recomputing it from the same slices twice invites the two to disagree.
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
			// The outpoint identifies the input. A repeat inside one transaction
			// is a node bug or a truncated read; accepting it would double-count
			// the debit and understate the balance.
			outpoint := fmt.Sprintf("%s:%d", prevTxID, input.PrevVout)
			if _, duplicate := seen[outpoint]; duplicate {
				return nil, 0, 0, fmt.Errorf(
					"%w: outpoint %s is spent twice in one transaction",
					ErrInvalidObservation, outpoint)
			}
			seen[outpoint] = struct{}{}

			// VALUE FIRST, ADDRESS SECOND — and an unattributable input is not
			// fatal.
			//
			// This ordering is not cosmetic. Bitcoin Core emits no
			// scriptPubKey.address for P2PK and bare-multisig outputs, so an
			// input spending one legitimately arrives with no address. Checking
			// the address first and returning an error made Decode fail, which
			// the scanner records as decode_failed WITHOUT advancing its cursor
			// — so the first mainnet block containing such a spend would halt
			// Bitcoin ingestion permanently, and early coinbase P2PK outputs do
			// still get spent.
			//
			// Counting the value before the attribution keeps the fee exact,
			// which is the same reasoning the output loop below already used.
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
				// Spent by a script this system cannot attribute to an address.
				// The value still counts toward the fee; it simply belongs to
				// nobody we can name.
				continue
			}
			// A zero-value input moves nothing, so it is not a balance effect.
			// Zero-value outputs are consensus-valid and spendable, so this is
			// reachable rather than defensive.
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
			// An output with no decodable address is real and common: a bare
			// script, a data carrier, a non-standard spend. It moves value we
			// cannot attribute to anyone, so it must still count toward the
			// output total (or the fee would be overstated) but it cannot be a
			// balance effect.
			continue
		}
		// A zero-value output (OP_RETURN carries data, not money) is not a
		// balance change.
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

// fee is inputs minus outputs, and is absent on a coinbase.
//
// A coinbase creates the block subsidy plus the block's fees; it pays nothing.
// Computing a "fee" from its phantom input would report the entire subsidy as a
// cost, which is the opposite of what happened.
func (d *Decoder) fee(
	observation Observation, inputTotal, outputTotal int64,
) (*ledger.ExactAmount, *string, error) {
	if observation.IsCoinbase {
		return nil, nil, nil
	}
	if inputTotal < outputTotal {
		// Outputs exceeding inputs is money created from nothing. A node cannot
		// legitimately report it, so this is a truncated or corrupt observation
		// and must not be decoded into a ledger.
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

// normalizeHash puts a Bitcoin hash into this deployment's single spelling.
//
// Bitcoin's RPC returns bare lowercase hex; every hash in this database is
// 0x-prefixed (ADR 0010 section 1a). Accepting both spellings would be two
// identities for one transaction, and a row stored bare could never join the
// ones stored prefixed.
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

// normalizeAddress trims and validates, and deliberately does NOT fold case.
//
// bech32 is lowercase and base58check is mixed-case, and on base58check two
// strings differing in case are two different addresses. Folding would produce
// a string no valid address equals — the failure mode that has cost this project
// the most time, and it is not repeated here.
func normalizeAddress(label, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s address is empty", ErrInvalidObservation, label)
	}
	return trimmed, nil
}

// boundedSat admits ZERO and refuses only the impossible.
//
// Zero-value outputs are consensus-valid — OP_RETURN carries data, not money —
// and they are spendable, so a zero-value INPUT is reachable too. Refusing
// either would halt the scanner on a legal block. Negative is not
// representable on chain, and above the supply is a node answering nonsense.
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
