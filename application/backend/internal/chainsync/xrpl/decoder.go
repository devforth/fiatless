// Package xrpl decodes canonical XRP Ledger observations into the chain-neutral
// scan contract.
//
// # Why this decoder does not read the Payment amount
//
// Every other decoder in this tree reads the movement off the instruction: an
// EVM value field, a Tron TransferContract amount, a TRC-20 log. XRPL states the
// outcome instead of the intent, and the two differ often enough that trusting
// the intent would post amounts that never moved:
//
//   - a Payment may deliver less than Amount (partial payment), may cross offers
//     on the way, and may consume several paths;
//   - a transaction that failed with a tec code is still in the ledger and still
//     took its fee;
//   - the fee leaves the sender's balance whether or not the payment worked.
//
// metaData.AffectedNodes is what consensus actually agreed happened, so this
// file reads only that: for each AccountRoot the transaction touched, the delta
// between its Balance before and after. The fee needs no separate arithmetic
// because it is already inside the sender's delta — which is also why this
// decoder emits NO separate fee effect, unlike the account-model decoders.
// Emitting one would debit the fee twice.
package xrpl

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
	"github.com/google/uuid"
)

// EventKindBalanceChange is this chain's canonical event kind. It is named for
// what it carries rather than "transfer": the effects are net account deltas
// derived from metadata, not the legs of one instructed transfer.
const EventKindBalanceChange = "xrpl_balance_change"

const (
	// ResultSuccess is the only transaction result that moved value on purpose.
	// Everything else is a tec-class failure, which is still included in the
	// ledger and still charges its fee.
	ResultSuccess = "tesSUCCESS"

	// EntryTypeAccountRoot is the only ledger entry that holds XRP.
	EntryTypeAccountRoot = "AccountRoot"

	// EntryTypeRippleState is the trust line: the only ledger entry that holds
	// an issued currency. One entry is one (currency, low account, high account)
	// triple, and its Balance is signed from the LOW account's point of view.
	EntryTypeRippleState = "RippleState"
)

// xrpDecimals is fixed by the protocol: 1 XRP is 10^6 drops, and every XRP
// amount on the wire is an integer count of them. It is a constant rather than
// configuration because a network that disagreed would not be the XRP Ledger.
const xrpDecimals = 6

// maxDrops is the whole supply, 100e9 XRP. A balance above it is a node
// answering nonsense, and accepting one would credit a wallet with money that
// cannot exist.
var maxDrops = new(big.Int).SetUint64(100_000_000_000 * 1_000_000)

var (
	ErrInvalidConfiguration = errors.New("invalid XRPL decoder configuration")
	ErrInvalidObservation   = errors.New("invalid XRPL observation")
)

// Asset binds the decoder to the native chain asset it credits and debits.
type Asset struct {
	ChainAssetID uuid.UUID
}

// IssuedAsset is one allowlisted trust-line asset.
//
// Its identity is the PAIR. Two issuers' "USD" are different money, and a map
// keyed on the code alone would credit one issuer's holders from the other's
// payments — which is why Currency and Issuer are two fields here and are only
// ever joined by IssuedAssetKey below.
type IssuedAsset struct {
	// Currency is the canonical wire spelling: a 3-character code with its case
	// preserved, or 40 uppercase hex characters. Never case-folded.
	Currency string
	// Issuer is the canonical classic address of the account that issues it.
	Issuer       string
	ChainAssetID uuid.UUID
}

// IssuedAssetKey is the one spelling of a trust-line asset's identity, and it is
// deliberately identical to the chain_assets.asset_key that
// assets.NewXRPLIssued produces. Deriving it here rather than accepting a
// pre-built key means the decoder and the allowlist cannot disagree about what
// "this asset" means.
func IssuedAssetKey(currency, issuer string) string {
	return "xrpl:" + currency + ":" + issuer
}

