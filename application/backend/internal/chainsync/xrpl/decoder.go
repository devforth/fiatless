// Package xrpl decodes metadata balance deltas, never the instructed Amount: a Payment can
// deliver less, cross offers, or fail with a tec code and still take its fee.
package xrpl

import (
	"encoding/hex"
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

	// A trust line; its Balance is signed from the LOW account's side.
	EntryTypeRippleState = "RippleState"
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

// Identity is the (currency, issuer) pair: two issuers' "USD" are different money.
type IssuedAsset struct {
	// 3-character code with case preserved, or 40 uppercase hex characters. Never case-folded.
	Currency     string
	Issuer       string
	ChainAssetID uuid.UUID
}

// Must equal the asset_key assets.NewXRPLIssued produces.
func IssuedAssetKey(currency, issuer string) string {
	return "xrpl:" + currency + ":" + issuer
}

// rippled lists only changed fields in PreviousFields: a nil PreviousBalance on an existing entry
// means no movement, and Created means the balance before was zero.
type AffectedNode struct {
	EntryType string
	Created   bool
	Account   string
	// Unsigned drops; nil where rippled omitted the field or reported a non-XRP balance.
	Balance         *string
	PreviousBalance *string

	// Sides come from LowLimit/HighLimit.issuer; Balance.issuer is the ACCOUNT_ONE placeholder.
	LowAccount            string
	HighAccount           string
	IssuedBalance         *IssuedAmount
	PreviousIssuedBalance *IssuedAmount
}

// Value is the wire decimal (16 significant digits plus exponent), never parsed through float64.
type IssuedAmount struct {
	Currency string
	Issuer   string
	Value    string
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
	// issued is keyed by IssuedAssetKey; empty means every RippleState is ignored.
	issued map[string]Asset
}

var _ scan.Decoder[Observation] = (*Decoder)(nil)

func NewDecoder(native Asset, issued ...IssuedAsset) (*Decoder, error) {
	if native.ChainAssetID == uuid.Nil {
		return nil, fmt.Errorf("%w: native chain asset ID is required", ErrInvalidConfiguration)
	}
	decoder := &Decoder{native: native}
	if len(issued) == 0 {
		return decoder, nil
	}
	decoder.issued = make(map[string]Asset, len(issued))
	for _, asset := range issued {
		if asset.ChainAssetID == uuid.Nil || asset.ChainAssetID == native.ChainAssetID {
			return nil, fmt.Errorf(
				"%w: issued currency %q/%q needs its own chain asset ID",
				ErrInvalidConfiguration, asset.Currency, asset.Issuer)
		}
		currency, err := canonicalIssuedCurrency(asset.Currency)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfiguration, err)
		}
		issuer, err := normalizeAddress("issuer", asset.Issuer)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfiguration, err)
		}
		key := IssuedAssetKey(currency, issuer)
		if _, duplicate := decoder.issued[key]; duplicate {
			return nil, fmt.Errorf(
				"%w: issued currency %s is bound twice", ErrInvalidConfiguration, key)
		}
		decoder.issued[key] = Asset{ChainAssetID: asset.ChainAssetID}
	}
	return decoder, nil
}

