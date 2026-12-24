// Package xrpl decodes metadata balance deltas, never the instructed Amount: a Payment can
// deliver less, cross offers, or fail with a tec code and still take its fee.
package xrpl

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sort"
	"strings"

	xrpladdress "github.com/devforth/fiatless/application/backend/internal/blockchains/xrpl/address"
	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
)

const EventKindBalanceChange = "xrpl_balance_change"

// The burned fee in its own event; the consolidation settlement charges its fee hold against it.
const EventKindTransactionFee = "xrpl_transaction_fee"

const (
	// Only tesSUCCESS moves value; a tec-class failure is still in the ledger and still pays its fee.
	ResultSuccess = "tesSUCCESS"

	EntryTypeAccountRoot = "AccountRoot"
)

const xrpDecimals = 6

var maxDrops = new(big.Int).SetUint64(100_000_000_000 * 1_000_000)

var (
	ErrInvalidConfiguration = errors.New("invalid XRPL decoder configuration")
	ErrInvalidObservation   = errors.New("invalid XRPL observation")
)

type Asset struct {
	ChainAssetID uuid.UUID
}

// rippled lists only changed fields in PreviousFields: a nil PreviousBalance on an existing entry
// means no movement, and Created means the balance before was zero.
type AffectedNode struct {
	EntryType string
	Created   bool
	Account   string
	// Unsigned drops; nil where rippled omitted the field.
	Balance         *string
	PreviousBalance *string
}

// Addresses are classic base58check, never case-folded.
type Observation struct {
	TxHash           string
	LedgerHash       string
	LedgerIndex      uint64
	TransactionIndex uint64
	Account          string
	Destination      *string
	// Stored in the transaction's metadata for the payout match; deposits ignore it, each wallet being its own account.
	DestinationTag  *uint32
	TransactionType string
	FeeDrops        string
	// An empty string must stay distinguishable from a failure.
	TransactionResult string
	AffectedNodes     []AffectedNode
}

type Decoder struct {
	native Asset
}

var _ scan.Decoder[Observation] = (*Decoder)(nil)

func NewDecoder(native Asset) (*Decoder, error) {
	if native.ChainAssetID == uuid.Nil {
		return nil, fmt.Errorf("%w: native chain asset ID is required", ErrInvalidConfiguration)
	}
	return &Decoder{native: native}, nil
}

