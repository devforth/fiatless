// Package xrpl implements bounded, historical XRP Ledger imports.
//
// # Why the node is both the discovery source and the ledger source
//
// EVM needs Etherscan and Tron needs Tronscan because a node of those chains
// cannot answer "what has this address ever done". rippled can: account_tx is a
// first-class node method over the account's own transaction index. So there is
// no explorer here and no second trust domain.
//
// What account_tx is deliberately NOT used for is the contents of a
// transaction. It returns the whole thing — tx_json, metaData, the lot — and
// decoding that here would be a second derivation of the same money, differing
// from the live scanner's by whatever the two implementations disagree about.
// Instead this adapter takes the one answer only account_tx can give, WHICH
// LEDGERS touched this address, and reads those ledgers through the same Source
// the live scanner uses, decoded by the same Decoder. History and live therefore
// produce identical canonical output by construction rather than by careful
// agreement.
//
// The cost is one `ledger` call per ledger that actually touched the wallet. For
// a freshly allocated deposit wallet that is usually zero.
//
// # One stream, native only
//
// Issued currencies are not decoded in this deployment (see
// internal/chainsync/xrpl/runtimeassets for why that absence is the safety
// mechanism), so there is exactly one asset standard and one walk. That is why
// this adapter has no per-asset phase machinery: there is no second thing to
// walk, and inventing one would be a cursor position nothing advances.
package xrpl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	xrpllive "fiatless/internal/chainsync/xrpl/live"
	"fiatless/internal/historybackfill"
)

// sentinels are the proven conditions Classify may call permanent: a decoder
// complaint about the data, and rippled refusing the account itself.
var sentinels = []historybackfill.Sentinel{
	{Err: chainxrpl.ErrInvalidObservation, Code: "history_xrpl_malformed_observation"},
	{Err: chainxrpl.ErrInvalidConfiguration, Code: "history_xrpl_malformed_observation"},
	{Err: ErrAccountRejected, Code: "history_xrpl_provider_rejected"},
}

const (
	// ProviderRippled names the discovery source. It names the node's wire
	// protocol rather than a vendor because the cursor encodes account_tx's
	// marker semantics: resuming one against a differently-paginated index would
	// replay from the wrong place.
	ProviderRippled = "rippled"
	StreamHistory   = "xrpl_history"

	cursorVersion = 1
	// defaultPageSize is well under rippled's own clamp: every discovered ledger
	// costs a full `ledger` read, and a bounded backfill competes with the live
	// scanner for the same node.
	defaultPageSize = 100
	maximumPageSize = 400

	// MainnetFloorLedger is the oldest ledger version that exists on the XRP
	// Ledger mainnet at all: ledgers 1-32569 were lost in 2012 and no server can
	// serve them. It is therefore the strongest floor a mainnet deployment can
	// demand, and demanding anything lower would fail against a perfect archive.
	MainnetFloorLedger int64 = 32570
	// DefaultFloorLedger is the floor for a network whose whole history is
	// available from its first ledger.
	DefaultFloorLedger int64 = 1
)

// DiscoveryPage is one page of the forward walk over an account's transaction
// index. Marker is rippled's opaque resume token, absent on the last page of a
// range.
//
// SearchedMin/SearchedMax are the range the SERVER reports having searched.
// They exist because "no more pages" and "this node pruned the rest" arrive on
// the wire as the same empty answer, and only the server's own account of the
// range it covered separates them.
type DiscoveryPage struct {
	Ledgers     []int64
	Marker      json.RawMessage
	SearchedMin int64
	SearchedMax int64
}

// Discovery is the node capability this adapter needs: which ledgers has an
// account appeared in, inside one closed range.
//
// The range is passed in and never chosen here. rippled defines a marker only
// within the [min,max] query that issued it, so the bounds and the marker are
// one indivisible position — which is exactly what makes the frozen boundary
// enforceable rather than advisory.
type Discovery interface {
	LedgersForAccount(
		ctx context.Context,
		account string,
		minLedger, maxLedger int64,
		marker json.RawMessage,
		limit int,
	) (DiscoveryPage, error)
}

