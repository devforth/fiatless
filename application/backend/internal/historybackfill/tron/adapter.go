// Package tron imports Tron history: Tronscan (no block hash, no log index) names blocks, the node reads them.
package tron

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

var sentinels = []historybackfill.Sentinel{
	{Err: chaintron.ErrInvalidObservation, Code: "history_tron_malformed_observation"},
	{Err: chaintron.ErrInvalidConfiguration, Code: "history_tron_malformed_observation"},
}

const (
	ProviderTronscan = "tronscan"
	// One stream for TRX and TRC-20: a decoded block yields both, so splitting would import it twice.
	StreamHistory = "tron_history"

	cursorVersion   = 1
	defaultPageSize = 50
	maximumPageSize = 200

	phaseTRX   = "trx"
	phaseTRC20 = "trc20"
)

// Exhausted is a short page, which a truncating endpoint also returns; Total can contradict it.
type DiscoveryPage struct {
	Blocks []int64
	// Rows is NOT len(Blocks): a row with no block number is dropped from Blocks but occupies an offset.
	Rows      int
	Total     int64
	Exhausted bool
	// The last row's block time in ms (0 when it has none) and the rows on the page sharing it: one block's rows.
	Oldest     int64
	OldestRows int
}

// The boundary is applied on block height. end bounds block time, inclusive, in ms (0: none); Total ignores it.
type Discovery interface {
	BlocksForAddress(ctx context.Context, address string, end int64, offset, limit int) (DiscoveryPage, error)
	BlocksForToken(ctx context.Context, address, contract string, end int64, offset, limit int) (DiscoveryPage, error)
	// IndexedThrough is the newest block Tronscan has indexed.
	IndexedThrough(ctx context.Context) (int64, error)
}

type BlockSource interface {
	Block(ctx context.Context, position uint64) (scan.BlockEnvelope[chaintron.Observation], error)
}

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

type Adapter struct {
	key       historybackfill.AdapterKey
	discovery Discovery
	blocks    BlockSource
	decoder   *chaintron.Decoder
	// revision is the allowlist revision the decoder was built from.
	revision int64
	assets   AssetLoader
	config   Config
	now      func() time.Time
}

func NewAdapter(
	blockchainID uuid.UUID,
	discovery Discovery,
	blocks BlockSource,
	decoder *chaintron.Decoder,
	revision int64,
	assets AssetLoader,
	config Config,
) (*Adapter, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("Tron history adapter requires a blockchain id")
	}
	if discovery == nil || blocks == nil || decoder == nil || assets == nil || revision <= 0 {
		return nil, errors.New("Tron history adapter requires discovery, a block source, a decoder with its " +
			"allowlist revision and an asset loader")
	}
	resolved, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	return &Adapter{
		key: historybackfill.AdapterKey{
			BlockchainID: blockchainID, Provider: ProviderTronscan, Stream: StreamHistory,
		},
		discovery: discovery, blocks: blocks, decoder: decoder, revision: revision,
		assets: assets, config: resolved, now: time.Now,
	}, nil
}

func (a *Adapter) Key() historybackfill.AdapterKey { return a.key }

// Offset paging may re-read a row (the keyed writer absorbs it); timestamp paging would skip rows silently.
type cursor struct {
	Version    int    `json:"v"`
	Phase      string `json:"phase"`
	AssetIndex int    `json:"asset"`
	Offset     int    `json:"offset"`
	// Past Tronscan's offset ceiling a walk goes on in a window of block times up to End, inclusive. Base counts
	// the rows read above that window, and Count is the TRX total when the first window opened.
	End   int64 `json:"end,omitempty"`
	Base  int64 `json:"base,omitempty"`
	Count int64 `json:"count,omitempty"`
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
	if state.AssetIndex < 0 || state.Offset < 0 || state.End < 0 || state.Base < 0 || state.Count < 0 {
		return cursor{}, errors.New("Tron history cursor positions cannot be negative")
	}
	return state, nil
}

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
	// advanceCursor never stores one: past the ceiling Tronscan serves no full page, and a TRC-20 walk would end there.
	if state.Offset+a.config.PageSize > tronscanCountCeiling {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_tron_cursor_invalid", fmt.Errorf(
			"the cursor's row offset %d reaches past Tronscan's %d-row ceiling", state.Offset, tronscanCountCeiling))
	}
	// A job frozen after an in-process listing would lose the new token's transfers to an older decoder.
	if job.AllowlistRevision > a.revision {
		failure := historybackfill.BackPressure("history_tron_decoder_behind_revision", fmt.Errorf(
			"job froze allowlist revision %d, the decoder reads %d", job.AllowlistRevision, a.revision))
		failure.Diagnostic = fmt.Sprintf("this job froze allowlist revision %d and this process's Tron decoder "+
			"reads revision %d; it waits for the live scanner to adopt revision %d, which its next tick does, "+
			"or for a restart", job.AllowlistRevision, a.revision, job.AllowlistRevision)
		return historybackfill.Page{}, failure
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

	// A floor too: a reused seed's address has history below it.
	if state.Offset == 0 {
		if err := a.verifyIndexedThrough(ctx, boundary.Position); err != nil {
			return historybackfill.Page{}, err
		}
	}
	discovered, err := a.discover(ctx, job.Address, contracts, state)
	if err != nil {
		return historybackfill.Page{}, err
	}
	// Only a short page claims completeness; a mid-walk row count may move under an offset pager.
	if discovered.Exhausted {
		if err := verifyWalkCoverage(state, discovered); err != nil {
			return historybackfill.Page{}, err
		}
	}

	kept := discovered.Blocks[:0]
	for _, position := range discovered.Blocks {
		if position >= 0 && position <= boundary.Position {
			kept = append(kept, position)
		}
	}

	next, done, err := advanceCursor(state, discovered, len(contracts), a.config.PageSize)
	if err != nil {
		return historybackfill.Page{}, err
	}
	transactions, read, err := a.importBlocks(ctx, job, kept)
	if err != nil {
		return historybackfill.Page{}, err
	}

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
			Payload:      batch, Done: true, Read: read,
		}, nil
	}
	return historybackfill.Page{OpaqueCursor: encoded, Payload: batch, Done: false, Read: read}, nil
}