// Pseudo-transactions (EnableAmendment, SetFee: every flag ledger) decode to no events, not errors.
func (d *Decoder) Decode(observation Observation) (scan.DecodedTransaction, error) {
	if d == nil || d.native.ChainAssetID == uuid.Nil {
		return scan.DecodedTransaction{}, fmt.Errorf(
			"%w: decoder is not initialized", ErrInvalidConfiguration)
	}

	txHash, err := normalizeHash("transaction hash", observation.TxHash)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	ledgerHash, err := normalizeHash("ledger hash", observation.LedgerHash)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	if observation.LedgerIndex > math.MaxInt64 {
		return scan.DecodedTransaction{}, observationError(
			errors.New("ledger index exceeds persistence range"))
	}
	if observation.TransactionIndex > math.MaxInt64 {
		return scan.DecodedTransaction{}, observationError(
			errors.New("transaction index exceeds persistence range"))
	}
	if strings.TrimSpace(observation.TransactionResult) == "" {
		// Neither default is admissible: "failed" would lose a deposit as a fee
		// burn, "succeeded" would credit a payment that never landed.
		return scan.DecodedTransaction{}, observationError(
			errors.New("transaction result is required"))
	}

	account, err := normalizeAddress("sender", observation.Account)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	var destination *string
	if observation.Destination != nil {
		normalized, destinationErr := normalizeAddress("destination", *observation.Destination)
		if destinationErr != nil {
			return scan.DecodedTransaction{}, destinationErr
		}
		destination = &normalized
	}

	fee, err := parseDrops("transaction fee", observation.FeeDrops)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	succeeded := observation.TransactionResult == ResultSuccess

	effects, err := d.effects(observation, account, fee)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}

	// A payout's transfer match compares it; null is a transaction that named no tag, and an older row has no key.
	tag, err := json.Marshal(map[string]*uint32{"destination_tag": observation.DestinationTag})
	if err != nil {
		return scan.DecodedTransaction{}, observationError(fmt.Errorf("destination tag: %w", err))
	}
	decoded := scan.DecodedTransaction{
		TxHash:           txHash,
		BlockHash:        ledgerHash,
		BlockNumber:      observation.LedgerIndex,
		TransactionIndex: observation.TransactionIndex,
		SenderAddress:    account,
		RecipientAddress: destination,
		Succeeded:        succeeded,
		Metadata:         tag,
	}
	var feeEffect *scan.Effect
	if fee.Sign() > 0 {
		feeAmount, amountErr := ledger.ExactAmountFromAtomic(fee, xrpDecimals)
		if amountErr != nil {
			return scan.DecodedTransaction{}, observationError(
				fmt.Errorf("transaction fee: %w", amountErr))
		}
		rawFee := fee.String()
		decoded.Fee = &feeAmount
		decoded.RawFee = &rawFee
		// effects() took these drops out of the signer's delta, so both still sum to rippled's figure.
		feeEffect = &scan.Effect{
			EffectKey:    "payer:" + account,
			EffectIndex:  0,
			ChainAssetID: d.native.ChainAssetID,
			Address:      account,
			Amount:       feeAmount.Neg(),
			RawAmount:    "-" + rawFee,
			Kind:         models.ChainEffectKindFee,
		}
	}

	// The payer's AccountRoot must be present, not changed: an offer can return exactly the fee.
	if fee.Sign() > 0 && !slices.ContainsFunc(observation.AffectedNodes, func(node AffectedNode) bool {
		return node.EntryType == EntryTypeAccountRoot && node.Balance != nil && node.Account == account
	}) {
		return scan.DecodedTransaction{}, observationError(fmt.Errorf(
			"transaction %s charges %s drops to %s but records no balance change for it",
			txHash, fee.String(), account))
	}

	if len(effects) > 0 {
		decoded.Events = append(decoded.Events, scan.Event{
			EventKey:  "xrpl:" + txHash,
			TxID:      txHash,
			EventKind: EventKindBalanceChange,
			Effects:   effects,
		})
	}
	if feeEffect != nil {
		decoded.Events = append(decoded.Events, scan.Event{
			EventKey:  "xrpl:" + txHash + ":fee",
			TxID:      txHash,
			EventKind: EventKindTransactionFee,
			Effects:   []scan.Effect{*feeEffect},
		})
	}
	return decoded, nil
}

type accountDelta struct {
	address  string
	drops    *big.Int
	feePayer bool
}

