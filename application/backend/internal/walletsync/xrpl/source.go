// Package xrpl adapts rippled's account_tx method to the wallet history sync
// engine: one native-XRP stream per wallet, backfilled straight from the node.
//
// # Why there is no explorer client here
//
// EVM needs Etherscan, Tron needs Tronscan and Bitcoin needs Esplora because a
// node cannot answer "what has this address ever done". rippled can: account_tx
// is a first-class node method over the account's own transaction index. So the
// history provider IS the node, and the only client this package needs is a few
// lines of JSON-RPC over net/http — taking the CALLER's context, for the reason
// internal/chainsync/xrpl/source.go documents at length (xrpl-go's rpc.Client
// builds its own context.Background() per attempt and sleeps between retries, so
// a cancelled sync cannot abort an in-flight call).
//
// # Why this does not compute its own amounts
//
// It does not compute amounts at all. Every entry account_tx returns is handed
// to internal/chainsync/xrpl's canonical Decoder, which derives each account's
// signed drops delta from metaData.AffectedNodes — partial payments, offer
// crossings and fee burns included. This adapter only picks OUR address's delta
// out of the decoded effects and re-denominates it. A second derivation here
// would be a second opinion about the same money.
//
// What IS duplicated is the JSON wire shape of metaData: chainsync's structs are
// unexported and account_tx nests the same object under a different envelope, so
// the tags below mirror them. That is mechanical shape, not interpretation.
package xrpl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/models"
	"fiatless/internal/walletsync"
)

// maxXRPLResponseBytes bounds one rippled response, matching the canonical
// scanner's ceiling.
const maxXRPLResponseBytes = 32 << 20

// ProviderRippled names this history provider in the durable cursor. It names
// the node's wire protocol rather than a vendor because the cursor encodes
// account_tx's marker semantics: resuming one against a differently-paginated
// index would replay from the wrong place.
const ProviderRippled walletsync.Provider = "rippled"

// StreamXRPLAccountTx is XRPL's single history stream. Issued currencies are not
// decoded in this deployment (see internal/chainsync/xrpl's AffectedNode note),
// so there is exactly one stream per wallet — the native one.
const StreamXRPLAccountTx walletsync.Stream = "xrpl_account_tx"

// xrpDecimals is fixed by the protocol: 1 XRP is 10^6 drops.
const xrpDecimals = 6

// rippleEpochOffset converts the Ripple epoch (2000-01-01T00:00:00Z) to Unix
// seconds. Duplicated from internal/chainsync/xrpl, where it is unexported; it
// is a protocol constant, not a shared decision.
const rippleEpochOffset = 946684800

// accountTxPageLimit is the page size asked of the node. Not configurable: the
// server clamps it to its own maximum anyway, so a knob here would only let a
// deployment ask for less work per round trip.
const accountTxPageLimit = 200

// accountTxAPIVersion is pinned, unlike the `ledger` call in chainsync which
// accepts both layouts.
//
// v1 reports a transaction's ledger hash nowhere in the account_tx response, and
// the canonical Decoder requires one. Pinning v2 is the price of reusing that
// decoder instead of forking its money derivation; it also hoists `hash` and
// `ledger_index` out of the transaction body, so a truncated body cannot yield a
// silently empty hash. A node too old for v2 fails the request loudly
// (invalidApiVersion) rather than degrading.
const accountTxAPIVersion = 2

// earliestLedger is account_tx's "as far back as this node has". A wallet with
// no cursor gets the whole available history, which is the entire point of the
// lane: an imported address may already carry transactions the forward-only
// scanner will never revisit.
const earliestLedger int64 = -1

type Config struct {
	// MaxPagesPerRun bounds one FetchWindow call so one wallet's decade of
	// history cannot monopolise an engine cycle and starve every other wallet.
	MaxPagesPerRun int
}

func (c Config) withDefaults() Config {
	if c.MaxPagesPerRun <= 0 {
		c.MaxPagesPerRun = 4
	}
	return c
}

