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
// Unlike Tron's there is no allowlist map here: this decoder emits XRP effects
// only. See AffectedNode for the issued-currency ceiling.
type Asset struct {
	ChainAssetID uuid.UUID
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
//
// ponytail: XRP only. RippleState (issued currency / IOU) entries are ignored
// here — their Balance is a {currency,issuer,value} object on the xrpl_decimal
// amount model with a signed high/low-account convention, and nothing in this
// deployment provisions a chain_assets row for one yet. Add a trust-line
// allowlist keyed `xrpl:<currency>:<issuer>` when issued currencies ship.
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
}

var _ scan.Decoder[Observation] = (*Decoder)(nil)

func NewDecoder(native Asset) (*Decoder, error) {
	if native.ChainAssetID == uuid.Nil {
		return nil, fmt.Errorf("%w: native chain asset ID is required", ErrInvalidConfiguration)
	}
	return &Decoder{native: native}, nil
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
	if fee.Sign() > 0 {
		payerMoved := false
		for _, effect := range effects {
			if effect.Address == account {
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

// effects emits one signed effect per AccountRoot whose XRP balance moved.
//
// These do not net to zero and are not supposed to: the fee is destroyed, so a
// simple payment debits sender by amount+fee and credits recipient by amount.
func (d *Decoder) effects(
	observation Observation, account string, succeeded bool, fee *big.Int,
) ([]scan.Effect, error) {
	deltas := make([]accountDelta, 0, len(observation.AffectedNodes))
	seen := make(map[string]struct{}, len(observation.AffectedNodes))

	for index, node := range observation.AffectedNodes {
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

	// AffectedNodes arrives in rippled's internal ledger-index order, which is
	// deterministic but carries no meaning here. Sorting by address pins
	// EffectIndex to the content of the transaction, so re-reading the same
	// transaction from a different node cannot produce a different canonical
	// digest. Byte order, never case-folded: see normalizeAddress.
	sort.Slice(deltas, func(i, j int) bool { return deltas[i].address < deltas[j].address })

	negatedFee := new(big.Int).Neg(fee)
	effects := make([]scan.Effect, 0, len(deltas))
	for index, delta := range deltas {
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
			EffectIndex:  index,
			ChainAssetID: d.native.ChainAssetID,
			Address:      delta.address,
			Amount:       amount,
			RawAmount:    delta.drops.String(),
			Kind:         kind,
		})
	}
	return effects, nil
}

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