// AffectedNode is one element of metaData.AffectedNodes, reduced to the single
// field that moves XRP.
//
// rippled reports NewFields for a created entry and FinalFields for a modified
// or deleted one, and PreviousFields lists ONLY the fields the transaction
// changed. Both facts are load bearing:
//
//   - Created means the entry did not exist, so its balance before is zero
//     rather than unknown;
//   - a nil PreviousBalance on an entry that already existed means the balance
//     did not move, which is a delta of zero and not a missing observation.
//
// EntryType is carried rather than filtered by the Source so the decoder can
// prove it ignores the entries it does not model.
type AffectedNode struct {
	EntryType string
	Created   bool
	// Account is the AccountRoot owner as reported in NewFields/FinalFields.
	// rippled never repeats it in PreviousFields, so one field covers both.
	Account string
	// Balance and PreviousBalance are unsigned drops integers as strings, nil
	// where rippled omitted the field or reported a non-XRP balance.
	Balance         *string
	PreviousBalance *string

	// The RippleState half. LowAccount and HighAccount come from LowLimit.issuer
	// and HighLimit.issuer, which is where a trust line records its two sides;
	// Balance.issuer on a RippleState is the ACCOUNT_ONE placeholder and names
	// nobody, so reading the issuer from there would key every trust line in the
	// ledger onto one fictional account.
	LowAccount            string
	HighAccount           string
	IssuedBalance         *IssuedAmount
	PreviousIssuedBalance *IssuedAmount
}

// IssuedAmount is one {currency, issuer, value} object as rippled writes it.
//
// Value is carried as the wire STRING and parsed exactly. It is a decimal with
// up to 16 significant digits and an exponent — "1e-15" and "0.000000000000001"
// are both valid spellings of one amount — and it is emphatically not an
// integer scaled by a fixed number of decimals like every other asset here.
// Nothing in this file converts one through float64: 0.1 has no float64, and
// rounding somebody's balance is the failure this type exists to prevent.
type IssuedAmount struct {
	Currency string
	Issuer   string
	Value    string
}

// Observation is the source-neutral input for one transaction included in a
// validated ledger.
//
// FeeDrops, LedgerHash and TxHash come from the transaction envelope;
// TransactionIndex and TransactionResult come from its metadata. Addresses are
// classic "r..." base58check and are validated, never case-folded.
type Observation struct {
	TxHash           string
	LedgerHash       string
	LedgerIndex      uint64
	TransactionIndex uint64
	// Account is the transaction's signer and fee payer.
	Account string
	// Destination is present on Payment-shaped transactions only.
	Destination *string
	// DestinationTag identifies a deposit within a shared account. This runtime
	// derives one account per deposit wallet and does not use tags, and the scan
	// contract has nowhere to persist one, so it is parsed and carried but never
	// reaches the ledger. It is here so a tag-addressed deposit scheme does not
	// have to rediscover where the value was dropped.
	DestinationTag  *uint32
	TransactionType string
	FeeDrops        string
	// TransactionResult is the metadata's verbatim result code, e.g. tesSUCCESS
	// or tecUNFUNDED_PAYMENT. It is not pre-reduced to a boolean because an
	// empty string must be distinguishable from a failure.
	TransactionResult string
	AffectedNodes     []AffectedNode
}

// Decoder is immutable after construction and safe for concurrent use.
type Decoder struct {
	native Asset
	// issued is keyed by IssuedAssetKey. Empty means this deployment holds no
	// trust-line asset, and every RippleState entry is then ignored — which is
	// what the decoder did before issued currencies existed, unchanged.
	issued map[string]Asset
}

var _ scan.Decoder[Observation] = (*Decoder)(nil)

// NewDecoder binds the native asset and, optionally, the allowlisted trust-line
// assets.
//
// issued is variadic so a native-only caller reads the same as it always did.
// Passing none is not a degraded mode: a RippleState this decoder cannot key is
// somebody else's money moving through the same ledgers, and ignoring it is
// correct. What would NOT be correct is keying it on the currency code alone,
// so the key is built here from both halves and nowhere else.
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
// keyed as IssuedAssetKey spells them. Composition reads it to prove the lane it
// wired matches the revision it loaded.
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

