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
	"time"

	"github.com/google/uuid"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/historybackfill"
)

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

// Discovery is the Tronscan capability this adapter needs: which blocks has an
// address appeared in. Bounded by nothing but the page offset — the frozen
// boundary is applied here, on block height, never through Tronscan's
// timestamp filter, because a millisecond range cannot express "at or below
// block H".
type Discovery interface {
	BlocksForAddress(ctx context.Context, address string, offset, limit int) ([]int64, bool, error)
	BlocksForToken(ctx context.Context, address, contract string, offset, limit int) ([]int64, bool, error)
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
		return historybackfill.Page{}, classifyAdapterError(err)
	}
	return page, nil
}

func (a *Adapter) fetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	if job.Stream != StreamHistory || job.Provider != ProviderTronscan {
		return historybackfill.Page{}, permanentFailure(
			"history_tron_stream_mismatch",
			fmt.Errorf("job stream %s/%s is not this adapter's", job.Provider, job.Stream))
	}
	boundary, err := parseBoundary(json.RawMessage(job.FrozenUpperBoundary))
	if err != nil {
		return historybackfill.Page{}, permanentFailure("history_tron_boundary_invalid", err)
	}
	state, err := parseCursor(job.OpaqueCursor)
	if err != nil {
		return historybackfill.Page{}, permanentFailure("history_tron_cursor_invalid", err)
	}
	snapshot, err := a.assets.LoadHistoryAssets(ctx, job)
	if err != nil {
		return historybackfill.Page{}, err
	}
	if snapshot.Revision != job.AllowlistRevision {
		return historybackfill.Page{}, permanentFailure(
			"history_tron_allowlist_drift",
			fmt.Errorf("job froze revision %d but the snapshot is %d",
				job.AllowlistRevision, snapshot.Revision))
	}
	contracts := append([]string(nil), snapshot.Contracts...)
	sort.Strings(contracts)

	positions, exhausted, err := a.discover(ctx, job.Address, contracts, state)
	if err != nil {
		return historybackfill.Page{}, err
	}

	// The boundary is applied HERE, on block height, and it is the only place
	// it is applied. Anything above it belongs to live scanning, which owns
	// everything from H+1 — importing it would double-count against the very
	// scanner this backfill was bounded to hand off to.
	kept := positions[:0]
	for _, position := range positions {
		if position >= 0 && position <= boundary.Position {
			kept = append(kept, position)
		}
	}

	transactions, err := a.importBlocks(ctx, job, kept)
	if err != nil {
		return historybackfill.Page{}, err
	}

	next, done := advanceCursor(state, len(contracts), a.config.PageSize, exhausted)
	encoded, err := json.Marshal(next)
	if err != nil {
		return historybackfill.Page{}, permanentFailure("history_tron_cursor_encoding_failed", err)
	}
	batch, err := newBatch(job, boundary, transactions, a.now().UTC())
	if err != nil {
		return historybackfill.Page{}, permanentFailure("history_tron_batch_invalid", err)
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
) ([]int64, bool, error) {
	switch state.Phase {
	case phaseTRX:
		positions, exhausted, err := a.discovery.BlocksForAddress(
			ctx, address, state.Offset, a.config.PageSize)
		return positions, exhausted, providerCall(err)
	case phaseTRC20:
		if state.AssetIndex >= len(contracts) {
			// Nothing left to walk. Not an error: an allowlist with no TRC-20
			// assets is an ordinary configuration.
			return nil, true, nil
		}
		positions, exhausted, err := a.discovery.BlocksForToken(
			ctx, address, contracts[state.AssetIndex], state.Offset, a.config.PageSize)
		return positions, exhausted, providerCall(err)
	default:
		return nil, true, permanentFailure("history_tron_cursor_invalid",
			fmt.Errorf("unknown phase %q", state.Phase))
	}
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
			return nil, providerCall(err)
		}
		eventTime := envelope.BlockTime
		for _, observation := range envelope.Observations {
			decoded, decodeErr := a.decoder.Decode(observation)
			if decodeErr != nil {
				return nil, permanentFailure("history_tron_malformed_observation", decodeErr)
			}
			if len(decoded.Events) == 0 || !touchesAddress(decoded, job.Address) {
				continue
			}
			transaction, canonicalErr := scan.CanonicalTransaction(
				decoded, nil, &eventTime, ProviderTronscan+":block:"+envelope.Hash)
			if canonicalErr != nil {
				return nil, permanentFailure("history_tron_batch_invalid", canonicalErr)
			}
			transactions = append(transactions, transaction)
		}
	}
	return transactions, nil
}

// touchesAddress reports whether any decoded effect names this wallet.
//
// Compared EXACTLY. Tron addresses are base58check and case significant, so
// folding here would match nothing at all — the failure mode being that a
// funded wallet's entire history imports as empty, with no error, which is
// indistinguishable from a wallet that has never been used.
func touchesAddress(decoded scan.DecodedTransaction, address string) bool {
	for _, event := range decoded.Events {
		for _, effect := range event.Effects {
			if effect.Address == address {
				return true
			}
		}
	}
	return false
}