type Source struct {
	blockchainID  uuid.UUID
	nativeTokenID uuid.UUID
	addresses     func() ([]string, error)
	url           string
	client        *http.Client
	decoder       *chainxrpl.Decoder
	config        Config
}

// NewSource builds the adapter. client must carry the deployment's rate-limited
// transport; nil is refused rather than defaulted, for the reason chainsync's
// SourceConfig gives — an unlimited backfill against a shared public node gets
// the deployment banned, silently, at 3am.
func NewSource(
	blockchainID uuid.UUID,
	nativeTokenID uuid.UUID,
	addresses func() ([]string, error),
	nodeURL string,
	client *http.Client,
	config Config,
) (*Source, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("XRPL wallet sync requires a blockchain ID")
	}
	if nativeTokenID == uuid.Nil {
		return nil, errors.New("XRPL wallet sync requires the native token ID")
	}
	if addresses == nil || client == nil {
		return nil, errors.New("XRPL wallet sync requires an address source and an HTTP client")
	}
	if strings.TrimSpace(nodeURL) == "" {
		return nil, errors.New("XRPL wallet sync requires a JSON-RPC URL")
	}
	// The decoder stamps ChainAssetID onto every effect it emits. This adapter
	// keys its Movement off job.TokenID instead, so the value never leaves this
	// package — it only has to be non-nil for NewDecoder to accept it.
	decoder, err := chainxrpl.NewDecoder(chainxrpl.Asset{ChainAssetID: nativeTokenID})
	if err != nil {
		return nil, err
	}
	return &Source{
		blockchainID: blockchainID, nativeTokenID: nativeTokenID,
		addresses: addresses, url: strings.TrimSpace(nodeURL), client: client,
		decoder: decoder, config: config.withDefaults(),
	}, nil
}

func (s *Source) Provider() walletsync.Provider { return ProviderRippled }
func (s *Source) BlockchainID() uuid.UUID       { return s.blockchainID }

// Jobs enumerates one native stream per wallet address.
func (s *Source) Jobs(context.Context) ([]walletsync.StreamJob, error) {
	addresses, err := s.addresses()
	if err != nil {
		return nil, fmt.Errorf("list XRPL wallet addresses: %w", err)
	}
	jobs := make([]walletsync.StreamJob, 0, len(addresses))
	for _, address := range addresses {
		trimmed := strings.TrimSpace(address)
		if trimmed == "" {
			continue
		}
		jobs = append(jobs, walletsync.StreamJob{
			Stream: StreamXRPLAccountTx,
			// EXACTLY as stored, never folded. The XRPL classic address is
			// base58check on the ripple alphabet and is case-significant; the
			// ledger address is also the dedup identity, so a folded spelling
			// would both fail to match and double-count.
			WalletAddress: trimmed,
			TokenID:       s.nativeTokenID,
			TokenDecimals: xrpDecimals,
		})
	}
	return jobs, nil
}

