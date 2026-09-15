// Package xrpl decodes canonical XRP Ledger observations into the chain-neutral
// scan contract.
//
// Unlike the other decoders it never reads the instructed Payment amount: a
// Payment may deliver less than Amount, cross offers, or fail with a tec code
// and still take its fee. metaData.AffectedNodes is what consensus agreed
// happened, so the effects are the before/after Balance delta of each touched
// AccountRoot and trust line. The fee is already inside the sender's delta,
// which is why no separate fee effect is emitted: one would debit it twice.
package xrpl

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sort"
	"strings"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
	"github.com/google/uuid"
)

// EventKindBalanceChange is this chain's canonical event kind: net account
// deltas derived from metadata, not the legs of one instructed transfer.
const EventKindBalanceChange = "xrpl_balance_change"

// EventKindTransactionFee carries the drops the signer burned, in its own event
// as on Tron and Solana. Canonical ingestion turns its `fee`-kind effect into
// the project's network_fee posting, which is what the consolidation settlement
// charges its fee hold against.
const EventKindTransactionFee = "xrpl_transaction_fee"

const (
	// ResultSuccess is the only result that moved value; every tec-class failure
	// is still in the ledger and still charges its fee.
	ResultSuccess = "tesSUCCESS"

	// EntryTypeAccountRoot is the only ledger entry that holds XRP.
	EntryTypeAccountRoot = "AccountRoot"

	// EntryTypeRippleState is the trust line, one per (currency, low account,
	// high account) triple; its Balance is signed from the LOW account's side.
	EntryTypeRippleState = "RippleState"
)

// xrpDecimals is fixed by the protocol: 1 XRP is 10^6 drops.
const xrpDecimals = 6

// maxDrops is the whole supply, 100e9 XRP; a balance above it is a broken node.
var maxDrops = new(big.Int).SetUint64(100_000_000_000 * 1_000_000)

var (
	ErrInvalidConfiguration = errors.New("invalid XRPL decoder configuration")
	ErrInvalidObservation   = errors.New("invalid XRPL observation")
)

// Asset binds the decoder to the native chain asset it credits and debits.
type Asset struct {
	ChainAssetID uuid.UUID
}

// IssuedAsset is one allowlisted trust-line asset. Its identity is the
// (currency, issuer) pair: two issuers' "USD" are different money.
type IssuedAsset struct {
	// Currency is the canonical wire spelling: a 3-character code with its case
	// preserved, or 40 uppercase hex characters. Never case-folded.
	Currency string
	// Issuer is the canonical classic address of the account that issues it.
	Issuer       string
	ChainAssetID uuid.UUID
}

// IssuedAssetKey spells a trust-line asset's identity exactly as the
// chain_assets.asset_key that assets.NewXRPLIssued produces.
func IssuedAssetKey(currency, issuer string) string {
	return "xrpl:" + currency + ":" + issuer
}

// AffectedNode is one element of metaData.AffectedNodes, reduced to the fields
// that move value. rippled lists ONLY changed fields in PreviousFields, so a
// nil PreviousBalance on an existing entry means the balance did not move;
// Created means the balance before was zero, not unknown.
type AffectedNode struct {
	EntryType string
	Created   bool
	// Account is the AccountRoot owner as reported in NewFields/FinalFields.
	Account string
	// Balance and PreviousBalance are unsigned drops integers as strings, nil
	// where rippled omitted the field or reported a non-XRP balance.
	Balance         *string
	PreviousBalance *string

	// The RippleState half. LowAccount and HighAccount come from LowLimit.issuer
	// and HighLimit.issuer; Balance.issuer on a RippleState is the ACCOUNT_ONE
	// placeholder and names nobody.
	LowAccount            string
	HighAccount           string
	IssuedBalance         *IssuedAmount
	PreviousIssuedBalance *IssuedAmount
}

// IssuedAmount is one {currency, issuer, value} object as rippled writes it.
// Value is the wire string: a decimal with up to 16 significant digits and an
// exponent, parsed exactly and never through float64.
type IssuedAmount struct {
	Currency string
	Issuer   string
	Value    string
}

