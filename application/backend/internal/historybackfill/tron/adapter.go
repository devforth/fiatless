// Package tron implements bounded, historical Tron imports.
//
// Tronscan returns neither a block hash nor a log index, and the canonical
// writer needs both (an invented log index would land one TRC-20 transfer as
// two events). So Tronscan answers only WHICH blocks touched the address, and
// the node supplies them through the same RPCSource and Decoder the live
// scanner uses, so history and live agree by construction.
package tron

import (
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
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/historybackfill"
)

// sentinels are the conditions Classify may call permanent: a decoder
// complaint is about the data, and re-reading the block repeats it.
var sentinels = []historybackfill.Sentinel{
	{Err: chaintron.ErrInvalidObservation, Code: "history_tron_malformed_observation"},
	{Err: chaintron.ErrInvalidConfiguration, Code: "history_tron_malformed_observation"},
}

const (
	// ProviderTronscan names the discovery source.
	ProviderTronscan = "tronscan"
	// StreamHistory covers both TRX and TRC-20: a decoded block yields both at
	// once, so splitting would import every block twice.
	StreamHistory = "tron_history"

	cursorVersion   = 1
	defaultPageSize = 50
	maximumPageSize = 200

	phaseTRX   = "trx"
	phaseTRC20 = "trc20"
)

// DiscoveryPage is one page of the offset walk over one Tronscan endpoint.
// Exhausted is a short page, which a truncating endpoint also returns; Total
// is Tronscan's independent row count, the one thing that can contradict it.
// See verifyWalkCoverage.
type DiscoveryPage struct {
	Blocks []int64
	// Rows is how many rows the endpoint returned, NOT len(Blocks): a row with
	// no block number is dropped from Blocks but still occupies an offset.
	Rows int
	// Total is the number of rows Tronscan says exist for this query.
	Total int64
	// Exhausted reports that this was the last page.
	Exhausted bool
}

// Discovery is the Tronscan capability this adapter needs. The frozen boundary
// is applied by the caller on block height, never through Tronscan's timestamp
// filter.
type Discovery interface {
	BlocksForAddress(ctx context.Context, address string, offset, limit int) (DiscoveryPage, error)
	BlocksForToken(ctx context.Context, address, contract string, offset, limit int) (DiscoveryPage, error)
}

// BlockSource produces the observations for one block; *chaintron.RPCSource
// satisfies it.
type BlockSource interface {
	Block(ctx context.Context, position uint64) (scan.BlockEnvelope[chaintron.Observation], error)
}

// AssetSnapshot is the allowlist revision this job was frozen against; an asset
// admitted later cannot widen an in-flight import.
type AssetSnapshot struct {
	Revision  int64
	Contracts []string
}

type AssetLoader interface {
	LoadHistoryAssets(ctx context.Context, job historybackfill.Job) (AssetSnapshot, error)
}

type Config struct {
	PageSize int
}

func (c Config) withDefaults() (Config, error) {
	if c.PageSize == 0 {
		c.PageSize = defaultPageSize
	}
	if c.PageSize < 1 || c.PageSize > maximumPageSize {
		return Config{}, fmt.Errorf(
			"Tron history page size must be between 1 and %d", maximumPageSize)
	}
	return c, nil
}

// Adapter is immutable after construction and safe for concurrent use.
type Adapter struct {
	key       historybackfill.AdapterKey
	discovery Discovery
	blocks    BlockSource
	decoder   *chaintron.Decoder
	assets    AssetLoader
	config    Config
	now       func() time.Time
}

func NewAdapter(
	blockchainID uuid.UUID,
	discovery Discovery,
	blocks BlockSource,
	decoder *chaintron.Decoder,
	assets AssetLoader,
	config Config,
) (*Adapter, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("Tron history adapter requires a blockchain id")
	}
	if discovery == nil || blocks == nil || decoder == nil || assets == nil {
		return nil, errors.New(
			"Tron history adapter requires discovery, a block source, a decoder and an asset loader")
	}
	resolved, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	return &Adapter{
		key: historybackfill.AdapterKey{
			BlockchainID: blockchainID, Provider: ProviderTronscan, Stream: StreamHistory,
		},
		discovery: discovery, blocks: blocks, decoder: decoder,
		assets: assets, config: resolved, now: time.Now,
	}, nil
}

func (a *Adapter) Key() historybackfill.AdapterKey { return a.key }

// cursor walks TRX discovery first, then each allowlisted TRC-20 contract.
// Offset paging over a newest-first result can re-read a row, which the keyed
// writer absorbs; timestamp paging would SKIP rows sharing a millisecond with
// the page edge, silently and permanently.
type cursor struct {
	Version    int    `json:"v"`
	Phase      string `json:"phase"`
	AssetIndex int    `json:"asset"`
	Offset     int    `json:"offset"`
}

