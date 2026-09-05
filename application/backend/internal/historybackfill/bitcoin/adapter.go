// Package bitcoin implements bounded, historical Bitcoin imports that rebuild
// canonical outpoints.
//
// A balance delta is not enough here: spending needs the exact outpoints, so
// the adapter imports whole canonical transactions and bitcoin_utxos is built
// from them through the same writer live scanning uses. Esplora is asked only
// WHICH blocks touched the address; their contents are read from the node
// through the live scanner's own source and decoder, so the index's claims are
// never persisted. A job is one bounded newest-first descent below the frozen
// boundary; live scanning owns everything above it.
package bitcoin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
	"fiatless/pkg/services/esplora"
)

// sentinels are the conditions Classify may call permanent, plus the index's
// rate limit. Missing prevouts need Bitcoin Core >= 25.0, unpruned over the
// scan range; a 404 from the index is a claim about coverage, not an empty wallet.
var sentinels = []historybackfill.Sentinel{
	{Err: chainbitcoin.ErrInvalidObservation, Code: "history_bitcoin_malformed_observation"},
	{Err: chainbitcoin.ErrInvalidConfiguration, Code: "history_bitcoin_malformed_observation"},
	{Err: chainbitcoin.ErrPrevoutUnavailable, Code: "history_bitcoin_prevouts_unavailable"},
	{Err: esplora.ErrRateLimited, Code: "history_bitcoin_provider_unavailable", Retryable: true},
	{Err: esplora.ErrNotFound, Code: "history_bitcoin_provider_rejected"},
}

const (
	// ProviderEsplora names the index, not the node: the cursor encodes Esplora's
	// pagination semantics and must never be resumed against another scheme's.
	ProviderEsplora = "esplora"
	// StreamHistory is Bitcoin's single history stream.
	StreamHistory = "bitcoin_history"

	cursorVersion = 1
)

// DiscoveredTransaction is one row of the address index: which transaction and
// which block. Everything else Esplora says about the transaction is discarded;
// the block read supplies it from the node.
type DiscoveredTransaction struct {
	// TxID is spelled as the index spells it: bare lowercase hex, no 0x, because
	// it goes back out as the resume point and Esplora rejects a 0x prefix.
	TxID string
	// Height is the block this transaction was mined in.
	Height int64
	// Confirmed is the index's own flag; the /chain/ endpoint promises confirmed
	// history only.
	Confirmed bool
}

// DiscoveryPage is one page of the backward walk over an address's history.
type DiscoveryPage struct {
	// Transactions are newest first, the order the resume point depends on.
	Transactions []DiscoveredTransaction
	// Exhausted reports a short page: the index has nothing older.
	Exhausted bool
}

// Discovery is the address-index capability this adapter needs. ConfirmedCount
// is what the terminal page is held to; TipHeight matters because an index
// lagging behind the frozen boundary answers with a short page that is
// indistinguishable from an address with no history.
type Discovery interface {
	Transactions(ctx context.Context, address, lastSeenTxID string) (DiscoveryPage, error)
	ConfirmedCount(ctx context.Context, address string) (int64, error)
	TipHeight(ctx context.Context) (int64, error)
	// BlockHashAt is the index's identity: every answer about an address is
	// indistinguishable from another network's index, but two networks cannot
	// share a block hash.
	BlockHashAt(ctx context.Context, height int64) (string, error)
}

// BlockSource produces the observations for one block. *chainbitcoin.RPCSource
// satisfies it, so an input's prevout is resolved exactly as the live scanner
// resolves it.
type BlockSource interface {
	Block(ctx context.Context, position uint64) (scan.BlockEnvelope[chainbitcoin.Observation], error)
}

// ImportedBlock is the node's identity for one block this page imported from.
// Every bitcoin_utxos row must name its block (NOT NULL, by foreign key) and a
// history batch carries no block ID, so the page writer records these beside it.
type ImportedBlock struct {
	Position   int64
	Hash       string
	ParentHash string
	BlockTime  time.Time
}

// ImportedPage is this adapter's page payload: the Batch the shared canonical
// writer sees, plus the Blocks this package's PageWriter records beside it.
type ImportedPage struct {
	Batch  canonical.Batch
	Blocks []ImportedBlock
}

// Adapter is immutable after construction and safe for concurrent use.
type Adapter struct {
	key       historybackfill.AdapterKey
	discovery Discovery
	blocks    BlockSource
	decoder   *chainbitcoin.Decoder
	now       func() time.Time
}