// Effects do not net to zero: the fee is destroyed. XRP moves in AccountRoots alone; a trust line, an offer or any
// other entry is a token's business and is never read.
func (d *Decoder) effects(
	observation Observation, account string, fee *big.Int,
) ([]scan.Effect, error) {
	deltas := make([]accountDelta, 0, len(observation.AffectedNodes))
	seen := make(map[string]struct{}, len(observation.AffectedNodes))
	effects := make([]scan.Effect, 0, len(observation.AffectedNodes))

	for index, node := range observation.AffectedNodes {
		if node.EntryType != EntryTypeAccountRoot {
			continue
		}
		if node.Balance == nil {
			// AccountDelete: a previous but no final balance is an unknown change; skipping would drop it.
			if node.PreviousBalance != nil {
				return nil, observationError(fmt.Errorf(
					"affected node %d records a previous balance but no final one", index))
			}
			continue
		}
		// Read the payer's node even unchanged: a net zero with a fee means the fee came back (an offer).
		isFeePayer := fee.Sign() > 0 && strings.TrimSpace(node.Account) == account
		final, err := parseDrops(fmt.Sprintf("affected node %d balance", index), *node.Balance)
		if err != nil {
			return nil, err
		}
		previous := (*big.Int)(nil)
		switch {
		case node.PreviousBalance != nil:
			previous, err = parseDrops(
				fmt.Sprintf("affected node %d previous balance", index), *node.PreviousBalance)
			if err != nil {
				return nil, err
			}
		case node.Created:
			previous = new(big.Int)
		}
		if previous == nil {
			if !isFeePayer {
				continue
			}
			previous = final
		}

		delta := new(big.Int).Sub(final, previous)
		if delta.Sign() == 0 && !isFeePayer {
			continue
		}
		address, err := normalizeAddress(fmt.Sprintf("affected node %d account", index), node.Account)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[address]; duplicate {
			return nil, observationError(fmt.Errorf(
				"account %s appears in two affected nodes", address))
		}
		seen[address] = struct{}{}
		deltas = append(deltas, accountDelta{address: address, drops: delta, feePayer: isFeePayer})
	}

	for _, delta := range deltas {
		drops := delta.drops
		if delta.feePayer {
			// The fee is inside the signer's net delta and has its own event; remove it or it posts twice.
			drops = new(big.Int).Add(drops, fee)
			if drops.Sign() == 0 {
				// Only the fee moved (a tec failure, or an offer returning the fee); the fee event covers it.
				continue
			}
		}
		amount, err := ledger.ExactAmountFromAtomic(drops, xrpDecimals)
		if err != nil {
			return nil, observationError(fmt.Errorf("account %s delta: %w", delta.address, err))
		}
		effects = append(effects, scan.Effect{
			EffectKey:    "account:" + delta.address,
			ChainAssetID: d.native.ChainAssetID,
			Address:      delta.address,
			Amount:       amount,
			RawAmount:    drops.String(),
			Kind:         models.ChainEffectKindBalanceDelta,
		})
	}

	// Sort by key so EffectIndex and the digest depend on content only.
	sort.Slice(effects, func(i, j int) bool {
		return effects[i].EffectKey < effects[j].EffectKey
	})
	for index := range effects {
		effects[index].EffectIndex = index
	}
	return effects, nil
}

// Stored as rippled spells it, bare uppercase hex (internal/chainhash), transaction and ledger hashes alike.
func normalizeHash(label, value string) (string, error) {
	hash, err := chainhash.Transaction(chainhash.XRPL, value)
	if err != nil {
		return "", observationError(fmt.Errorf("%s: %v", label, err))
	}
	return hash, nil
}

// Never folds case. Accepts ACCOUNT_ZERO: pseudo-transactions in every flag ledger are signed by it.
func normalizeAddress(label, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", observationError(fmt.Errorf("%s address is empty", label))
	}
	if _, err := xrpladdress.AccountID(trimmed); err != nil {
		return "", observationError(fmt.Errorf("%s classic address: %v", label, err))
	}
	return trimmed, nil
}

// Canonical only: a sign or leading zero would be a second spelling of one amount.
func parseDrops(label, value string) (*big.Int, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		trimmed = "0"
	}
	if strings.HasPrefix(trimmed, "+") || strings.HasPrefix(trimmed, "-") {
		return nil, observationError(fmt.Errorf("%s must be an unsigned integer", label))
	}
	if len(trimmed) > 1 && strings.HasPrefix(trimmed, "0") {
		return nil, observationError(fmt.Errorf("%s must not have leading zeros", label))
	}
	// Before parsing: the parse grows faster than the digits do, and no more of them is a valid amount.
	if len(trimmed) > len(maxDrops.String()) {
		return nil, observationError(fmt.Errorf("%s exceeds the total XRP supply", label))
	}
	parsed, ok := new(big.Int).SetString(trimmed, 10)
	if !ok {
		return nil, observationError(fmt.Errorf("%s is not a base-10 integer", label))
	}
	if parsed.Cmp(maxDrops) > 0 {
		return nil, observationError(fmt.Errorf("%s exceeds the total XRP supply", label))
	}
	return parsed, nil
}

func observationError(err error) error {
	return fmt.Errorf("%w: %v", ErrInvalidObservation, err)
}