// LedgerSource produces the observations for one validated ledger.
// *chainxrpl.Source satisfies it, which is the point: the live scanner reads
// through the same call, and it refuses an unvalidated ledger for both of them.
type LedgerSource interface {
	Block(ctx context.Context, position uint64) (scan.BlockEnvelope[chainxrpl.Observation], error)
}

type Config struct {
	PageSize int
	// FloorLedger is the oldest ledger this deployment asserts its node can
	// serve, and it is the completeness contract of the whole lane: the walk is
	// issued against [FloorLedger, H] and every response must report having
	// searched at least that range. A pruning node clamps the range instead of
	// erroring, so without this the lane would drain, find nothing older than the
	// node's retention window, and mark the wallet 'completed' — a permanent,
	// silent claim to have read history it never saw.
	//
	// Zero is refused rather than defaulted. The right value is a property of the
	// network and of the node an operator provisioned, and guessing it here would
	// reintroduce exactly the unproven assumption this field exists to remove.
	FloorLedger int64
}

func (c Config) withDefaults() (Config, error) {
	if c.PageSize == 0 {
		c.PageSize = defaultPageSize
	}
	if c.PageSize < 1 || c.PageSize > maximumPageSize {
		return Config{}, fmt.Errorf(
			"XRPL history page size must be between 1 and %d", maximumPageSize)
	}
	if c.FloorLedger <= 0 {
		return Config{}, errors.New(
			"XRPL history requires a positive floor ledger: it is the range the node " +
				"must prove it searched, and without one a pruned node completes wallets " +
				"whose older history was never read")
	}
	return c, nil
}

// Adapter is immutable after construction and safe for concurrent use.
type Adapter struct {
	key       historybackfill.AdapterKey
	discovery Discovery
	ledgers   LedgerSource
	decoder   *chainxrpl.Decoder
	config    Config
	now       func() time.Time
}

func NewAdapter(
	blockchainID uuid.UUID,
	discovery Discovery,
	ledgers LedgerSource,
	decoder *chainxrpl.Decoder,
	config Config,
) (*Adapter, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("XRPL history adapter requires a blockchain id")
	}
	if discovery == nil || ledgers == nil || decoder == nil {
		return nil, errors.New(
			"XRPL history adapter requires discovery, a ledger source and a decoder")
	}
	resolved, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	return &Adapter{
		key: historybackfill.AdapterKey{
			BlockchainID: blockchainID, Provider: ProviderRippled, Stream: StreamHistory,
		},
		discovery: discovery, ledgers: ledgers, decoder: decoder,
		config: resolved, now: time.Now,
	}, nil
}

func (a *Adapter) Key() historybackfill.AdapterKey { return a.key }

// cursor carries TWO positions, and both are load-bearing.
//
// Max is the ceiling the walk was issued against, and it is repeated here rather
// than re-derived because a marker is meaningless outside the exact range that
// produced it. Checking it against the job's frozen boundary on every delivery is
// what makes "history never chases the head" a property of the code rather than
// of the caller: there is no path here that reads the node's current validated
// ledger, and a cursor whose ceiling is not the frozen one is refused instead of
// being resumed against a range it was not issued for.
//
// Marker is where inside that range the walk has reached. An absent marker on a
// returned page means the range is fully drained, and only then is the job done.
//
// The walk is FORWARD (oldest first). rippled's default is newest-first, and a
// backward walk's progress is a suffix of the range: an interrupted one leaves
// its unread pages at the OLD end, so a resume that lost its marker would skip
// them permanently. Forward makes progress a true prefix, which is recoverable
// by re-reading — and re-reading is free, because canonical events are keyed.
type cursor struct {
	Version int             `json:"v"`
	Max     int64           `json:"max"`
	Marker  json.RawMessage `json:"marker,omitempty"`
}

func parseCursor(raw json.RawMessage) (cursor, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return cursor{}, errors.New("cursor must be a JSON object")
	}
	if len(object) == 0 {
		return cursor{Version: cursorVersion}, nil
	}
	var state cursor
	if err := json.Unmarshal(raw, &state); err != nil {
		return cursor{}, err
	}
	if state.Version != cursorVersion {
		return cursor{}, fmt.Errorf("unsupported XRPL history cursor version %d", state.Version)
	}
	if state.Max < 0 {
		return cursor{}, errors.New("XRPL history cursor ceiling cannot be negative")
	}
	return state, nil
}