// FetchWindow walks one account's confirmed history forward from the cursor.
//
// The walk is bounded above by the VALIDATED ledger index and nothing else. A
// validated ledger on XRPL is final — consensus either validated it or it does
// not exist — while an unvalidated one can still be replaced. The engine's
// writes are not conditional on a later re-check, so a credit taken from an
// unvalidated ledger could end up with no chain behind it.
func (s *Source) FetchWindow(
	ctx context.Context, job walletsync.StreamJob, cursor walletsync.Cursor,
) (walletsync.WindowResult, error) {
	if job.Stream != StreamXRPLAccountTx {
		return walletsync.WindowResult{}, fmt.Errorf(
			"XRPL wallet sync cannot serve stream %q", job.Stream)
	}
	// The decoder canonicalizes every address it reports, so a stored address in
	// any other spelling would match no effect and this wallet would report an
	// empty history forever, with no error anywhere. Checking it here turns that
	// silence into one failing cursor.
	if err := requireCanonical(job.WalletAddress); err != nil {
		return walletsync.WindowResult{}, err
	}

	token, err := parsePageToken(cursor.LastPageToken)
	if err != nil {
		return walletsync.WindowResult{}, err
	}

	// Inclusive resume: the cursor names the last ledger this stream committed,
	// and that ledger is re-read. A busy account can have more transactions in
	// one ledger than a window's page budget, so resuming at cursor+1 would skip
	// whatever was left. Re-reading is free — persistence is idempotent.
	minLedger := earliestLedger
	if cursor.LastBlockNumber != nil {
		minLedger = *cursor.LastBlockNumber
	}

	var maxLedger int64
	marker := json.RawMessage(nil)
	switch {
	case token != nil && len(token.Marker) > 0 && token.Min == minLedger:
		// A drain is in progress. Its upper bound is PINNED in the token rather
		// than re-read from the node: a marker identifies a position inside one
		// specific [min,max] query, so re-querying the validated head here would
		// hand the node a marker issued against a different range.
		maxLedger, marker = token.Max, token.Marker
	default:
		// Either no drain is in progress, or the token's range no longer matches
		// the one this cursor would query — which the engine makes reachable, as
		// a backfill run and the recurring run may interleave on one cursor row
		// and one of them can commit a new LastBlockNumber under the other. The
		// stale marker is REFUSED rather than sent with a range it was not issued
		// for; the range simply restarts at its first page. Erroring instead
		// would wedge the cursor permanently, because the bad token is durable.
		if maxLedger, err = s.validatedLedgerIndex(ctx); err != nil {
			return walletsync.WindowResult{}, err
		}
	}
	if maxLedger < minLedger {
		// No ledger has been validated since the last commit. Nothing to walk,
		// and asking the node for an inverted range is an error, not an empty
		// answer.
		return walletsync.WindowResult{Next: cursor, Done: true}, nil
	}

	var movements []walletsync.Movement
	done := false
	for page := 0; page < s.config.MaxPagesPerRun; page++ {
		response, fetchErr := s.accountTx(ctx, job.WalletAddress, minLedger, maxLedger, marker)
		if fetchErr != nil && page == 0 && len(marker) > 0 {
			// A marker is durable in this cursor but is only meaningful to the
			// node that ISSUED it: one load-balanced URL is several backends, and
			// a backend that pruned the old end of the range — the end a forward
			// walk sits at — refuses it. Returning the error here would wedge the
			// stream FOREVER, because the token survives the failure and every
			// later run replays the same refused marker. Dropping it restarts the
			// range at its first page, which re-reads rows already persisted; that
			// is idempotent, unlike never reading them again.
			marker = nil
			response, fetchErr = s.accountTx(ctx, job.WalletAddress, minLedger, maxLedger, nil)
		}
		if fetchErr != nil {
			return walletsync.WindowResult{}, fetchErr
		}
		for index, entry := range response.Transactions {
			movement, ok, movementErr := s.movement(job, entry)
			if movementErr != nil {
				return walletsync.WindowResult{}, fmt.Errorf(
					"XRPL account_tx entry %d for %s: %w", index, job.WalletAddress, movementErr)
			}
			if ok {
				movements = append(movements, movement)
			}
		}
		// rippled omits the marker on the last page of a range; encoding/json
		// decodes an explicit `null` to a nil RawMessage, so both spellings of
		// "no more pages" land on len == 0 here.
		marker = response.Marker
		if len(marker) == 0 {
			done = true
			break
		}
	}

	next := cursor
	if done {
		// The high-water mark is committed ONLY when the range is fully drained.
		// Committing it mid-drain would claim [min,max] was synced while the
		// pages past the marker were never read, and the forward-only cursor
		// would never come back for them.
		high := maxLedger
		next.LastBlockNumber = &high
		next.LastPageToken = idlePageToken()
	} else {
		next.LastPageToken = encodePageToken(minLedger, maxLedger, marker)
	}
	return walletsync.WindowResult{Movements: movements, Next: next, Done: done}, nil
}