func (a *Adapter) discover(
	ctx context.Context, address string, contracts []string, state cursor,
) (DiscoveryPage, error) {
	switch state.Phase {
	case phaseTRX:
		page, err := a.discovery.BlocksForAddress(
			ctx, address, state.End, state.Offset, a.config.PageSize)
		return page, err
	case phaseTRC20:
		if state.AssetIndex >= len(contracts) {
			// No TRC-20 assets is an ordinary configuration; nothing was asked, so coverage has nothing to check.
			return DiscoveryPage{Exhausted: true}, nil
		}
		page, err := a.discovery.BlocksForToken(
			ctx, address, contracts[state.AssetIndex], state.End, state.Offset, a.config.PageSize)
		return page, err
	default:
		return DiscoveryPage{Exhausted: true}, historybackfill.PermanentFailure("history_tron_cursor_invalid",
			fmt.Errorf("unknown phase %q", state.Phase))
	}
}

// Before a walk's first page: rows indexed later land above the offset, so a walk begun below H misses them.
func (a *Adapter) verifyIndexedThrough(ctx context.Context, boundary int64) error {
	tip, err := a.discovery.IndexedThrough(ctx)
	if err != nil {
		return err
	}
	if tip < boundary {
		// Tronscan catching up is an outage too: the wait spends no attempt.
		failure := historybackfill.BackPressure("history_tron_index_behind_boundary",
			fmt.Errorf(
				"Tronscan has indexed through block %d but this job's frozen boundary is %d, "+
					"so a short page cannot mean this address has no more history",
				tip, boundary))
		failure.Diagnostic = fmt.Sprintf("Tronscan at TRONSCAN_BASE_URL has indexed through block %d, below the "+
			"block %d this wallet's history stops at; it waits for Tronscan, or for TRONSCAN_BASE_URL to name this "+
			"network's Tronscan", tip, boundary)
		return failure
	}
	return nil
}

// Tronscan's largest count, and the sentinel it reports as total for every address-filtered TRC-20
// walk, so it says nothing about the walk.
const tronscanCountCeiling = 10000

func verifyWalkCoverage(state cursor, page DiscoveryPage) error {
	// `start` is a ROW offset, so coverage is counted in rows, not kept blocks.
	consumed := state.Base + int64(state.Offset) + int64(page.Rows)
	total := page.Total
	if state.Count > 0 {
		// Rows arriving since the first window opened sit above every window, so its total is the one to meet.
		total = state.Count
	}
	if total < 0 || (consumed > 0 && total == 0) {
		return historybackfill.PermanentFailure("history_tron_coverage_unproven",
			fmt.Errorf(
				"Tronscan ended the %s walk after %d row(s) but reported a total of %d; "+
					"without a row count this walk cannot be told apart from a truncated one",
				state.Phase, consumed, total))
	}
	// The TRC-20 sentinel cannot contradict a short page; the ceiling itself is walked past in windows.
	if state.Phase == phaseTRC20 && page.Total >= tronscanCountCeiling {
		return nil
	}
	if consumed < total {
		return historybackfill.PermanentFailure("history_tron_coverage_incomplete",
			fmt.Errorf(
				"Tronscan reports %d row(s) for this %s walk but ended it at row %d; the remaining history was "+
					"never offered, so this wallet has not been read; run fiatless history-resume for it once "+
					"Tronscan serves its whole list",
				total, state.Phase, consumed))
	}
	return nil
}

// Rows Tronscan drops above a page's edge between two reads move older rows up past it; the next page re-reads
// this many rows, so up to as many drops hide nothing.
const pageOverlap = 5