// Decode maps one observation onto the canonical contract.
//
// It is total in the sense that matters: every path either returns a complete
// DecodedTransaction or an error. The one arm that returns no events at all is
// a transaction that both charged nothing and moved nothing — a pseudo-
// transaction such as EnableAmendment or SetFee, which appears in every flag
// ledger and must not halt ingestion.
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
		// Defaulting an absent result to "failed" would decode a successful
		// payment as a fee burn and lose the deposit; defaulting it to
		// "succeeded" would credit a payment that never landed. Neither is
		// admissible, so a truncated metadata read is refused.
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

	effects, err := d.effects(observation, account, succeeded, fee)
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
	if fee.Sign() > 0 {
		feeAmount, amountErr := ledger.ExactAmountFromAtomic(fee, xrpDecimals)
		if amountErr != nil {
			return scan.DecodedTransaction{}, observationError(
				fmt.Errorf("transaction fee: %w", amountErr))
		}
		rawFee := fee.String()
		// The fee is recorded on the transaction row only. It is already inside
		// the sender's AccountRoot delta, so adding a fee EFFECT here would post
		// the same drops to the ledger twice.
		decoded.Fee = &feeAmount
		decoded.RawFee = &rawFee
	}

	// THE FEE PAYER SPECIFICALLY must have a recorded balance change.
	//
	// Checking only `len(effects) == 0` was far too weak: it fired only when
	// NOTHING moved, so a transaction where some other account moved but the
	// signer's own debit was missing passed silently. Every XRPL transaction
	// charges its fee to Account, so the absence of that account's delta means
	// the metadata we decoded is incomplete — and committing it would record
	// everyone else's movement while quietly losing the payer's.
	//
	// The NATIVE asset specifically, not merely "an effect at this address". A
	// transaction that moved the payer's issued currency but recorded no XRP
	// delta for it is missing the fee debit just as surely, and matching on
	// address alone would let a trust-line effect vouch for an AccountRoot
	// reading that never arrived.
	if fee.Sign() > 0 {
		payerMoved := false
		for _, effect := range effects {
			if effect.Address == account && effect.ChainAssetID == d.native.ChainAssetID {
				payerMoved = true
				break
			}
		}
		if !payerMoved {
			return scan.DecodedTransaction{}, observationError(fmt.Errorf(
				"transaction %s charges %s drops to %s but records no balance change for it",
				txHash, fee.String(), account))
		}
	}

	if len(effects) == 0 {
		return decoded, nil
	}

	decoded.Events = []scan.Event{{
		EventKey:  "xrpl:" + txHash,
		TxID:      txHash,
		EventKind: EventKindBalanceChange,
		Effects:   effects,
	}}
	return decoded, nil
}

// accountDelta is one AccountRoot's net XRP movement.
type accountDelta struct {
	address string
	drops   *big.Int
}