// movement reduces one account_tx entry to this wallet's signed ledger effect.
//
// A FAILED transaction is deliberately NOT filtered out. A tec-class failure is
// included in the ledger and still burns its fee, so the signer's XRP balance
// really did fall — and because the amount comes from the AccountRoot delta
// rather than the instruction, that burn is already the whole and only movement
// the decoder reports. Dropping tec transactions would leave the balance in this
// database permanently higher than the chain's.
//
// The second return reports whether this wallet moved at all. An entry can be in
// an account's history because the account was merely mentioned — an IOU payment
// settled entirely on RippleState entries is the ordinary case, and this
// deployment does not decode issued currencies. That contributes no movement,
// which is different from a zero-amount movement and different again from an
// error that would wedge the stream.
func (s *Source) movement(
	job walletsync.StreamJob, entry accountTxEntry,
) (walletsync.Movement, bool, error) {
	// Only CONFIRMED history may be recorded. The walk is already bounded at the
	// validated index, so an entry inside it that reports otherwise means the
	// node answered with data it had no business including — and skipping it
	// would advance the cursor past a transaction nobody looks at again.
	if entry.Validated == nil {
		return walletsync.Movement{}, false, errors.New("node did not report whether the entry is validated")
	}
	if !*entry.Validated {
		return walletsync.Movement{}, false, errors.New("node returned an unvalidated entry inside a validated range")
	}
	if entry.TxJSON == nil {
		return walletsync.Movement{}, false, errors.New("entry has no transaction body")
	}
	if len(entry.Meta) == 0 {
		// Without metadata there is no record of what moved: the transaction
		// would decode as a fee-only burn and every deposit in it would vanish.
		return walletsync.Movement{}, false, errors.New("entry has no metadata")
	}
	var meta transactionMeta
	if err := json.Unmarshal(entry.Meta, &meta); err != nil {
		return walletsync.Movement{}, false, fmt.Errorf("decode metadata: %w", err)
	}

	blockTime, err := entry.blockTime()
	if err != nil {
		return walletsync.Movement{}, false, err
	}

	decoded, err := s.decoder.Decode(chainxrpl.Observation{
		TxHash:      entry.Hash,
		LedgerHash:  entry.LedgerHash,
		LedgerIndex: entry.LedgerIndex,
		// The metadata's TransactionIndex is the canonical position; the decoder
		// only range-checks it here, but passing 0 for everything would be a lie
		// about a field that identifies the transaction within its ledger.
		TransactionIndex:  meta.TransactionIndex,
		Account:           entry.TxJSON.Account,
		Destination:       entry.TxJSON.Destination,
		DestinationTag:    entry.TxJSON.DestinationTag,
		TransactionType:   entry.TxJSON.TransactionType,
		FeeDrops:          entry.TxJSON.Fee,
		TransactionResult: meta.TransactionResult,
		AffectedNodes:     affectedNodesOf(meta.AffectedNodes),
	})
	if err != nil {
		return walletsync.Movement{}, false, err
	}
	if len(decoded.Events) == 0 {
		return walletsync.Movement{}, false, nil
	}

	for _, effect := range decoded.Events[0].Effects {
		if effect.Address != job.WalletAddress {
			continue
		}
		// RawAmount is the signed drops delta as an integer string; scaling it by
		// the fixed exponent keeps every drop, where a float step would not.
		amount, amountErr := decimal.NewFromString(effect.RawAmount)
		if amountErr != nil {
			return walletsync.Movement{}, false, fmt.Errorf(
				"decoded amount %q: %w", effect.RawAmount, amountErr)
		}
		amount = amount.Shift(-xrpDecimals)

		// The fee is INFORMATIONAL on this row: the ledger balance is SUM(amount)
		// and the fee is already inside the AccountRoot delta above. It is
		// attributed only where it was actually paid — the signer — so a payee is
		// never shown their payer's costs.
		fee := decimal.Zero
		if decoded.SenderAddress == job.WalletAddress && decoded.RawFee != nil {
			parsed, feeErr := decimal.NewFromString(*decoded.RawFee)
			if feeErr != nil {
				return walletsync.Movement{}, false, fmt.Errorf(
					"decoded fee %q: %w", *decoded.RawFee, feeErr)
			}
			fee = parsed.Shift(-xrpDecimals)
		}

		movementType := models.TransactionTypeDeposit
		if amount.IsNegative() {
			movementType = models.TransactionTypeWithdraw
		}
		return walletsync.Movement{
			// The decoder already put the hash in this deployment's single
			// spelling: 0x-prefixed lowercase, not rippled's uppercase bare hex.
			TxID:          decoded.TxHash,
			TokenID:       job.TokenID,
			LedgerAddress: job.WalletAddress,
			Amount:        amount,
			Fee:           fee,
			Type:          movementType,
			BlockTime:     blockTime,
		}, true, nil
	}
	return walletsync.Movement{}, false, nil
}