func advanceCursor(state cursor, page DiscoveryPage, contracts, pageSize int) (cursor, bool, error) {
	// Offset is Tronscan's ROW offset (its `start` parameter); no page may reach past the ceiling.
	next := state.Offset + pageSize - min(pageOverlap, pageSize-1)
	if !page.Exhausted && next+pageSize <= tronscanCountCeiling {
		state.Offset = next
		return state, false, nil
	}
	if !page.Exhausted {
		// No offset reaches past the ceiling: go on in a window ending at the oldest block read, which repeats it.
		if page.Oldest <= 0 || (state.End > 0 && page.Oldest >= state.End) {
			return state, false, historybackfill.PermanentFailure("history_tron_coverage_incomplete",
				fmt.Errorf("the %s walk reached Tronscan's %d-row ceiling at row %d and its rows give no older "+
					"block time to go on from, so this wallet has not been read; for the treasury, count its "+
					"funding in the console, while a deposit wallet stays out of sweeping",
					state.Phase, tronscanCountCeiling, state.Base+int64(state.Offset+page.Rows)))
		}
		if state.Phase == phaseTRX && state.Count == 0 {
			state.Count = page.Total
		}
		state.Base += int64(state.Offset + page.Rows - page.OldestRows)
		state.End, state.Offset = page.Oldest, 0
		return state, false, nil
	}
	state.End, state.Base, state.Count = 0, 0, 0
	if state.Phase == phaseTRX {
		state.Phase, state.AssetIndex, state.Offset = phaseTRC20, 0, 0
		return state, contracts == 0, nil
	}
	state.AssetIndex++
	state.Offset = 0
	return state, state.AssetIndex >= contracts, nil
}

// The live scanner's named waits a history read can reach, by the code it waits under: each clears without the job, so
// none spends an attempt.
var nodeWaits = map[string]string{
	chaintron.ContractUnreadable:   "history_tron_contract_unreadable",
	chaintron.NodeInfoUnlisted:     "history_tron_node_info_unlisted",
	chaintron.NodeListUnrooted:     "history_tron_node_list_unrooted",
	chaintron.NodePlanLimited:      "history_tron_node_plan_limited",
	chaintron.NodeLogsUnconfigured: "history_tron_node_logs_unconfigured",
	chaintron.NodeLogsUnmatched:    "history_tron_node_logs_unmatched",
	chaintron.NodeLogsBehind:       "history_tron_node_logs_behind",
	chaintron.NodeLogsTooMany:      "history_tron_node_logs_too_many",
}

func (a *Adapter) importBlocks(
	ctx context.Context, job historybackfill.Job, positions []int64,
) ([]canonical.Transaction, []canonical.BlockReference, error) {
	if len(positions) == 0 {
		return nil, nil, nil
	}
	slices.Sort(positions)

	var transactions []canonical.Transaction
	var read []canonical.BlockReference
	seenBlock := make(map[int64]struct{}, len(positions))
	for _, position := range positions {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		// A block appears once per transfer of this wallet it holds.
		if _, repeat := seenBlock[position]; repeat {
			continue
		}
		seenBlock[position] = struct{}{}

		envelope, err := a.blocks.Block(ctx, uint64(position)) //nolint:gosec // G115: the page kept positions >= 0
		var unreadable *scan.ReadFailure
		if errors.As(err, &unreadable) && nodeWaits[unreadable.Reason] != "" {
			// Waits as the live scanner does: spent attempts would leave the job failed after the operator's pass.
			return nil, nil, historybackfill.BackPressure(nodeWaits[unreadable.Reason], err)
		}
		if errors.Is(err, chaintron.ErrAnotherFork) {
			return nil, nil, historybackfill.BackPressure("history_tron_another_fork", err)
		}
		if errors.As(err, &unreadable) && unreadable.Reason == chaintron.NodeResponseTooLarge {
			// The same block is read again on every attempt, so none would pass.
			return nil, nil, historybackfill.PermanentFailure("history_tron_response_too_large", err)
		}
		if err != nil {
			return nil, nil, err
		}
		// A fork's copy of a block may lack the wallet's transfer, so the read itself is fenced at commit.
		read = append(read, canonical.BlockReference{Position: position, Hash: envelope.Hash})
		eventTime := envelope.BlockTime
		for _, observation := range envelope.Observations {
			decoded, decodeErr := a.decoder.Decode(observation)
			if decodeErr != nil {
				// A stranger's malformed transaction is skipped; one naming this wallet fails the job.
				if !observationNames(observation, job.Address) {
					continue
				}
				return nil, nil, historybackfill.PermanentFailure("history_tron_malformed_observation", decodeErr)
			}
			if len(decoded.Events) == 0 || !historybackfill.TouchesAddress(decoded, job.Address) {
				continue
			}
			transaction, canonicalErr := scan.CanonicalTransaction(
				decoded, nil, &eventTime, ProviderTronscan+":block:"+envelope.Hash)
			if canonicalErr != nil {
				return nil, nil, historybackfill.PermanentFailure("history_tron_batch_invalid", canonicalErr)
			}
			transactions = append(transactions, transaction)
		}
	}
	return transactions, read, nil
}

// Runs when decoding failed, so it must over-match: an unreadable field counts as a match.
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