// effects emits one signed effect per balance that moved: per AccountRoot whose
// XRP balance changed, and per allowlisted trust line whose holder's balance
// changed.
//
// These do not net to zero and are not supposed to: the fee is destroyed, so a
// simple payment debits sender by amount+fee and credits recipient by amount.
// An issued currency does net to zero across a rippling path, but only the legs
// whose asset this deployment holds are emitted, so the effects here will not
// look like they do.
func (d *Decoder) effects(
	observation Observation, account string, succeeded bool, fee *big.Int,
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
				// One (currency, low, high) triple owns exactly one RippleState,
				// so a repeat means the metadata was misassembled. Posting both
				// would double-count somebody's balance.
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
			// An AccountRoot touched without reporting a FINAL balance moved no
			// XRP only if it reported no PREVIOUS one either. If a prior balance
			// was recorded and the final one is absent, the balance did change
			// and we cannot say to what — an AccountDelete leaves exactly that
			// shape. Skipping it silently drops a real movement.
			if node.PreviousBalance != nil {
				return nil, observationError(fmt.Errorf(
					"affected node %d records a previous balance but no final one", index))
			}
			continue
		}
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
			continue
		}

		delta := new(big.Int).Sub(final, previous)
		if delta.Sign() == 0 {
			continue
		}
		address, err := normalizeAddress(fmt.Sprintf("affected node %d account", index), node.Account)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[address]; duplicate {
			// One account owns exactly one AccountRoot, so a repeat means the
			// metadata was misassembled. Posting both would double-count.
			return nil, observationError(fmt.Errorf(
				"account %s appears in two affected nodes", address))
		}
		seen[address] = struct{}{}
		deltas = append(deltas, accountDelta{address: address, drops: delta})
	}

	negatedFee := new(big.Int).Neg(fee)
	for _, delta := range deltas {
		amount, err := ledger.ExactAmountFromAtomic(delta.drops, xrpDecimals)
		if err != nil {
			return nil, observationError(fmt.Errorf("account %s delta: %w", delta.address, err))
		}
		// A tec-class failure charges the fee and nothing else, so that lone debit
		// is a network fee rather than a transfer and posts under the fee role.
		// The test is exact on purpose: on a SUCCESSFUL payment the sender's delta
		// is amount+fee, and labelling that whole sum "network fee" would be a
		// large accounting lie.
		kind := models.ChainEffectKindBalanceDelta
		if !succeeded && delta.address == account && delta.drops.Cmp(negatedFee) == 0 {
			kind = models.ChainEffectKindFee
		}
		effects = append(effects, scan.Effect{
			EffectKey:    "account:" + delta.address,
			ChainAssetID: d.native.ChainAssetID,
			Address:      delta.address,
			Amount:       amount,
			RawAmount:    delta.drops.String(),
			Kind:         kind,
		})
	}

	// AffectedNodes arrives in rippled's internal ledger-index order, which is
	// deterministic but carries no meaning here. Sorting by effect key pins
	// EffectIndex to the CONTENT of the transaction, so re-reading the same
	// transaction from a different node cannot produce a different canonical
	// digest. Byte order, never case-folded: see normalizeAddress.
	//
	// The key rather than the address, because two effects can now share an
	// address — a holder who moved XRP and their own trust line in one
	// transaction — and sorting by address would leave those two in whatever
	// order the node happened to list them.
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
// # Which side is the holder
//
// A trust line has a LOW and a HIGH account, ordered by their account IDs, and
// its Balance is signed from the LOW account's point of view: positive means the
// low account holds that much of the high account's issuance. So the DELTA is
// the low account's, and the high account's is its negation.
//
// Neither side is marked "the issuer" on the entry. This deployment decides it
// the only way that cannot be spoofed: the allowlist names (currency, issuer),
// so whichever side that pair matches is the issuer and the OTHER side is the
// holder whose balance this deployment tracks. A line neither side matches is
// somebody else's asset and is skipped.
//
// # Why an unreadable currency is skipped rather than refused
//
// Every ledger this scanner reads carries STRANGERS' trust lines, in currency
// codes nobody here chose. A 160-bit code is opaque: anyone may create one that
// this deployment's canonical spelling rejects — a reserved encoding, or the hex
// form of XRP. Refusing those would let any account on the network halt this
// chain's ingestion for everyone by creating one trust line.
//
// Skipping loses nothing, and that is provable rather than hopeful: every
// allowlisted currency went through canonicalIssuedCurrency at NewDecoder, so a
// spelling this function rejects cannot equal an allowlisted key. It is somebody
// else's asset by construction. The strict checks below — a changed currency, an
// unparseable value — apply only AFTER the line is known to be one of ours,
// where a wrong answer would be this deployment's money.
func (d *Decoder) trustLineEffect(index int, node AffectedNode) (scan.Effect, bool, error) {
	if len(d.issued) == 0 {
		return scan.Effect{}, false, nil
	}
	if node.IssuedBalance == nil {
		// Same rule as an AccountRoot: a final balance that is absent while a
		// previous one was reported means the balance DID change and we cannot
		// say to what. Skipping that silently drops a real movement.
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

	// The sides ARE the identity, so an unreadable one is refused rather than
	// skipped: without them this cannot tell whether the line is one of ours, and
	// guessing wrong in the permissive direction drops our own money. rippled
	// writes both on every RippleState, so this is broken metadata, not a stranger.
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
		// A line BETWEEN two issuers this deployment approved, of the same code.
		// It is a real ledger state once two issuers of one currency are listed,
		// and which asset it holds depends on the balance's sign. Neither side is
		// an address this deployment can own — an issuer is a third party whose
		// key nobody here holds — so there is no deposit to lose, and skipping is
		// what refusing to guess looks like when halting the chain is not on the
		// table.
		return scan.Effect{}, false, nil
	case !lowIssues && !highIssues:
		return scan.Effect{}, false, nil
	}

	if node.PreviousIssuedBalance != nil {
		previousCurrency, currencyErr := canonicalIssuedCurrency(node.PreviousIssuedBalance.Currency)
		if currencyErr != nil || previousCurrency != currency {
			// One trust line holds one currency for its whole life. Two spellings
			// across the same node means the two balances describe different
			// assets, and subtracting them would invent a delta.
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
		// An existing entry with no PreviousFields.Balance: rippled lists only the
		// fields a transaction changed, so the balance did not move. A created one
		// has no previous balance because it had none, which is an exact zero.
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

	// The delta above is the LOW account's. When the low account is the issuer,
	// the holder is the high account and its movement is the negation — an
	// issuer's balance going more negative is its holder being credited.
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
		// The exact decimal, canonically spelled. Never the wire string: rippled
		// writes "1e-15" and "0.000000000000001" for one amount, and storing
		// whichever arrived would give one balance two raw spellings.
		RawAmount: delta.String(),
		Kind:      models.ChainEffectKindBalanceDelta,
	}, true, nil
}

// maxIssuedSignificantDigits is the protocol's mantissa width for an issued
// amount. The database's own outbound guard refuses more, so a node reporting
// more is reporting something the ledger cannot hold.
const maxIssuedSignificantDigits = 16

// parseIssuedValue reads one issued-currency value exactly.
//
// It goes nowhere near float64, and that is the whole point: strconv.ParseFloat
// on "0.1" is already wrong in the 17th digit, and an IOU carries 16 — so a
// balance round-tripped through a float is a balance that silently changed.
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

// canonicalIssuedCurrency puts a wire currency code into the ONE spelling this
// deployment keys assets by.
//
// rippled writes a standard currency as its three characters and a custom one as
// 160 bits of hex, and the same currency can legally arrive either way: "USD"
// also has the hex form 0x00...5553440000000000. Accepting both spellings
// without joining them would give one asset two keys, and a payment arriving
// under the unmapped one would be silently ignored — a deposit that happened on
// chain and never reached the ledger.
//
// Case is never folded. A three-character code's ASCII bytes ARE its protocol
// identity, so "usd" and "USD" are different assets.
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
// code. It matches assets.NewXRPLIssued's, because an asset admitted there must
// be keyable here.
const standardCurrencyCharacters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789?!@#$%^&*<>(){}[]|"

// normalizeHash puts an XRPL hash into this deployment's single spelling.
//
// rippled returns hashes as UPPERCASE bare hex; every hash in this database is
// 0x-prefixed lowercase (ADR 0010 section 1a). Accepting both spellings would be
// two identities for one transaction, and a row stored one way could never join
// the rows stored the other.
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

// normalizeAddress canonicalizes an XRPL classic address and deliberately does
// NOT fold case.
//
// base58check on the ripple alphabet is case-significant: lowering "rN7n..."
// yields a string no valid address equals, so every predicate over it silently
// matches nothing — the failure mode that has cost this project the most time.
// Decoding to the account ID and re-encoding is the only safe canonicalization,
// and it rejects a corrupted checksum as a side effect.
//
// ACCOUNT_ZERO is accepted here, unlike in the withdrawal-destination validator
// where sending TO it burns money. Pseudo-transactions (EnableAmendment, SetFee,
// UNLModify) are signed by ACCOUNT_ZERO and appear in every flag ledger;
// refusing them would halt the scanner roughly every fifteen minutes.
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

// parseDrops reads a canonical unsigned integer count of drops.
//
// Every XRP amount on the wire is a decimal STRING of an integer — never a JSON
// number, never a float — because 1 XRP is exactly 1000000 drops and no other
// spelling of that is admitted. A sign or a leading zero would be a second
// spelling of one amount.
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