// requireCanonical refuses a wallet address that is not the exact re-encoding of
// its own account ID. Deliberately no case folding: base58check on the ripple
// alphabet is case-significant, so lowering an address yields a string no valid
// address equals and every predicate over it matches NOTHING.
func requireCanonical(address string) error {
	_, accountID, err := addresscodec.DecodeClassicAddressToAccountID(address)
	if err != nil {
		return fmt.Errorf("XRPL wallet address %q is not a classic address: %v", address, err)
	}
	canonical, err := addresscodec.EncodeAccountIDToClassicAddress(accountID)
	if err != nil {
		return fmt.Errorf("XRPL wallet address %q could not be re-encoded: %v", address, err)
	}
	if canonical != address {
		return fmt.Errorf(
			"XRPL wallet address %q is not canonical (want %q); no decoded effect would ever match it",
			address, canonical)
	}
	return nil
}

// pageToken carries an account_tx marker together with the EXACT range it was
// issued against. The marker alone is meaningless — rippled defines it only
// within one [ledger_index_min, ledger_index_max] query — so storing the range
// beside it is what lets a resumed run tell a usable marker from a stale one.
type pageToken struct {
	Min    int64           `json:"min"`
	Max    int64           `json:"max"`
	Marker json.RawMessage `json:"marker,omitempty"`
}

// parsePageToken reads the cursor's opaque token. A token that does not parse is
// an ERROR, not an empty token: something wrote a value this code does not
// understand, and guessing "no drain in progress" would commit a high-water mark
// over pages that were never read.
func parsePageToken(raw *string) (*pageToken, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, nil
	}
	var token pageToken
	if err := json.Unmarshal([]byte(*raw), &token); err != nil {
		return nil, fmt.Errorf("XRPL wallet sync page token %q is unreadable: %w", *raw, err)
	}
	return &token, nil
}

func encodePageToken(minLedger, maxLedger int64, marker json.RawMessage) *string {
	encoded, err := json.Marshal(pageToken{Min: minLedger, Max: maxLedger, Marker: marker})
	if err != nil {
		// The struct is three plain fields plus a RawMessage the node just sent
		// us; there is no reachable encoding failure. Falling back to "no drain"
		// re-walks the range, which is safe.
		return idlePageToken()
	}
	text := string(encoded)
	return &text
}

// idlePageToken is the "no drain in progress" marker. The engine's cursor merge
// overwrites a page token only when the source supplies one and has no way to
// clear it, so a finished drain must write an explicitly empty token rather than
// leaving the spent marker behind.
func idlePageToken() *string {
	empty := "{}"
	return &empty
}

// --- rippled JSON-RPC ---------------------------------------------------------

// accountTxResult is the `result` object of an account_tx response.
type accountTxResult struct {
	Transactions []accountTxEntry `json:"transactions"`
	// Marker is absent on the last page of a range.
	Marker       json.RawMessage `json:"marker"`
	Status       string          `json:"status"`
	Error        string          `json:"error"`
	ErrorMessage string          `json:"error_message"`
}