func parseCursor(raw json.RawMessage) (cursor, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return cursor{}, errors.New("cursor must be a JSON object")
	}
	if len(object) == 0 {
		return cursor{Version: cursorVersion, Phase: phaseTRX}, nil
	}
	var state cursor
	if err := json.Unmarshal(raw, &state); err != nil {
		return cursor{}, err
	}
	if state.Version != cursorVersion {
		return cursor{}, fmt.Errorf("unsupported Tron history cursor version %d", state.Version)
	}
	if state.Phase != phaseTRX && state.Phase != phaseTRC20 {
		return cursor{}, fmt.Errorf("unknown Tron history cursor phase %q", state.Phase)
	}
	if state.AssetIndex < 0 || state.Offset < 0 {
		return cursor{}, errors.New("Tron history cursor positions cannot be negative")
	}
	return state, nil
}

// FetchPage discovers one page of blocks and imports them.
func (a *Adapter) FetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	page, err := a.fetchPage(ctx, job)
	if err != nil {
		return historybackfill.Page{}, historybackfill.Classify(ctx, "history_tron", err, sentinels...)
	}
	return page, nil
}

func (a *Adapter) fetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	if job.Stream != StreamHistory || job.Provider != ProviderTronscan {
		return historybackfill.Page{}, historybackfill.PermanentFailure(
			"history_tron_stream_mismatch",
			fmt.Errorf("job stream %s/%s is not this adapter's", job.Provider, job.Stream))
	}
	boundary, err := historybackfill.ParseBoundary(json.RawMessage(job.FrozenUpperBoundary), chaintron.Stream)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_tron_boundary_invalid", err)
	}
	state, err := parseCursor(job.OpaqueCursor)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_tron_cursor_invalid", err)
	}
	snapshot, err := a.assets.LoadHistoryAssets(ctx, job)
	if err != nil {
		return historybackfill.Page{}, err
	}
	if snapshot.Revision != job.AllowlistRevision {
		return historybackfill.Page{}, historybackfill.PermanentFailure(
			"history_tron_allowlist_drift",
			fmt.Errorf("job froze revision %d but the snapshot is %d",
				job.AllowlistRevision, snapshot.Revision))
	}
	contracts := append([]string(nil), snapshot.Contracts...)
	sort.Strings(contracts)

	discovered, err := a.discover(ctx, job.Address, contracts, state)
	if err != nil {
		return historybackfill.Page{}, err
	}
	// Only a short page makes a completeness claim; a mid-walk row count is
	// allowed to move under an offset pager.
	if discovered.Exhausted {
		if err := verifyWalkCoverage(state, discovered); err != nil {
			return historybackfill.Page{}, err
		}
	}

	// The boundary is applied here and only here; live scanning owns everything
	// above it.
	kept := discovered.Blocks[:0]
	for _, position := range discovered.Blocks {
		if position >= 0 && position <= boundary.Position {
			kept = append(kept, position)
		}
	}

	transactions, err := a.importBlocks(ctx, job, kept)
	if err != nil {
		return historybackfill.Page{}, err
	}

	next, done := advanceCursor(state, len(contracts), a.config.PageSize, discovered.Exhausted)
	encoded, err := json.Marshal(next)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_tron_cursor_encoding_failed", err)
	}
	batch, err := historybackfill.NewBatch(job, boundary, transactions, a.now().UTC())
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_tron_batch_invalid", err)
	}
	if done {
		// A terminal page must not advance the cursor; the worker allows it to repeat.
		return historybackfill.Page{
			OpaqueCursor: append(json.RawMessage(nil), job.OpaqueCursor...),
			Payload:      batch, Done: true,
		}, nil
	}
	return historybackfill.Page{OpaqueCursor: encoded, Payload: batch, Done: false}, nil
}

// discover asks Tronscan for one page of the current phase.
func (a *Adapter) discover(
	ctx context.Context, address string, contracts []string, state cursor,
) (DiscoveryPage, error) {
	switch state.Phase {
	case phaseTRX:
		page, err := a.discovery.BlocksForAddress(
			ctx, address, state.Offset, a.config.PageSize)
		return page, err
	case phaseTRC20:
		if state.AssetIndex >= len(contracts) {
			// An allowlist with no TRC-20 assets is an ordinary configuration;
			// nothing was asked, so the coverage check has nothing to disagree with.
			return DiscoveryPage{Exhausted: true}, nil
		}
		page, err := a.discovery.BlocksForToken(
			ctx, address, contracts[state.AssetIndex], state.Offset, a.config.PageSize)
		return page, err
	default:
		return DiscoveryPage{Exhausted: true}, historybackfill.PermanentFailure("history_tron_cursor_invalid",
			fmt.Errorf("unknown phase %q", state.Phase))
	}
}

// verifyWalkCoverage holds Tronscan to its own row count. A short page is
// what a truncating endpoint returns too (the `start` offset is capped, and a
// proxy can return fewer rows than it holds), and accepting one marks the
// wallet completed permanently. `total` is a second, independent statement
// that a truncated walk contradicts. A missing count is refused, not assumed.
// tronscanCountCeiling is the largest count Tronscan reports, and the value it
// reports for every relatedAddress-filtered TRC-20 walk.
const tronscanCountCeiling = 10000

