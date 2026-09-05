// Package xrpl implements bounded, historical XRP Ledger imports.
//
// rippled's account_tx is used only for WHICH ledgers touched the account;
// those ledgers are read through the same Source and Decoder the live scanner
// uses, so history and live agree by construction. account_tx lists every
// transaction of the account regardless of asset, so there is one walk and no
// per-asset phase machinery.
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
	"fiatless/internal/historybackfill"
)

// sentinels are the conditions Classify may call permanent.
var sentinels = []historybackfill.Sentinel{
	{Err: chainxrpl.ErrInvalidObservation, Code: "history_xrpl_malformed_observation"},
	{Err: chainxrpl.ErrInvalidConfiguration, Code: "history_xrpl_malformed_observation"},
	{Err: ErrAccountRejected, Code: "history_xrpl_provider_rejected"},
}

const (
	// ProviderRippled names the discovery source; the cursor encodes account_tx's
	// marker semantics and must never be resumed against another index.
	ProviderRippled = "rippled"
	StreamHistory   = "xrpl_history"

	cursorVersion = 1
	// defaultPageSize is well under rippled's clamp because every discovered
	// ledger costs a full `ledger` read on the node the live scanner shares.
	defaultPageSize = 100
	maximumPageSize = 400

	// MainnetFloorLedger is the oldest ledger that exists on mainnet: ledgers
	// 1-32569 were lost in 2012, so a lower floor fails against a perfect archive.
	MainnetFloorLedger int64 = 32570
	// DefaultFloorLedger is the floor for a network whose whole history is
	// available from its first ledger.
	DefaultFloorLedger int64 = 1
)

// DiscoveryPage is one page of the forward walk over an account's transaction
// index. Marker is rippled's opaque resume token, absent on the last page.
// SearchedMin/SearchedMax are the range the SERVER reports having searched:
// "no more pages" and "this node pruned the rest" are otherwise the same answer.
type DiscoveryPage struct {
	Ledgers     []int64
	Marker      json.RawMessage
	SearchedMin int64
	SearchedMax int64
}

// Discovery is the node capability this adapter needs. rippled defines a
// marker only within the [min,max] query that issued it, so the bounds and the
// marker are one indivisible position.
type Discovery interface {
	LedgersForAccount(
		ctx context.Context,
		account string,
		minLedger, maxLedger int64,
		marker json.RawMessage,
		limit int,
	) (DiscoveryPage, error)
}

// LedgerSource produces the observations for one validated ledger;
// *chainxrpl.Source satisfies it and refuses an unvalidated ledger.
type LedgerSource interface {
	Block(ctx context.Context, position uint64) (scan.BlockEnvelope[chainxrpl.Observation], error)
}

type Config struct {
	PageSize int
	// FloorLedger is the oldest ledger this deployment asserts its node can
	// serve: the walk is issued against [FloorLedger, H] and every response must
	// report having searched at least that range, because a pruning node clamps
	// the range instead of erroring. Zero is refused, not defaulted.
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

// cursor carries the ceiling the walk was issued against (a marker is
// meaningless outside the exact range that produced it) and the marker itself;
// an absent marker on a returned page means the range is drained. The walk is
// FORWARD: a backward walk's unread pages sit at the OLD end, so a lost marker
// would skip them permanently, while a forward prefix is recoverable by
// re-reading.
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
	boundary, err := historybackfill.ParseBoundary(json.RawMessage(job.FrozenUpperBoundary), chainxrpl.Stream)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_boundary_invalid", err)
	}
	state, err := parseCursor(job.OpaqueCursor)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_cursor_invalid", err)
	}
	// A cursor with another ceiling holds a marker issued against a range that
	// is not this job's.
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
	// Defence in depth against a node that ignores ledger_index_max.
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
	// A proxy may spell the absent marker as an explicit JSON null, which
	// encoding/json decodes into a four-byte RawMessage; treating that as a
	// live marker would trip the stall guard on a healthy wallet.
	if isAbsentMarker(discovered.Marker) {
		// A terminal page must not advance the cursor; the worker allows it to repeat.
		return historybackfill.Page{
			OpaqueCursor: append(json.RawMessage(nil), job.OpaqueCursor...),
			Payload:      batch, Done: true,
		}, nil
	}
	if bytes.Equal(discovered.Marker, state.Marker) {
		// The node handed back the marker it was given.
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

// verifySearchedRange refuses a page whose server-reported searched range does
// not cover [floor, boundary]. account_tx silently narrows the search to what
// the server holds, so a pruned node's page is otherwise indistinguishable
// from the last page of a complete walk. A missing range is refused too.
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
// whose DECODED effects name this wallet: a balance change can land on an
// account that is neither Account nor Destination.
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
				// A stranger's malformed transaction is not this wallet's problem;
				// one naming this wallet fails the job permanently.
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
// wallet. It is consulted only when decoding failed, so it must be a superset
// of what the decoder would have attributed.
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