// accountTxEntry is one transaction as api_version 2 spells it: identity and
// validation hoisted to the envelope, the instruction under tx_json, the outcome
// under meta.
type accountTxEntry struct {
	Hash        string           `json:"hash"`
	LedgerHash  string           `json:"ledger_hash"`
	LedgerIndex uint64           `json:"ledger_index"`
	Meta        json.RawMessage  `json:"meta"`
	TxJSON      *transactionBody `json:"tx_json"`
	// Validated is a pointer so "the node did not say" is distinguishable from
	// "the node said no". Defaulting an absent flag either way decides whether
	// unconfirmed money is recorded.
	Validated *bool `json:"validated"`
	// CloseTimeISO is v2's ledger close time.
	CloseTimeISO string `json:"close_time_iso"`
}

type transactionBody struct {
	Account         string  `json:"Account"`
	Destination     *string `json:"Destination"`
	DestinationTag  *uint32 `json:"DestinationTag"`
	TransactionType string  `json:"TransactionType"`
	Fee             string  `json:"Fee"`
	// Date is the ledger close time in the Ripple epoch, still reported inside
	// the transaction body under v2.
	Date *int64 `json:"date"`
}

// blockTime is the ledger close time, and it is REQUIRED.
//
// A nil BlockTime makes the engine stamp the row with time.Now(). On a live
// scanner that is a rounding error; on a history backfill it dates every
// transaction a wallet ever made to the moment the wallet was imported, which
// silently reorders the ledger. Refusing is the only honest option.
func (e accountTxEntry) blockTime() (*time.Time, error) {
	if trimmed := strings.TrimSpace(e.CloseTimeISO); trimmed != "" {
		parsed, err := time.Parse(time.RFC3339, trimmed)
		if err != nil {
			return nil, fmt.Errorf("close time %q is not RFC3339: %w", trimmed, err)
		}
		stamp := parsed.UTC()
		return &stamp, nil
	}
	if e.TxJSON != nil && e.TxJSON.Date != nil {
		stamp := time.Unix(*e.TxJSON.Date+rippleEpochOffset, 0).UTC()
		return &stamp, nil
	}
	return nil, errors.New("entry reports no ledger close time")
}

// transactionMeta and the types under it mirror the unexported wire structs in
// internal/chainsync/xrpl/source.go: account_tx returns the same metaData object
// the `ledger` command does, and Go cannot share an unexported type across
// packages. Only the JSON shape is duplicated — every judgement about what the
// numbers MEAN stays in the one decoder.
type transactionMeta struct {
	TransactionIndex  uint64             `json:"TransactionIndex"`
	TransactionResult string             `json:"TransactionResult"`
	AffectedNodes     []metaAffectedNode `json:"AffectedNodes"`
}

type metaAffectedNode struct {
	CreatedNode  *metaNode `json:"CreatedNode"`
	ModifiedNode *metaNode `json:"ModifiedNode"`
	DeletedNode  *metaNode `json:"DeletedNode"`
}

type metaNode struct {
	LedgerEntryType string      `json:"LedgerEntryType"`
	NewFields       *metaFields `json:"NewFields"`
	FinalFields     *metaFields `json:"FinalFields"`
	PreviousFields  *metaFields `json:"PreviousFields"`
}

type metaFields struct {
	Account string `json:"Account"`
	// Balance is raw because its JSON type carries meaning: a quoted drops
	// integer on an AccountRoot, a {currency,issuer,value} object on a
	// RippleState. Typing it as a string would make every issued-currency
	// transaction fail to parse and take the stream down with it.
	Balance json.RawMessage `json:"Balance"`
}

func affectedNodesOf(nodes []metaAffectedNode) []chainxrpl.AffectedNode {
	converted := make([]chainxrpl.AffectedNode, 0, len(nodes))
	for _, node := range nodes {
		switch {
		case node.CreatedNode != nil:
			converted = append(converted, affectedNodeOf(node.CreatedNode, true))
		case node.ModifiedNode != nil:
			converted = append(converted, affectedNodeOf(node.ModifiedNode, false))
		case node.DeletedNode != nil:
			converted = append(converted, affectedNodeOf(node.DeletedNode, false))
		}
	}
	return converted
}