func NewAdapter(
	blockchainID uuid.UUID,
	discovery Discovery,
	blocks BlockSource,
	decoder *chainbitcoin.Decoder,
) (*Adapter, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("Bitcoin history adapter requires a blockchain id")
	}
	if discovery == nil || blocks == nil || decoder == nil {
		return nil, errors.New(
			"Bitcoin history adapter requires discovery, a block source and a decoder")
	}
	return &Adapter{
		key: historybackfill.AdapterKey{
			BlockchainID: blockchainID, Provider: ProviderEsplora, Stream: StreamHistory,
		},
		discovery: discovery, blocks: blocks, decoder: decoder, now: time.Now,
	}, nil
}

func (a *Adapter) Key() historybackfill.AdapterKey { return a.key }

// cursor carries the walk position and the completeness accounting.
type cursor struct {
	Version int `json:"v"`
	// LastSeen is the OLDEST transaction already consumed; Esplora's
	// last_seen_txid resumes below it.
	LastSeen string `json:"last_seen,omitempty"`
	// Claimed is the index's own confirmed count, captured once on the first
	// page. A pointer: zero is a real answer, distinct from "nobody asked yet".
	Claimed *int64 `json:"claimed,omitempty"`
	// Enumerated is how many UNIQUE transactions the walk has been handed; the
	// terminal page compares it to Claimed.
	Enumerated int64 `json:"seen,omitempty"`
	// FloorHeight is the lowest height reached and FloorTxIDs the ids already
	// counted there. The completeness proof is a count, and an overlapping page
	// (a reorg between requests, an inclusive resume, a retry) would otherwise
	// count a transaction twice and declare the wallet complete with history
	// missing. Only the floor matters because the walk never ascends.
	FloorHeight int64    `json:"floor_height,omitempty"`
	FloorTxIDs  []string `json:"floor_txids,omitempty"`
}

// maximumFloorTxIDs bounds one height's deduplication set; beyond it the walk
// cannot prove uniqueness and says so.
const maximumFloorTxIDs = 1024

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
		return cursor{}, fmt.Errorf("unsupported Bitcoin history cursor version %d", state.Version)
	}
	if state.Enumerated < 0 || (state.Claimed != nil && *state.Claimed < 0) {
		return cursor{}, errors.New("Bitcoin history cursor accounting is negative")
	}
	return state, nil
}

// FetchPage discovers one page of the address's history and imports the blocks
// it names.
func (a *Adapter) FetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	page, err := a.fetchPage(ctx, job)
	if err != nil {
		return historybackfill.Page{}, historybackfill.Classify(ctx, "history_bitcoin", err, sentinels...)
	}
	return page, nil
}

func (a *Adapter) fetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	if job.Stream != StreamHistory || job.Provider != ProviderEsplora {
		return historybackfill.Page{}, historybackfill.PermanentFailure(
			"history_bitcoin_stream_mismatch",
			fmt.Errorf("job stream %s/%s is not this adapter's", job.Provider, job.Stream))
	}
	boundary, err := historybackfill.ParseBoundary(json.RawMessage(job.FrozenUpperBoundary), chainbitcoin.Stream)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_bitcoin_boundary_invalid", err)
	}
	state, err := parseCursor(job.OpaqueCursor)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_bitcoin_cursor_invalid", err)
	}
	// Captured on the first page only: the count only grows, so a walk that
	// enumerates at least what the index claimed at the start is complete.
	if state.Claimed == nil {
		if identityErr := a.verifyIndexNetwork(ctx, boundary); identityErr != nil {
			return historybackfill.Page{}, identityErr
		}
		claimed, countErr := a.discovery.ConfirmedCount(ctx, job.Address)
		if countErr != nil {
			return historybackfill.Page{}, countErr
		}
		if claimed < 0 {
			return historybackfill.Page{}, historybackfill.PermanentFailure("history_bitcoin_provider_rejected",
				fmt.Errorf("address index reported %d confirmed transactions", claimed))
		}
		state.Claimed = &claimed
	}

	discovered, err := a.discovery.Transactions(ctx, job.Address, state.LastSeen)
	if err != nil {
		return historybackfill.Page{}, err
	}

	heights, next, err := a.consume(state, boundary, discovered)
	if err != nil {
		return historybackfill.Page{}, err
	}

	transactions, blocks, err := a.importHeights(ctx, job, heights)
	if err != nil {
		return historybackfill.Page{}, err
	}
	batch, err := historybackfill.NewBatch(job, boundary, transactions, a.now().UTC())
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_bitcoin_batch_invalid", err)
	}
	payload := ImportedPage{Batch: batch, Blocks: blocks}

	if discovered.Exhausted {
		if err := a.verifyCompleteness(ctx, boundary, next); err != nil {
			return historybackfill.Page{}, err
		}
		// A terminal page must not advance the cursor; the worker allows it to repeat.
		return historybackfill.Page{
			OpaqueCursor: append(json.RawMessage(nil), job.OpaqueCursor...),
			Payload:      payload, Done: true,
		}, nil
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_bitcoin_cursor_encoding_failed", err)
	}
	return historybackfill.Page{OpaqueCursor: encoded, Payload: payload, Done: false}, nil
}

