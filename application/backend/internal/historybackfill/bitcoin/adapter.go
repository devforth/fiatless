// Package bitcoin imports Bitcoin history: Esplora names the blocks, the node supplies their contents.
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

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"
	"github.com/devforth/fiatless/application/backend/pkg/services/esplora"
)

// Prevouts need Bitcoin Core >= 25.0, unpruned over the scan range. An index 404 is a claim about
// coverage, not an empty wallet.
var sentinels = []historybackfill.Sentinel{
	{Err: chainbitcoin.ErrInvalidObservation, Code: "history_bitcoin_malformed_observation"},
	{Err: chainbitcoin.ErrInvalidConfiguration, Code: "history_bitcoin_malformed_observation"},
	{Err: chainbitcoin.ErrPrevoutUnavailable, Code: "history_bitcoin_prevouts_unavailable"},
	{Err: esplora.ErrRateLimited, Code: "history_bitcoin_provider_unavailable", Retryable: true},
	{Err: esplora.ErrNotFound, Code: "history_bitcoin_provider_rejected"},
	// The same read is refused again on every attempt, from the index or the node.
	{Err: httpclient.ErrResponseTooLarge, Code: "history_bitcoin_response_too_large"},
	{Err: httpclient.ErrTooManyRows, Code: "history_bitcoin_response_too_large"},
}

const (
	// The cursor encodes Esplora's pagination; never resume it against another index.
	ProviderEsplora = "esplora"
	StreamHistory   = "bitcoin_history"

	cursorVersion = 1
)

type DiscoveredTransaction struct {
	// TxID stays in the index's spelling (bare hex): it goes back out as the resume point.
	TxID      string
	Height    int64
	Confirmed bool
}

type DiscoveryPage struct {
	// Transactions are newest first, the order the resume point depends on.
	Transactions []DiscoveredTransaction
	// Exhausted reports a short page: the index has nothing older.
	Exhausted bool
}

// TipHeight exists because a lagging index's short page looks exactly like no history;
// ConfirmedCount is what the terminal page is held to.
type Discovery interface {
	Transactions(ctx context.Context, address, lastSeenTxID string) (DiscoveryPage, error)
	ConfirmedCount(ctx context.Context, address string) (int64, error)
	TipHeight(ctx context.Context) (int64, error)
	// BlockHashAt proves the index's network: two networks cannot share a block hash.
	BlockHashAt(ctx context.Context, height int64) (string, error)
}

type BlockSource interface {
	Block(ctx context.Context, position uint64, visit func(chainbitcoin.Observation) error) (scan.BlockHeader, error)
}

// ImportedBlock exists because bitcoin_utxos rows must name a block and a history batch carries none.
type ImportedBlock struct {
	Position   int64
	Hash       string
	ParentHash string
	BlockTime  time.Time
}

type ImportedPage struct {
	Batch  canonical.Batch
	Blocks []ImportedBlock
}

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

type cursor struct {
	Version int `json:"v"`
	// LastSeen is the oldest transaction consumed; Esplora's last_seen_txid resumes below it.
	LastSeen string `json:"last_seen,omitempty"`
	// Claimed is captured on the first page; nil means not asked yet, zero is a real answer.
	Claimed *int64 `json:"claimed,omitempty"`
	// Enumerated counts unique transactions handed to the walk; the terminal page holds it to Claimed.
	Enumerated int64 `json:"seen,omitempty"`
	// FloorTxIDs are the ids counted at FloorHeight, the lowest height reached: an overlapping page
	// would otherwise count twice and "prove" an incomplete walk. The walk never ascends.
	FloorHeight int64    `json:"floor_height,omitempty"`
	FloorTxIDs  []string `json:"floor_txids,omitempty"`
}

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
	// First page only: the count only grows, so enumerating at least the starting claim is complete.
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