func affectedNodeOf(node *metaNode, created bool) chainxrpl.AffectedNode {
	converted := chainxrpl.AffectedNode{EntryType: node.LedgerEntryType, Created: created}
	fields := node.NewFields
	if fields == nil {
		fields = node.FinalFields
	}
	if fields != nil {
		converted.Account = fields.Account
		converted.Balance = dropsOf(fields.Balance)
	}
	if node.PreviousFields != nil {
		converted.PreviousBalance = dropsOf(node.PreviousFields.Balance)
	}
	return converted
}

// dropsOf returns the XRP drops string of a Balance field, or nil where the
// field is absent or is an issued-currency object rather than XRP. A nil here is
// how an IOU-only transaction ends up contributing nothing.
func dropsOf(raw json.RawMessage) *string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return &value
}

func (s *Source) accountTx(
	ctx context.Context, address string, minLedger, maxLedger int64, marker json.RawMessage,
) (accountTxResult, error) {
	params := map[string]any{
		"api_version":      accountTxAPIVersion,
		"account":          address,
		"ledger_index_min": minLedger,
		"ledger_index_max": maxLedger,
		"limit":            accountTxPageLimit,
		// Oldest first, so an interrupted drain leaves its unread pages at the
		// NEW end of the range. Combined with committing the high-water mark only
		// on completion, progress is always a true prefix of the range.
		"forward": true,
		"binary":  false,
	}
	if len(marker) > 0 {
		params["marker"] = marker
	}
	var result accountTxResult
	if err := s.call(ctx, "account_tx", params, &result); err != nil {
		return accountTxResult{}, err
	}
	if result.Error != "" || result.Status == "error" {
		return accountTxResult{}, fmt.Errorf("XRPL node rejected account_tx: %s %s",
			result.Error, result.ErrorMessage)
	}
	return result, nil
}

// validatedLedgerIndex is the walk's upper bound. Deliberately not the closed
// ledger: a closed-but-unvalidated ledger can still be replaced, and history
// taken from one would be a credit with no chain behind it.
func (s *Source) validatedLedgerIndex(ctx context.Context) (int64, error) {
	var result struct {
		LedgerIndex  int64  `json:"ledger_index"`
		Validated    bool   `json:"validated"`
		Status       string `json:"status"`
		Error        string `json:"error"`
		ErrorMessage string `json:"error_message"`
	}
	if err := s.call(ctx, "ledger", map[string]any{"ledger_index": "validated"}, &result); err != nil {
		return 0, err
	}
	if result.Error != "" || result.Status == "error" {
		return 0, fmt.Errorf("XRPL node rejected the ledger request: %s %s",
			result.Error, result.ErrorMessage)
	}
	if !result.Validated || result.LedgerIndex <= 0 {
		return 0, errors.New("XRPL node reported no validated ledger")
	}
	return result.LedgerIndex, nil
}

// call issues one rippled JSON-RPC command on the CALLER's context.
func (s *Source) call(ctx context.Context, method string, params map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{
		"method": method,
		"params": []any{params},
	})
	if err != nil {
		return fmt.Errorf("encode XRPL %s request: %w", method, err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build XRPL %s request: %w", method, err)
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := s.client.Do(request)
	if err != nil {
		return fmt.Errorf("call XRPL %s: %w", method, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("XRPL node returned HTTP %d for %s", response.StatusCode, method)
	}
	// rippled reports command failures inside a 200 response, so each caller
	// inspects result.error itself; the status code alone would read a rejected
	// query as an empty but successful one.
	envelope := struct {
		Result json.RawMessage `json:"result"`
	}{}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxXRPLResponseBytes)).
		Decode(&envelope); err != nil {
		return fmt.Errorf("decode XRPL %s response: %w", method, err)
	}
	if len(envelope.Result) == 0 {
		return fmt.Errorf("XRPL %s response has no result", method)
	}
	if err := json.Unmarshal(envelope.Result, out); err != nil {
		return fmt.Errorf("decode XRPL %s result: %w", method, err)
	}
	return nil
}

var _ walletsync.Source = (*Source)(nil)
