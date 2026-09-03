// Package tron implements bounded, historical Tron imports.
//
// # Why this is not "fetch the history from Tronscan"
//
// It is the obvious design and it cannot work, for two separate reasons that
// were found before any of this was written:
//
//   - Tronscan returns NO BLOCK HASH. canonical/writer.go refuses a transaction
//     with an empty Block.Hash, so a Tronscan-only adapter cannot produce a
//     committable row at all. Synthesising one would be worse than failing: the
//     writer compares inclusion_block_hash to decide whether an incoming
//     transaction matches the incumbent, so a fabricated hash makes the history
//     path and the live path disagree about the same block — which is exactly
//     the input reorg handling trusts.
//   - Tronscan returns NO LOG INDEX. The live decoder keys a TRC-20 event
//     "tron:<hash>:log:<index>". Without the real index this adapter would have
//     to invent one, and an invented key does not fail — it makes the same
//     on-chain transfer land as two canonical events, one from history and one
//     from live, and be counted twice.
//
// So the split is by what each source can actually answer. Tronscan answers
// "WHICH BLOCKS has this address ever appeared in", which a node cannot. The
// node then supplies those blocks through the same RPCSource the live scanner
// uses, decoded by the same Decoder. History and live therefore produce
// identical canonical output by construction rather than by careful agreement,
// and both the block hash and the log index are real node data.
//
// The cost is one GetBlockByNum plus one GetTransactionInfoByBlockNum per block
// that actually touched the wallet. For a freshly allocated deposit wallet that
// is usually zero.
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
	tronlive "fiatless/internal/chainsync/tron/live"
	"fiatless/internal/historybackfill"
)

// sentinels are the proven conditions Classify may call permanent. A decoder
// complaint is about the DATA, not the transport: re-reading the block
// produces the same complaint forever.
var sentinels = []historybackfill.Sentinel{
	{Err: chaintron.ErrInvalidObservation, Code: "history_tron_malformed_observation"},
	{Err: chaintron.ErrInvalidConfiguration, Code: "history_tron_malformed_observation"},
}

const (
	// ProviderTronscan names the discovery source. The node is not a second
	// provider: it is how this provider's answers are made committable.
	ProviderTronscan = "tronscan"
	// StreamHistory is one stream covering both TRX and TRC-20. The EVM adapter
	// needs two because Etherscan exposes them as separate endpoints with
	// separate shapes; here a decoded block yields both at once, so splitting
	// would mean importing every block twice.
	StreamHistory = "tron_history"

	cursorVersion   = 1
	defaultPageSize = 50
	maximumPageSize = 200

	phaseTRX   = "trx"
	phaseTRC20 = "trc20"
)

// DiscoveryPage is one page of the offset walk over one Tronscan endpoint.
//
// Rows and Total are the completeness evidence and are why this is a struct
// rather than the ([]int64, bool) it used to be. Exhausted is a SHORT PAGE,
// which is Tronscan's own claim to have run out — the identical answer a
// truncating endpoint gives — and a claim is not a proof. Total is the row
// count Tronscan independently reports for the same query, so the two can
// disagree, and that disagreement is the only thing this adapter can hold the
// provider to. See verifyWalkCoverage.
type DiscoveryPage struct {
	Blocks []int64
	// Rows is how many transfer rows the endpoint returned, which is NOT
	// len(Blocks): a row carrying no block number is dropped from Blocks but
	// still occupies a position in the offset walk, and counting the filtered
	// slice would understate how far the walk has actually reached.
	Rows int
	// Total is the number of rows Tronscan says exist for this query.
	Total int64
	// Exhausted reports that this was the last page.
	Exhausted bool
}

// Discovery is the Tronscan capability this adapter needs: which blocks has an
// address appeared in. Bounded by nothing but the page offset — the frozen
// boundary is applied here, on block height, never through Tronscan's
// timestamp filter, because a millisecond range cannot express "at or below
// block H".
type Discovery interface {
	BlocksForAddress(ctx context.Context, address string, offset, limit int) (DiscoveryPage, error)
	BlocksForToken(ctx context.Context, address, contract string, offset, limit int) (DiscoveryPage, error)
}

// BlockSource produces the observations for one block. *chaintron.RPCSource
// satisfies it, which is the point: the live scanner reads through the same
// call.
type BlockSource interface {
	Block(ctx context.Context, position uint64) (scan.BlockEnvelope[chaintron.Observation], error)
}