func (d *Decoder) IssuedAssetIDs() map[string]uuid.UUID {
	if d == nil || len(d.issued) == 0 {
		return nil
	}
	out := make(map[string]uuid.UUID, len(d.issued))
	for key, asset := range d.issued {
		out[key] = asset.ChainAssetID
	}
	return out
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

// Effects do not net to zero: the fee is destroyed and only allowlisted legs are emitted.
func (d *Decoder) effects(
	observation Observation, account string, fee *big.Int,
) ([]scan.Effect, error) {
	deltas := make([]accountDelta, 0, len(observation.AffectedNodes))
	seen := make(map[string]struct{}, len(observation.AffectedNodes))
	effects := make([]scan.Effect, 0, len(observation.AffectedNodes))
	seenLines := make(map[string]struct{}, len(observation.AffectedNodes))

	for index, node := range observation.AffectedNodes {
		if node.EntryType == EntryTypeRippleState {
			effect, emitted, err := d.trustLineEffect(index, node)
			if err != nil {
				return nil, err
			}
			if !emitted {
				continue
			}
			if _, duplicate := seenLines[effect.EffectKey]; duplicate {
				return nil, observationError(fmt.Errorf(
					"trust line %s appears in two affected nodes", effect.EffectKey))
			}
			seenLines[effect.EffectKey] = struct{}{}
			effects = append(effects, effect)
			continue
		}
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

	// Sort by key so EffectIndex and the digest depend on content only; one holder can have two effects.
	sort.Slice(effects, func(i, j int) bool {
		return effects[i].EffectKey < effects[j].EffectKey
	})
	for index := range effects {
		effects[index].EffectIndex = index
	}
	return effects, nil
}

// An unreadable currency is skipped, not refused: anyone can open a line in a reserved encoding.
func (d *Decoder) trustLineEffect(index int, node AffectedNode) (scan.Effect, bool, error) {
	if len(d.issued) == 0 {
		return scan.Effect{}, false, nil
	}
	if node.IssuedBalance == nil {
		if node.PreviousIssuedBalance != nil {
			return scan.Effect{}, false, observationError(fmt.Errorf(
				"affected node %d records a previous trust-line balance but no final one", index))
		}
		return scan.Effect{}, false, nil
	}
	currency, err := canonicalIssuedCurrency(node.IssuedBalance.Currency)
	if err != nil {
		return scan.Effect{}, false, nil
	}

	// Sides are the identity, so an unreadable one is broken metadata and refused, not skipped.
	low, err := normalizeAddress(fmt.Sprintf("affected node %d low account", index), node.LowAccount)
	if err != nil {
		return scan.Effect{}, false, err
	}
	high, err := normalizeAddress(fmt.Sprintf("affected node %d high account", index), node.HighAccount)
	if err != nil {
		return scan.Effect{}, false, err
	}

	lowAsset, lowIssues := d.issued[IssuedAssetKey(currency, low)]
	highAsset, highIssues := d.issued[IssuedAssetKey(currency, high)]
	switch {
	case lowIssues && highIssues:
		// Between two approved issuers: neither side can be ours, so no deposit is lost.
		return scan.Effect{}, false, nil
	case !lowIssues && !highIssues:
		return scan.Effect{}, false, nil
	}

	if node.PreviousIssuedBalance != nil {
		previousCurrency, currencyErr := canonicalIssuedCurrency(node.PreviousIssuedBalance.Currency)
		if currencyErr != nil || previousCurrency != currency {
			return scan.Effect{}, false, observationError(fmt.Errorf(
				"affected node %d changes currency from %q to %s",
				index, node.PreviousIssuedBalance.Currency, currency))
		}
	}

	final, err := parseIssuedValue(
		fmt.Sprintf("affected node %d trust-line balance", index), node.IssuedBalance.Value)
	if err != nil {
		return scan.Effect{}, false, err
	}
	previous := ledger.ExactAmount{}
	switch {
	case node.PreviousIssuedBalance != nil:
		previous, err = parseIssuedValue(
			fmt.Sprintf("affected node %d previous trust-line balance", index),
			node.PreviousIssuedBalance.Value)
		if err != nil {
			return scan.Effect{}, false, err
		}
	case !node.Created:
		// Existing entry with no PreviousFields.Balance: the balance did not move.
		return scan.Effect{}, false, nil
	}

	delta, err := final.Sub(previous)
	if err != nil {
		return scan.Effect{}, false, observationError(fmt.Errorf(
			"affected node %d trust-line delta: %w", index, err))
	}
	if delta.IsZero() {
		return scan.Effect{}, false, nil
	}

	// The delta is the LOW account's; when the low account issues, the holder's is its negation.
	holder, asset := low, highAsset
	if lowIssues {
		holder, asset, delta = high, lowAsset, delta.Neg()
	}
	issuer := high
	if lowIssues {
		issuer = low
	}
	return scan.Effect{
		EffectKey:    "trustline:" + IssuedAssetKey(currency, issuer) + ":" + holder,
		ChainAssetID: asset.ChainAssetID,
		Address:      holder,
		Amount:       delta,
		// Canonical spelling, never the wire string: rippled writes "1e-15" and "0.000000000000001" alike.
		RawAmount: delta.String(),
		Kind:      models.ChainEffectKindBalanceDelta,
	}, true, nil
}

const maxIssuedSignificantDigits = 16

func parseIssuedValue(label, value string) (ledger.ExactAmount, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ledger.ExactAmount{}, observationError(fmt.Errorf("%s is empty", label))
	}
	amount, err := ledger.ParseExactAmount(trimmed)
	if err != nil {
		return ledger.ExactAmount{}, observationError(fmt.Errorf("%s: %v", label, err))
	}
	digits := new(big.Int).Abs(amount.Coefficient()).String()
	if amount.IsZero() {
		return amount, nil
	}
	if len(strings.TrimRight(digits, "0")) > maxIssuedSignificantDigits {
		return ledger.ExactAmount{}, observationError(fmt.Errorf(
			"%s carries more than %d significant digits", label, maxIssuedSignificantDigits))
	}
	return amount, nil
}

// "USD" may also arrive as 160-bit hex; both must map to one key. Case is never folded.
func canonicalIssuedCurrency(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	switch len(trimmed) {
	case 3:
		if trimmed == "XRP" {
			return "", errors.New("XRP is the native asset, not an issued currency")
		}
		for i := range len(trimmed) {
			if !strings.ContainsRune(standardCurrencyCharacters, rune(trimmed[i])) {
				return "", fmt.Errorf("currency has an unsupported character at byte %d", i)
			}
		}
		return trimmed, nil
	case 40:
		raw, err := hex.DecodeString(trimmed)
		if err != nil {
			return "", errors.New("custom currency must be hexadecimal")
		}
		if raw[0] != 0 {
			return strings.ToUpper(trimmed), nil
		}
		// Standard code: a zero byte, three ASCII characters at offsets 12-14, zeroes elsewhere.
		// Anything else with a zero first byte is reserved and not modelled.
		for i, b := range raw {
			if b != 0 && (i < 12 || i > 14) {
				return "", errors.New("reserved currency encoding is not supported")
			}
		}
		return canonicalIssuedCurrency(string(raw[12:15]))
	default:
		return "", errors.New("currency must be 3 characters or 40 hex characters")
	}
}

// Must match assets.NewXRPLIssued.
const standardCurrencyCharacters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789?!@#$%^&*<>(){}[]|"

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