// Observation is the source-neutral input for one transaction included in a
// validated ledger. Addresses are classic base58check, never case-folded.
type Observation struct {
	TxHash           string
	LedgerHash       string
	LedgerIndex      uint64
	TransactionIndex uint64
	// Account is the transaction's signer and fee payer.
	Account string
	// Destination is present on Payment-shaped transactions only.
	Destination *string
	// DestinationTag is parsed and carried but never persisted: this runtime
	// derives one account per deposit wallet and does not use tags.
	DestinationTag  *uint32
	TransactionType string
	FeeDrops        string
	// TransactionResult is the metadata's verbatim result code; an empty string
	// must stay distinguishable from a failure.
	TransactionResult string
	AffectedNodes     []AffectedNode
}

// Decoder is immutable after construction and safe for concurrent use.
type Decoder struct {
	native Asset
	// issued is keyed by IssuedAssetKey; empty means every RippleState is ignored.
	issued map[string]Asset
}

var _ scan.Decoder[Observation] = (*Decoder)(nil)

// NewDecoder binds the native asset and, optionally, the allowlisted trust-line
// assets. A RippleState this decoder cannot key is somebody else's money.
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

// IssuedAssetIDs is the allowlisted trust-line assets this decoder will credit,
// keyed as IssuedAssetKey spells them.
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