// consume reads one discovery page into the heights worth importing and the
// cursor that resumes below it. The frozen boundary is applied here and only
// here; an above-boundary row does NOT stop the descent, because the first
// page of a wallet with post-activation traffic is entirely above it.
func (a *Adapter) consume(
	state cursor, boundary historybackfill.FrozenBoundary, page DiscoveryPage,
) ([]int64, cursor, error) {
	next := state
	heights := make([]int64, 0, len(page.Transactions))
	for _, transaction := range page.Transactions {
		if transaction.TxID == "" {
			// An empty id cannot become the resume point; the walk would re-read
			// the head of the index forever.
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_malformed_observation",
				errors.New("address index listed a transaction with no id"))
		}
		if !transaction.Confirmed {
			// The /chain/ endpoint excludes the mempool by contract; an unconfirmed
			// row that later vanishes would leave a credit with no chain behind it.
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_unconfirmed_history",
				fmt.Errorf("address index returned unconfirmed transaction %s on its confirmed-history endpoint",
					transaction.TxID))
		}
		if transaction.Height <= 0 {
			// Height 0 is genesis, which the node source refuses; a negative
			// height is the index's spelling of "not mined".
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_malformed_observation",
				fmt.Errorf("address index reported height %d for transaction %s",
					transaction.Height, transaction.TxID))
		}
		if next.FloorHeight > 0 && transaction.Height > next.FloorHeight {
			// An ascent means the index re-served an earlier window.
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_walk_ascended",
				fmt.Errorf("address index returned height %d after descending to %d",
					transaction.Height, next.FloorHeight))
		}
		duplicate := false
		switch {
		case next.FloorHeight == 0 || transaction.Height < next.FloorHeight:
			next.FloorHeight = transaction.Height
			next.FloorTxIDs = []string{transaction.TxID}
		default:
			for _, seen := range next.FloorTxIDs {
				if seen == transaction.TxID {
					duplicate = true
					break
				}
			}
			if !duplicate {
				if len(next.FloorTxIDs) >= maximumFloorTxIDs {
					return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_height_too_wide",
						fmt.Errorf("address has more than %d confirmed transactions at height %d, "+
							"which is more than this walk can prove unique",
							maximumFloorTxIDs, transaction.Height))
				}
				next.FloorTxIDs = append(next.FloorTxIDs, transaction.TxID)
			}
		}
		// A duplicate still moves the resume point: it is where the index
		// continues from, not what the walk has counted.
		next.LastSeen = transaction.TxID
		if duplicate {
			continue
		}
		next.Enumerated++
		if transaction.Height <= boundary.Position {
			heights = append(heights, transaction.Height)
		}
	}
	if !page.Exhausted {
		if next.LastSeen == "" {
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_cursor_stalled",
				errors.New("address index returned a full page with no resume point"))
		}
		if next.LastSeen == state.LastSeen {
			// The index returned the page last_seen was supposed to start below.
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_cursor_stalled",
				fmt.Errorf("address index walk did not descend past %s", state.LastSeen))
		}
	}
	return heights, next, nil
}

// verifyCompleteness refuses the terminal page's completeness claim on an
// index that cannot support it. An index behind the frozen boundary cannot have
// served the range, and its short page looks exactly like an empty history
// (retryable: it catches up). A walk that ends before the index's own tx_count
// is a contradiction inside one provider's answers (permanent). Neither check
// proves the index saw every transaction on chain; that residual is inherent to
// an address index and is bounded by running Esplora against this deployment's
// own node.
func (a *Adapter) verifyCompleteness(
	ctx context.Context, boundary historybackfill.FrozenBoundary, state cursor,
) error {
	tip, err := a.discovery.TipHeight(ctx)
	if err != nil {
		return err
	}
	if tip < boundary.Position {
		return historybackfill.RetryableFailure("history_bitcoin_index_behind_boundary",
			fmt.Errorf(
				"address index has read to height %d but this job's frozen boundary is %d, "+
					"so a short page cannot mean this address has no more history",
				tip, boundary.Position))
	}
	if state.Claimed != nil && state.Enumerated < *state.Claimed {
		return historybackfill.PermanentFailure("history_bitcoin_incomplete_enumeration",
			fmt.Errorf(
				"address index reported %d confirmed transactions for this address but "+
					"ended the walk after serving %d",
				*state.Claimed, state.Enumerated))
	}
	return nil
}