// An above-boundary row must not stop the descent: a busy wallet's first page is entirely above it.
func (a *Adapter) consume(
	state cursor, boundary historybackfill.FrozenBoundary, page DiscoveryPage,
) ([]int64, cursor, error) {
	next := state
	heights := make([]int64, 0, len(page.Transactions))
	for _, transaction := range page.Transactions {
		if transaction.TxID == "" {
			// An empty id as the resume point would re-read the head of the index forever.
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_malformed_observation",
				errors.New("address index listed a transaction with no id"))
		}
		if !transaction.Confirmed {
			// An unconfirmed row that later vanishes would leave a credit with no chain behind it.
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_unconfirmed_history",
				fmt.Errorf("address index returned unconfirmed transaction %s on its confirmed-history endpoint",
					transaction.TxID))
		}
		if transaction.Height <= 0 {
			// Height 0 is genesis, which the node refuses; negative is the index's spelling of "not mined".
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_malformed_observation",
				fmt.Errorf("address index reported height %d for transaction %s",
					transaction.Height, transaction.TxID))
		}
		if next.FloorHeight > 0 && transaction.Height > next.FloorHeight {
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
		// A duplicate still moves the resume point: it is where the index continues from.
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
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_cursor_stalled",
				fmt.Errorf("address index walk did not descend past %s", state.LastSeen))
		}
	}
	return heights, next, nil
}

// A lagging index's short page looks like empty history (retryable); a walk short of the index's
// own tx_count is a contradiction (permanent). Neither proves the index saw every transaction.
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

// Keeps spends as well as receipts: without inputs, coins spent before the cutover would look unspent.
func (a *Adapter) importHeights(
	ctx context.Context, job historybackfill.Job, heights []int64,
) ([]canonical.Transaction, []ImportedBlock, error) {
	if len(heights) == 0 {
		return nil, nil, nil
	}
	sort.Slice(heights, func(i, j int) bool { return heights[i] < heights[j] })

	var transactions []canonical.Transaction
	var blocks []ImportedBlock
	seen := make(map[int64]struct{}, len(heights))
	for _, height := range heights {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		// Read each block once: a block at prevout verbosity is megabytes.
		if _, repeat := seen[height]; repeat {
			continue
		}
		seen[height] = struct{}{}

		// Only this wallet's transactions are kept while the block streams by.
		var kept []scan.DecodedTransaction
		header, err := a.blocks.Block(ctx, uint64(height), func(observation chainbitcoin.Observation) error { //nolint:gosec // G115: consume refused heights below 1
			decoded, decodeErr := a.decoder.Decode(observation)
			if decodeErr != nil {
				// A stranger's malformed transaction is skipped; one naming this wallet fails the job.
				if !observationNames(observation, job.Address) {
					return nil
				}
				return historybackfill.PermanentFailure("history_bitcoin_malformed_observation", decodeErr)
			}
			if len(decoded.Events) > 0 && historybackfill.TouchesAddress(decoded, job.Address) {
				kept = append(kept, decoded)
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		eventTime := header.BlockTime
		for _, decoded := range kept {
			transaction, canonicalErr := scan.CanonicalTransaction(
				decoded, nil, &eventTime, ProviderEsplora+":block:"+header.Hash)
			if canonicalErr != nil {
				return nil, nil, historybackfill.PermanentFailure("history_bitcoin_batch_invalid", canonicalErr)
			}
			transactions = append(transactions, transaction)
		}
		if len(kept) == 0 {
			// The index named a block this wallet is not in.
			continue
		}
		if header.Hash == "" || header.ParentHash == "" || header.BlockTime.IsZero() {
			// chain_blocks accepts NULLs, but the live scanner would later reject a partial row.
			return nil, nil, historybackfill.PermanentFailure("history_bitcoin_malformed_observation",
				fmt.Errorf("node block %d carries an incomplete identity", height))
		}
		blocks = append(blocks, ImportedBlock{
			Position: height, Hash: header.Hash,
			ParentHash: header.ParentHash, BlockTime: header.BlockTime.UTC(),
		})
	}
	return transactions, blocks, nil
}

// observationNames runs when decoding failed, so it must be a superset of what the decoder attributes.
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

// Runs before any walk: a wrong-network index returns a short page at once, marking the wallet complete.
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

// Esplora and the node answer bare hex, as the boundary is stored; case says nothing.
func bareHash(hash string) string {
	return strings.ToLower(strings.TrimSpace(hash))
}