// FetchPage discovers one page of ledgers and imports them.
func (a *Adapter) FetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	page, err := a.fetchPage(ctx, job)
	if err != nil {
		return historybackfill.Page{}, historybackfill.Classify(ctx, "history_xrpl", err, sentinels...)
	}
	return page, nil
}

func (a *Adapter) fetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	if job.Stream != StreamHistory || job.Provider != ProviderRippled {
		return historybackfill.Page{}, historybackfill.PermanentFailure(
			"history_xrpl_stream_mismatch",
			fmt.Errorf("job stream %s/%s is not this adapter's", job.Provider, job.Stream))
	}
	boundary, err := historybackfill.ParseBoundary(json.RawMessage(job.FrozenUpperBoundary), xrpllive.Stream)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_boundary_invalid", err)
	}
	state, err := parseCursor(job.OpaqueCursor)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_cursor_invalid", err)
	}
	// The frozen boundary is the ONLY ceiling this adapter ever queries. A cursor
	// carrying a different one holds a marker issued against a range that is not
	// this job's, and sending it would ask the node to resume a walk it never
	// started.
	if state.Max != 0 && state.Max != boundary.Position {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_cursor_range_drift",
			fmt.Errorf("cursor ceiling %d is not the frozen boundary %d",
				state.Max, boundary.Position))
	}

	if a.config.FloorLedger > boundary.Position {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_floor_above_boundary",
			fmt.Errorf("configured floor ledger %d is above the frozen boundary %d",
				a.config.FloorLedger, boundary.Position))
	}
	discovered, err := a.discovery.LedgersForAccount(
		ctx, job.Address, a.config.FloorLedger, boundary.Position, state.Marker, a.config.PageSize)
	if err != nil {
		return historybackfill.Page{}, err
	}
	if err := verifySearchedRange(discovered, a.config.FloorLedger, boundary.Position); err != nil {
		return historybackfill.Page{}, err
	}
	// Defence in depth against a node that ignores ledger_index_max. Live
	// scanning owns everything from H+1, so importing above it would read a
	// ledger the live lane is still responsible for.
	kept := discovered.Ledgers[:0]
	for _, ledger := range discovered.Ledgers {
		if ledger > 0 && ledger <= boundary.Position {
			kept = append(kept, ledger)
		}
	}

	transactions, err := a.importLedgers(ctx, job, kept)
	if err != nil {
		return historybackfill.Page{}, err
	}

	batch, err := historybackfill.NewBatch(job, boundary, transactions, a.now().UTC())
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_batch_invalid", err)
	}
	// rippled omits the marker on the last page of a range, but nothing stops a
	// node or a proxy from spelling it as an explicit JSON null, and encoding/json
	// decodes that into a FOUR-BYTE RawMessage rather than a nil one. Both
	// spellings have to mean the same thing here: treating null as a live marker
	// sends it straight back, the identical next response trips the stall guard
	// below, and a healthy wallet fails permanently at history_sync_status.
	if isAbsentMarker(discovered.Marker) {
		// A terminal page must not advance the cursor — the worker compares it
		// against the previous one and a terminal page is allowed to repeat.
		return historybackfill.Page{
			OpaqueCursor: append(json.RawMessage(nil), job.OpaqueCursor...),
			Payload:      batch, Done: true,
		}, nil
	}
	if bytes.Equal(discovered.Marker, state.Marker) {
		// The node handed back the marker it was given. Accepting it walks one
		// page until the attempt budget is gone; refusing says so once.
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_cursor_stalled",
			errors.New("XRPL account_tx returned the marker it was resumed from"))
	}
	encoded, err := json.Marshal(cursor{
		Version: cursorVersion, Max: boundary.Position, Marker: discovered.Marker,
	})
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_cursor_encoding_failed", err)
	}
	return historybackfill.Page{OpaqueCursor: encoded, Payload: batch, Done: false}, nil
}