// Decode maps one observation onto the canonical contract. A transaction that
// charged nothing and moved nothing (a pseudo-transaction such as EnableAmendment
// or SetFee, present in every flag ledger) decodes to no events, not an error.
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

	decoded := scan.DecodedTransaction{
		TxHash:           txHash,
		BlockHash:        ledgerHash,
		BlockNumber:      observation.LedgerIndex,
		TransactionIndex: observation.TransactionIndex,
		SenderAddress:    account,
		RecipientAddress: destination,
		Succeeded:        succeeded,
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
		// The burn, in its own event as on Tron and Solana. effects() has taken
		// these drops out of the signer's AccountRoot delta, so the two still
		// sum to what rippled reported leaving the account.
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

	// The fee is charged to Account, so metadata that never reports the payer's
	// XRP balance is incomplete. The AccountRoot must be PRESENT, not changed: an
	// offer crossing that returns exactly the fee leaves the balance where it was.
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

// accountDelta is one AccountRoot's net XRP movement. feePayer marks the
// signer's, the one delta the fee is inside of.
type accountDelta struct {
	address  string
	drops    *big.Int
	feePayer bool
}

// effects emits one signed effect per balance that moved: per AccountRoot whose
// XRP balance changed and per allowlisted trust line whose holder's balance
// changed. They do not net to zero: the fee is destroyed, and only the legs
// whose asset this deployment holds are emitted.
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
				// One triple owns exactly one RippleState; a repeat is misassembled
				// metadata and posting both would double-count.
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
			// A previous balance with no final one (an AccountDelete) means the
			// balance changed to an unknown value; skipping would drop a movement.
			if node.PreviousBalance != nil {
				return nil, observationError(fmt.Errorf(
					"affected node %d records a previous balance but no final one", index))
			}
			continue
		}
		// The fee payer's node is read even when it reports no change. Its NET
		// balance may be unchanged while the fee still left it, which means
		// exactly that much came back (an offer crossing that returned the fee);
		// the split below has to see the zero to emit that credit against the
		// burn. The comparison is against the canonical signer address, so a
		// node naming anyone else is untouched.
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
			// An existing entry with no PreviousFields.Balance: rippled lists only
			// the fields that changed, so the balance did not.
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
			// One account owns exactly one AccountRoot; posting both double-counts.
			return nil, observationError(fmt.Errorf(
				"account %s appears in two affected nodes", address))
		}
		seen[address] = struct{}{}
		deltas = append(deltas, accountDelta{address: address, drops: delta, feePayer: isFeePayer})
	}

	for _, delta := range deltas {
		drops := delta.drops
		if delta.feePayer {
			// rippled reports one net delta per AccountRoot and the fee is
			// inside the signer's. The fee event carries those drops, so they
			// come out here or the same drops post twice.
			drops = new(big.Int).Add(drops, fee)
			if drops.Sign() == 0 {
				// Nothing moved but the fee: a tec-class failure, or an offer
				// crossing that returned exactly what the fee cost. No special
				// case for either — the fee event already says it.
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

	// Sorting by effect key pins EffectIndex to the transaction's content, so a
	// different node cannot produce a different canonical digest. The key rather
	// than the address: a holder can move XRP and a trust line in one transaction.
	sort.Slice(effects, func(i, j int) bool {
		return effects[i].EffectKey < effects[j].EffectKey
	})
	for index := range effects {
		effects[index].EffectIndex = index
	}
	return effects, nil
}

// trustLineEffect reads one RippleState node and emits the holder's movement in
// an allowlisted issued currency, if any.
//
// The Balance is signed from the LOW account's side, so the delta is the low
// account's and the high account's is its negation. Neither side is marked as
// the issuer: whichever side the allowlisted (currency, issuer) pair matches is
// the issuer and the other is the holder. An unreadable currency is skipped, not
// refused: anyone can create a trust line in a reserved encoding, and every
// allowlisted currency already passed canonicalIssuedCurrency at NewDecoder, so
// a rejected spelling cannot be one of ours.
func (d *Decoder) trustLineEffect(index int, node AffectedNode) (scan.Effect, bool, error) {
	if len(d.issued) == 0 {
		return scan.Effect{}, false, nil
	}
	if node.IssuedBalance == nil {
		// Same rule as an AccountRoot: a previous balance with no final one is a
		// change to an unknown value.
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

	// The sides are the identity, so an unreadable one is broken metadata rather
	// than a stranger's line, and is refused.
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
		// A line between two approved issuers of one code: neither side is an
		// address this deployment can own, so there is no deposit to lose.
		return scan.Effect{}, false, nil
	case !lowIssues && !highIssues:
		return scan.Effect{}, false, nil
	}

	if node.PreviousIssuedBalance != nil {
		previousCurrency, currencyErr := canonicalIssuedCurrency(node.PreviousIssuedBalance.Currency)
		if currencyErr != nil || previousCurrency != currency {
			// One trust line holds one currency for its whole life.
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

	// The delta is the LOW account's; when the low account is the issuer, the
	// holder's movement is its negation.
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
		// Canonical spelling, never the wire string: rippled writes "1e-15" and
		// "0.000000000000001" for one amount.
		RawAmount: delta.String(),
		Kind:      models.ChainEffectKindBalanceDelta,
	}, true, nil
}

// maxIssuedSignificantDigits is the protocol's mantissa width for an issued
// amount.
const maxIssuedSignificantDigits = 16

// parseIssuedValue reads one issued-currency value exactly, never via float64.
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

// canonicalIssuedCurrency puts a wire currency code into the one spelling this
// deployment keys assets by. A standard code can legally arrive as its three
// characters or as 160 bits of hex ("USD" is also 0x00...5553440000000000);
// both must map to one key or a payment under the other spelling is ignored.
// Case is never folded: "usd" and "USD" are different assets.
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
		// The standard-code encoding: a leading zero byte, the three ASCII
		// characters at offsets 12-14, and zeroes everywhere else. Anything else
		// with a zero first byte is reserved space this deployment does not model.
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

// standardCurrencyCharacters is the protocol's alphabet for a three-character
// code; it must match the one in assets.NewXRPLIssued.
const standardCurrencyCharacters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789?!@#$%^&*<>(){}[]|"

// normalizeHash turns rippled's uppercase bare hex into the 0x-prefixed
// lowercase spelling every hash in this database uses.
func normalizeHash(label, value string) (string, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(value), "0x")
	if len(trimmed) != 64 {
		return "", observationError(fmt.Errorf(
			"%s is %d hex characters, want 64", label, len(trimmed)))
	}
	lowered := strings.ToLower(trimmed)
	for _, character := range lowered {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return "", observationError(fmt.Errorf("%s is not hexadecimal", label))
		}
	}
	if lowered == strings.Repeat("0", 64) {
		return "", observationError(fmt.Errorf("%s is the zero hash", label))
	}
	return "0x" + lowered, nil
}

// normalizeAddress canonicalizes an XRPL classic address without folding case:
// base58check is case-significant, and a lowered address silently matches
// nothing. ACCOUNT_ZERO is accepted, unlike in the withdrawal-destination
// validator: pseudo-transactions in every flag ledger are signed by it.
func normalizeAddress(label, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", observationError(fmt.Errorf("%s address is empty", label))
	}
	_, accountID, err := addresscodec.DecodeClassicAddressToAccountID(trimmed)
	if err != nil {
		return "", observationError(fmt.Errorf("%s classic address: %v", label, err))
	}
	canonical, err := addresscodec.EncodeAccountIDToClassicAddress(accountID)
	if err != nil {
		return "", observationError(fmt.Errorf("%s classic address: %v", label, err))
	}
	if canonical != trimmed {
		return "", observationError(fmt.Errorf("%s address is not canonical", label))
	}
	return canonical, nil
}

// parseDrops reads a canonical unsigned integer count of drops; a sign or a
// leading zero would be a second spelling of one amount.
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