// importHeights reads each block from the node and keeps only the transactions
// whose DECODED effects name this wallet, spends as readily as receipts: without
// the input side a wallet whose coins were spent before the cutover would
// appear to hold money it no longer has.
func (a *Adapter) importHeights(
	ctx context.Context, job historybackfill.Job, heights []int64,
) ([]canonical.Transaction, []ImportedBlock, error) {
	if len(heights) == 0 {
		return nil, nil, nil
	}
	// Chain order; nothing downstream requires it.
	sort.Slice(heights, func(i, j int) bool { return heights[i] < heights[j] })

	var transactions []canonical.Transaction
	var blocks []ImportedBlock
	seen := make(map[int64]struct{}, len(heights))
	for _, height := range heights {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		// A block appears once per transaction of this wallet it contains, and a
		// block read at prevout verbosity is megabytes.
		if _, repeat := seen[height]; repeat {
			continue
		}
		seen[height] = struct{}{}

		envelope, err := a.blocks.Block(ctx, uint64(height))
		if err != nil {
			return nil, nil, err
		}
		eventTime := envelope.BlockTime
		kept := 0
		for _, observation := range envelope.Observations {
			decoded, decodeErr := a.decoder.Decode(observation)
			if decodeErr != nil {
				// A stranger's malformed transaction is not this wallet's problem;
				// one naming this wallet fails the job permanently.
				if !observationNames(observation, job.Address) {
					continue
				}
				return nil, nil, historybackfill.PermanentFailure("history_bitcoin_malformed_observation", decodeErr)
			}
			if len(decoded.Events) == 0 || !historybackfill.TouchesAddress(decoded, job.Address) {
				continue
			}
			transaction, canonicalErr := scan.CanonicalTransaction(
				decoded, nil, &eventTime, ProviderEsplora+":block:"+envelope.Hash)
			if canonicalErr != nil {
				return nil, nil, historybackfill.PermanentFailure("history_bitcoin_batch_invalid", canonicalErr)
			}
			transactions = append(transactions, transaction)
			kept++
		}
		if kept == 0 {
			// The index named a block this wallet is not in.
			continue
		}
		if envelope.Hash == "" || envelope.ParentHash == "" || envelope.BlockTime.IsZero() {
			// chain_blocks accepts NULLs, and the live scanner would later reject
			// a partial row as differing from the node envelope.
			return nil, nil, historybackfill.PermanentFailure("history_bitcoin_malformed_observation",
				fmt.Errorf("node block %d carries an incomplete identity", height))
		}
		blocks = append(blocks, ImportedBlock{
			Position: height, Hash: envelope.Hash,
			ParentHash: envelope.ParentHash, BlockTime: envelope.BlockTime.UTC(),
		})
	}
	return transactions, blocks, nil
}

// observationNames reports whether the RAW observation could involve this
// wallet. It is consulted only when decoding failed, so it must be a superset
// of what the decoder would have attributed.
func observationNames(observation chainbitcoin.Observation, address string) bool {
	for _, input := range observation.Inputs {
		if strings.TrimSpace(input.Address) == address {
			return true
		}
	}
	for _, output := range observation.Outputs {
		if strings.TrimSpace(output.Address) == address {
			return true
		}
	}
	return false
}

// verifyIndexNetwork holds the address index to the chain this deployment's
// node is on, using the frozen boundary's hash because it is already trusted.
// It runs before any walk: a walk against the wrong index returns a short page
// immediately, and that short page marks the wallet complete.
func (a *Adapter) verifyIndexNetwork(ctx context.Context, boundary historybackfill.FrozenBoundary) error {
	indexed, err := a.discovery.BlockHashAt(ctx, boundary.Position)
	if err != nil {
		return err
	}
	if bareHash(indexed) == "" {
		return historybackfill.PermanentFailure("history_bitcoin_index_network_unproven",
			fmt.Errorf(
				"address index returned no block hash for height %d, so it cannot be shown "+
					"to index the same chain as this deployment's node; a walk against another "+
					"network's index returns an empty history and marks the wallet synchronized",
				boundary.Position))
	}
	if bareHash(indexed) != bareHash(boundary.BlockHash) {
		return historybackfill.PermanentFailure("history_bitcoin_index_network_mismatch",
			fmt.Errorf(
				"address index has block %s at height %d but this deployment's node froze %s "+
					"there; the index is serving a different Bitcoin network",
				bareHash(indexed), boundary.Position, bareHash(boundary.BlockHash)))
	}
	return nil
}

// bareHash normalizes the two spellings of one block hash. The canonical
// scanner stores 0x-prefixed hashes on every chain; Esplora returns bare hex.
func bareHash(hash string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(hash)), "0x")
}