// verifySearchedRange turns the server's own account of what it read into a
// refusal, and it is the difference between a proof and a proxy.
//
// account_tx does not fail when it cannot serve the range it was given: it
// silently narrows the search to the ledgers the server holds and reports the
// narrowed bounds. The page that comes back from a pruned node is therefore
// indistinguishable from the last page of a complete walk — same shape, no
// marker, no error — and accepting it marks the wallet 'completed' having never
// read the history it claims to have imported. That claim is permanent: nothing
// re-runs a completed job, and every consolidation query trusts the flag.
//
// A missing range is refused too, rather than assumed complete. A proxy or a
// server that omits the fields has told us nothing, and "told us nothing" must
// not read as "told us it was fine".
func verifySearchedRange(page DiscoveryPage, floor, boundary int64) error {
	if page.SearchedMin <= 0 || page.SearchedMax <= 0 {
		return historybackfill.PermanentFailure("history_xrpl_range_unproven",
			fmt.Errorf("XRPL account_tx reported no searched range for [%d, %d]", floor, boundary))
	}
	if page.SearchedMin > floor || page.SearchedMax < boundary {
		return historybackfill.PermanentFailure("history_xrpl_range_incomplete",
			fmt.Errorf(
				"XRPL node searched ledgers [%d, %d] but this wallet's history needs [%d, %d]; "+
					"the node does not hold the whole range",
				page.SearchedMin, page.SearchedMax, floor, boundary))
	}
	return nil
}

// isAbsentMarker reports the two wire spellings of "this was the last page".
func isAbsentMarker(marker json.RawMessage) bool {
	trimmed := bytes.TrimSpace(marker)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// importLedgers reads each ledger from the node and keeps only the transactions
// that touch this wallet.
//
// A ledger carries everyone's transactions, so the filter is what stops a
// backfill for one deposit address from importing the whole chain. It matches on
// the DECODED effect addresses rather than on the transaction's Account or
// Destination, which is what makes it agree with the live scanner: an XRPL
// balance change can land on an account that appears in neither field.
func (a *Adapter) importLedgers(
	ctx context.Context, job historybackfill.Job, positions []int64,
) ([]canonical.Transaction, error) {
	if len(positions) == 0 {
		return nil, nil
	}
	sort.Slice(positions, func(i, j int) bool { return positions[i] < positions[j] })

	var transactions []canonical.Transaction
	seen := make(map[int64]struct{}, len(positions))
	for _, position := range positions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A ledger appears once per transaction of this wallet it contains.
		// Reading it twice is harmless but pointless.
		if _, repeat := seen[position]; repeat {
			continue
		}
		seen[position] = struct{}{}

		envelope, err := a.ledgers.Block(ctx, uint64(position))
		if err != nil {
			return nil, err
		}
		eventTime := envelope.BlockTime
		for _, observation := range envelope.Observations {
			decoded, decodeErr := a.decoder.Decode(observation)
			if decodeErr != nil {
				// A stranger's transaction is not this wallet's problem, however
				// it is shaped. Only one whose raw accounts name this wallet can
				// fail the job, and that one is permanent: the same ledger
				// decodes the same way on every retry.
				if !observationNames(observation, job.Address) {
					continue
				}
				return nil, historybackfill.PermanentFailure("history_xrpl_malformed_observation", decodeErr)
			}
			if len(decoded.Events) == 0 || !historybackfill.TouchesAddress(decoded, job.Address) {
				continue
			}
			transaction, canonicalErr := scan.CanonicalTransaction(
				decoded, nil, &eventTime, ProviderRippled+":ledger:"+envelope.Hash)
			if canonicalErr != nil {
				return nil, historybackfill.PermanentFailure("history_xrpl_batch_invalid", canonicalErr)
			}
			transactions = append(transactions, transaction)
		}
	}
	return transactions, nil
}

// observationNames reports whether the RAW observation could involve this
// wallet: signer, destination, or any affected AccountRoot or trust line. It
// is consulted only when decoding failed, so it must be a superset of what
// the decoder would have attributed. rippled spells every account in
// canonical classic form, so an exact comparison is the decoder's own.
func observationNames(observation chainxrpl.Observation, address string) bool {
	candidates := []string{observation.Account}
	if observation.Destination != nil {
		candidates = append(candidates, *observation.Destination)
	}
	for _, node := range observation.AffectedNodes {
		candidates = append(candidates, node.Account, node.LowAccount, node.HighAccount)
	}
	for _, raw := range candidates {
		if strings.TrimSpace(raw) == address {
			return true
		}
	}
	return false
}