func verifyWalkCoverage(state cursor, page DiscoveryPage) error {
	// `start` is a ROW offset, so coverage is counted in rows, not kept blocks.
	consumed := int64(state.Offset) + int64(page.Rows)
	if page.Total < 0 || (consumed > 0 && page.Total == 0) {
		return historybackfill.PermanentFailure("history_tron_coverage_unproven",
			fmt.Errorf(
				"Tronscan ended the %s walk after %d row(s) but reported a total of %d; "+
					"without a row count this walk cannot be told apart from a truncated one",
				state.Phase, consumed, page.Total))
	}
	// For a TRC-20 walk Tronscan reports no per-address count at all: both
	// `total` and `rangeTotal` come back as the endpoint's ceiling whatever
	// the address holds (measured on Nile: 89 rows and 10000/10000, 50 rows
	// and 10000/10000, the contract itself 355/355). Held to that sentinel,
	// every wallet with any token history was refused permanently. The
	// sentinel is not a statement about this walk, so it cannot contradict a
	// short page below the ceiling; a walk that reaches the ceiling has read
	// only what the offset pager can offer and is refused, still by name.
	if state.Phase == phaseTRC20 && page.Total >= tronscanCountCeiling {
		if consumed >= tronscanCountCeiling {
			return historybackfill.PermanentFailure("history_tron_coverage_incomplete",
				fmt.Errorf(
					"the %s walk reached Tronscan's %d-row ceiling at row %d; "+
						"the remaining history is not offered by offset, so this wallet has not been read",
					state.Phase, tronscanCountCeiling, consumed))
		}
		return nil
	}
	if consumed < page.Total {
		return historybackfill.PermanentFailure("history_tron_coverage_incomplete",
			fmt.Errorf(
				"Tronscan reports %d row(s) for this %s walk but ended it at row %d; "+
					"the remaining history was never offered, so this wallet has not been read",
				page.Total, state.Phase, consumed))
	}
	return nil
}

// advanceCursor moves through TRX, then every token, then terminates.
func advanceCursor(state cursor, contracts, pageSize int, exhausted bool) (cursor, bool) {
	if !exhausted {
		// Offset is Tronscan's ROW offset (its `start` parameter).
		state.Offset += pageSize
		return state, false
	}
	if state.Phase == phaseTRX {
		state.Phase, state.AssetIndex, state.Offset = phaseTRC20, 0, 0
		return state, contracts == 0
	}
	state.AssetIndex++
	state.Offset = 0
	return state, state.AssetIndex >= contracts
}

// importBlocks reads each block from the node and keeps only the transactions
// whose DECODED effects name this wallet, as the live scanner would attribute
// them.
func (a *Adapter) importBlocks(
	ctx context.Context, job historybackfill.Job, positions []int64,
) ([]canonical.Transaction, error) {
	if len(positions) == 0 {
		return nil, nil
	}
	sort.Slice(positions, func(i, j int) bool { return positions[i] < positions[j] })

	var transactions []canonical.Transaction
	seenBlock := make(map[int64]struct{}, len(positions))
	for _, position := range positions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A block appears once per transfer of this wallet it holds.
		if _, repeat := seenBlock[position]; repeat {
			continue
		}
		seenBlock[position] = struct{}{}

		envelope, err := a.blocks.Block(ctx, uint64(position))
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
				return nil, historybackfill.PermanentFailure("history_tron_malformed_observation", decodeErr)
			}
			if len(decoded.Events) == 0 || !historybackfill.TouchesAddress(decoded, job.Address) {
				continue
			}
			transaction, canonicalErr := scan.CanonicalTransaction(
				decoded, nil, &eventTime, ProviderTronscan+":block:"+envelope.Hash)
			if canonicalErr != nil {
				return nil, historybackfill.PermanentFailure("history_tron_batch_invalid", canonicalErr)
			}
			transactions = append(transactions, transaction)
		}
	}
	return transactions, nil
}

// observationNames reports whether the RAW observation could involve this
// wallet. It is consulted only when decoding failed, so it must be a superset
// of what the decoder would have attributed: an unreadable field counts.
func observationNames(observation chaintron.Observation, address string) bool {
	for _, raw := range []string{observation.From, derefString(observation.To)} {
		if raw == "" {
			continue
		}
		normalized, err := chaintron.NormalizeAddress(raw)
		if err != nil || normalized == address {
			return true
		}
	}
	for _, log := range observation.Logs {
		transfer := len(log.Topics) == 3 && strings.EqualFold(
			strings.TrimPrefix(log.Topics[0], "0x"),
			strings.TrimPrefix(chaintron.TRC20TransferTopic, "0x"))
		for _, topic := range log.Topics[min(1, len(log.Topics)):] {
			normalized, err := chaintron.AddressFromTopic(topic)
			if (err != nil && transfer) || normalized == address {
				return true
			}
		}
	}
	return false
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