// AssetSnapshot is the allowlist revision this job was frozen against. Token
// discovery walks exactly these contracts and no others, so an asset admitted
// after the wallet was created cannot silently widen an in-flight import.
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
//
// Offset paging rather than timestamp paging is deliberate. Tronscan returns
// newest-first, so a growing result set shifts rows down and an offset can
// re-read a row it has already seen — a duplicate, which the writer absorbs
// because canonical events are keyed and unique. Timestamp paging instead
// SKIPS rows that share a millisecond with the page edge, and a skip is silent
// and permanent. Duplicates are recoverable; skips are not.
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
	boundary, err := historybackfill.ParseBoundary(json.RawMessage(job.FrozenUpperBoundary), tronlive.Stream)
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
	// Checked the moment Tronscan claims this walk is over, and only then: an
	// unexhausted page makes no completeness claim, and a mid-walk row count is
	// allowed to move under an offset pager.
	if discovered.Exhausted {
		if err := verifyWalkCoverage(state, discovered); err != nil {
			return historybackfill.Page{}, err
		}
	}

	// The boundary is applied HERE, on block height, and it is the only place
	// it is applied. Anything above it belongs to live scanning, which owns
	// everything from H+1 — importing it would double-count against the very
	// scanner this backfill was bounded to hand off to.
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
		// A terminal page must not advance the cursor — the worker compares it
		// against the previous one and a terminal page is allowed to repeat.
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
			// Nothing left to walk. Not an error: an allowlist with no TRC-20
			// assets is an ordinary configuration. Nothing was asked, so nothing
			// is claimed and the coverage check below has nothing to disagree with.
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

// verifyWalkCoverage holds Tronscan to its own row count, and it is the whole
// difference between this walk being proven and being taken on trust.
//
// A finished walk is signalled by a SHORT PAGE, which is the provider saying
// "that is all there is". It is exactly what a truncating endpoint returns too,
// and Tronscan truncates for reasons that have nothing to do with the address:
// its `start` offset is capped, and any proxy or degraded shard in front of it
// can return fewer rows than it holds. Both spellings of "no more" are
// byte-identical, and accepting the wrong one marks the wallet
// history_sync_status='completed' — permanent, since nothing re-runs a completed
// job and every consolidation query treats the flag as proof the address was
// read to its beginning. The oldest deposits simply never exist.
//
// The one thing the endpoint offers that can CONTRADICT that claim is `total`,
// the row count it reports for the same query. It is still Tronscan's word, as
// XRPL's searched range is still rippled's word — the proof is that it is a
// SECOND, independent statement, so a truncated page and an honest count
// disagree, and the disagreement is visible here.
//
// A silent count is refused rather than assumed complete, for the reason a
// missing XRPL searched range is: an endpoint that reported nothing has told us
// nothing, and "told us nothing" must not read as "told us it was fine".
func verifyWalkCoverage(state cursor, page DiscoveryPage) error {
	// Tronscan's `start` is a ROW offset, so this is the row the walk has
	// reached — not a count of the blocks kept, which drops rows and would
	// understate coverage against `total`.
	consumed := int64(state.Offset) + int64(page.Rows)
	if page.Total < 0 || (consumed > 0 && page.Total == 0) {
		return historybackfill.PermanentFailure("history_tron_coverage_unproven",
			fmt.Errorf(
				"Tronscan ended the %s walk after %d row(s) but reported a total of %d; "+
					"without a row count this walk cannot be told apart from a truncated one",
				state.Phase, consumed, page.Total))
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
		// Offset is Tronscan's ROW offset (its `start` parameter), so a full
		// page advances by the page size. This was `Offset++`, which re-read
		// 49 of every 50 rows — harmless for correctness because canonical
		// events are keyed and duplicates are absorbed, but a ~50× request
		// amplification against a rate-limited public API.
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
// that touch this wallet.
//
// A block carries everyone's transactions, so the filter is what stops a
// backfill for one deposit address from importing the whole chain. It matches
// on the DECODED effect addresses rather than on raw fields, which is what
// makes it agree with the live scanner's own notion of who a transaction
// touched — base58check normalisation included.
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
		// A block can appear in more than one discovery page when it holds
		// several of this wallet's transfers. Reading it twice is harmless but
		// pointless.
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
				// A stranger's transaction is not this wallet's problem, however
				// it is shaped. Only one the raw fields name this wallet can fail
				// the job, and that one is permanent: the same block decodes the
				// same way on every retry.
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
// wallet: sender, recipient, or a Transfer log topic. It is consulted only
// when decoding failed, so it must be a superset of what the decoder would
// have attributed — a field that cannot be read counts as naming the wallet,
// because skipping a wallet's own malformed transaction is silent and
// failing a stranger's is visible.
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
