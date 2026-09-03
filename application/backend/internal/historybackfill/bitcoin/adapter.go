// Package bitcoin implements bounded, historical Bitcoin imports that rebuild
// canonical outpoints.
//
// # Why a net movement figure is not enough on this chain
//
// The four account-model chains already in this lane can be backfilled from a
// balance delta: a credit or a debit per transaction is the whole truth, and the
// withdrawal lane spends against a number. Bitcoin cannot be spent that way. To
// sign anything the wallet needs the exact OUTPOINTS — txid, vout, value,
// locking script — and their spent/unspent state, and no summary contains them.
// A history import that produces only movements leaves a pre-cutover wallet with
// a balance it cannot spend, which is strictly worse than importing nothing: the
// deposit is credited, the operator surfaces say the address is synchronised,
// and every withdrawal reports insufficient funds against money that is visibly
// there.
//
// This adapter therefore does not reduce anything. It imports whole canonical
// transactions, so chain_effects carries `out:<vout>` for every coin created and
// `in:<prevtxid>:<prevvout>` for every one spent — which is exactly what
// internal/bitcoinutxo already materialises the spendable set from. History and
// live populate bitcoin_utxos through the SAME writer because they produce the
// same canonical rows; there is no second path that could disagree about what is
// spendable.
//
// # Why discovery and contents come from different places
//
// Bitcoin Core answers "what is in this block" and cannot answer "what has this
// address ever done" — an address index is a full re-index of the chain. Esplora
// is that index. So, following the same split the Solana and XRPL adapters use,
// the index is asked ONLY which blocks touched the address, and the contents of
// those blocks are read through the same *chainsync/bitcoin.RPCSource and the
// same Decoder the live scanner uses. History and live therefore produce
// identical canonical output by construction rather than by careful agreement,
// and no historical result posts money on an indexer's description of it: the
// index's claim about a block is never persisted, only its claim that a block is
// worth reading.
//
// # Why there is no second cursor for "new activity"
//
// The legacy Esplora wallet-sync source needed two cursor positions because it
// was a REPEATING stream: Esplora pages newest-first, so a stream that resumed
// from the last transaction it walked resumed from the OLDEST one, and after the
// first backfill it never saw another deposit while still reporting success.
//
// This lane is not that shape. A history job is a single bounded descent below
// the frozen boundary H; live scanning owns H+1 onwards from the moment the
// wallet was activated, so there is no second walk to lose. The two positions
// the cursor does carry are the walk position and the completeness accounting,
// and advanceCursor refuses a page that fails to descend — the same failure mode
// arriving by a different route.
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
	bitcoinlive "fiatless/internal/chainsync/bitcoin/live"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
	"fiatless/pkg/services/esplora"
)

// sentinels are the proven conditions Classify may call permanent, and the
// index's own rate limit. A node without input prevouts cannot describe a
// spend at all — every debit would be dropped and every fee wrong — and the
// one fix is Bitcoin Core >= 25.0, unpruned over the scan range. A 404 from
// the address index is a claim about coverage, not an empty wallet.
var sentinels = []historybackfill.Sentinel{
	{Err: chainbitcoin.ErrInvalidObservation, Code: "history_bitcoin_malformed_observation"},
	{Err: chainbitcoin.ErrInvalidConfiguration, Code: "history_bitcoin_malformed_observation"},
	{Err: chainbitcoin.ErrPrevoutUnavailable, Code: "history_bitcoin_prevouts_unavailable"},
	{Err: esplora.ErrRateLimited, Code: "history_bitcoin_provider_unavailable", Retryable: true},
	{Err: esplora.ErrNotFound, Code: "history_bitcoin_provider_rejected"},
}

const (
	// ProviderEsplora names the discovery source. It names the index rather than
	// the node because the cursor encodes Esplora's pagination semantics: a
	// cursor written against one pagination scheme must never be resumed against
	// another's.
	ProviderEsplora = "esplora"
	// StreamHistory is Bitcoin's single history stream. There is no token
	// standard on this chain, so unlike EVM there is nothing to split.
	StreamHistory = "bitcoin_history"

	cursorVersion = 1
)

// DiscoveredTransaction is one row of the address index: which transaction, and
// which block it landed in. Nothing else is carried forward. Everything Esplora
// says about the transaction's contents — its inputs, outputs, values and fee —
// is deliberately discarded, because the block read supplies all of it from the
// node as part of the envelope the live scanner decodes. Keeping the index's
// version would create a second opinion about the same money that nothing
// reconciles.
type DiscoveredTransaction struct {
	// TxID is spelled as the index spells it: bare lowercase hex, no 0x. It goes
	// back out on the wire as the next page's resume point, and Esplora rejects
	// a 0x-prefixed id.
	TxID string
	// Height is the block this transaction was mined in.
	Height int64
	// Confirmed is the index's own confirmation flag. The /chain/ endpoint
	// promises confirmed history only, and this adapter holds it to that.
	Confirmed bool
}

// DiscoveryPage is one page of the backward walk over an address's history.
type DiscoveryPage struct {
	// Transactions are newest first, which is the order Esplora returns and the
	// order the resume point below depends on.
	Transactions []DiscoveredTransaction
	// Exhausted reports a short page: the index has nothing older for this
	// address.
	Exhausted bool
}

// Discovery is the address-index capability this adapter needs.
//
// The three calls answer three different questions and all three are load
// bearing. Transactions is the walk. ConfirmedCount is the index's own row count
// for the address, which is what the terminal page is held to — the equivalent
// of the searched-range check the XRPL adapter makes and the row-count check the
// Tron one makes. TipHeight is how far the index itself has read, because an
// index lagging behind the frozen boundary answers a walk with a short page that
// is byte for byte identical to an address with no history.
type Discovery interface {
	Transactions(ctx context.Context, address, lastSeenTxID string) (DiscoveryPage, error)
	ConfirmedCount(ctx context.Context, address string) (int64, error)
	TipHeight(ctx context.Context) (int64, error)
	// BlockHashAt is the index's identity. Every other call here is a question
	// about an address, and every answer to a question about an address is
	// indistinguishable from the answer a DIFFERENT NETWORK'S index gives: an
	// unused address, no history, walk complete. This is the one call whose
	// answer differs, because two networks cannot share a block hash.
	BlockHashAt(ctx context.Context, height int64) (string, error)
}

// BlockSource produces the observations for one block. *chainbitcoin.RPCSource
// satisfies it, which is the point: the live scanner reads through the same call
// at the same verbosity, so an input's prevout — the only place a debit's
// address and value exist — is resolved identically here.
type BlockSource interface {
	Block(ctx context.Context, position uint64) (scan.BlockEnvelope[chainbitcoin.Observation], error)
}

// ImportedBlock is the node's identity for one block this page imported from.
//
// It is carried out of the adapter because the coin set needs it. Every row in
// bitcoin_utxos names the block it was observed in — NOT NULL, by foreign key,
// so a coin cannot enter the spendable set without saying where it came from —
// and a history batch supplies no block ID: the shared page writer refuses one,
// correctly, since an address index's word about a block is not authoritative.
// This is the node's word about it, read from the same envelope the effects were
// decoded from, so the provenance a coin records is as real as the coin.
type ImportedBlock struct {
	Position   int64
	Hash       string
	ParentHash string
	BlockTime  time.Time
}

// ImportedPage is this adapter's page payload.
//
// A bare canonical.Batch is what the four account-model adapters return and it
// is not enough here, for the reason ImportedBlock states. Batch is still the
// only thing the shared canonical writer ever sees; Blocks is consumed by this
// package's own PageWriter beside it, in the same transaction.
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

// cursor carries the walk position and the completeness accounting, and both are
// durable for the same reason: a history job is delivered as many pages, and a
// fact captured on one page has to survive to the page that uses it.
type cursor struct {
	Version int `json:"v"`
	// LastSeen is the OLDEST transaction already consumed, and it is what
	// Esplora's last_seen_txid resumes BELOW. Handing back the newest one
	// instead would ask for the same page forever.
	LastSeen string `json:"last_seen,omitempty"`
	// Claimed is the index's own count of this address's confirmed
	// transactions, captured once on the first page. A pointer, because zero is
	// a real answer — an address that has never been used — and a job that could
	// not tell "the index said zero" from "nobody asked yet" would accept an
	// unproven walk as complete.
	Claimed *int64 `json:"claimed,omitempty"`
	// Enumerated is how many UNIQUE transactions the walk has been handed. The
	// terminal page compares it to Claimed; see verifyCompleteness.
	Enumerated int64 `json:"seen,omitempty"`
	// FloorHeight is the lowest height the walk has reached, and FloorTxIDs are
	// the ids already counted at exactly that height.
	//
	// They exist because the completeness proof is a COUNT. The walk descends
	// newest-first through a paginated index, and a page that overlaps the one
	// before it — a reorg between requests, a provider that resumes inclusively,
	// a retried page — hands back transactions already counted. Counting them
	// twice reaches the index's own total while having seen fewer transactions
	// than it claims, so the wallet is declared fully imported with real history
	// missing, and every later credit and consolidation is computed from it.
	//
	// Only the floor height needs remembering: the walk never ascends, so a
	// duplicate can only appear at the height it is still working through.
	FloorHeight int64    `json:"floor_height,omitempty"`
	FloorTxIDs  []string `json:"floor_txids,omitempty"`
}

// maximumFloorTxIDs bounds what one height's deduplication set may grow to. An
// address with more confirmed transactions than this in a single block is
// beyond what this walk can prove unique, and saying so is the only honest
// answer — silently stopping the deduplication would put the count back where
// it started.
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
	boundary, err := historybackfill.ParseBoundary(json.RawMessage(job.FrozenUpperBoundary), bitcoinlive.Stream)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_bitcoin_boundary_invalid", err)
	}
	state, err := parseCursor(job.OpaqueCursor)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_bitcoin_cursor_invalid", err)
	}
	// Captured on the FIRST page and never again. Taking it at the start is the
	// sound direction: the count only grows, so a walk that enumerates at least
	// as many rows as the index claimed when it began has been served everything
	// the index then held, and later arrivals only make the comparison safer.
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
		// A terminal page must not advance the cursor — the worker compares it
		// against the previous one and a terminal page is allowed to repeat.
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
// cursor that resumes below it.
//
// The frozen boundary is applied HERE, on the block height, and it is the only
// place it is applied. Anything above it belongs to live scanning, which has
// owned everything from H+1 since the wallet was activated. Note the descent is
// NOT stopped by an above-H row: the index is newest-first, so the first page of
// a wallet with post-activation traffic is entirely above H, and stopping there
// would import nothing while reporting success.
func (a *Adapter) consume(
	state cursor, boundary historybackfill.FrozenBoundary, page DiscoveryPage,
) ([]int64, cursor, error) {
	next := state
	heights := make([]int64, 0, len(page.Transactions))
	for _, transaction := range page.Transactions {
		if transaction.TxID == "" {
			// An empty id cannot become the resume point, and a page that ended
			// on one would leave last_seen unset — the walk would re-read the
			// head of the index until the attempt budget ran out.
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_malformed_observation",
				errors.New("address index listed a transaction with no id"))
		}
		if !transaction.Confirmed {
			// The /chain/ endpoint excludes the mempool by contract. An
			// unconfirmed row here means the contract changed, and importing one
			// that later vanishes would leave a credit with no chain behind it.
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_unconfirmed_history",
				fmt.Errorf("address index returned unconfirmed transaction %s on its confirmed-history endpoint",
					transaction.TxID))
		}
		if transaction.Height <= 0 {
			// Height 0 is the genesis block, which the node source refuses
			// outright because it carries no parent hash; a negative height is
			// the index's spelling of "not mined". Neither can be imported, and
			// skipping either silently would drop real history.
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_malformed_observation",
				fmt.Errorf("address index reported height %d for transaction %s",
					transaction.Height, transaction.TxID))
		}
		if next.FloorHeight > 0 && transaction.Height > next.FloorHeight {
			// A newest-first walk descends. An ascent means the index re-served an
			// earlier window, and every row of it would be counted a second time.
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
		// Newest first, so every row moves the resume point down and the LAST
		// row of the page is where the next one starts. A duplicate still moves
		// it: the resume point is where the index continues from, not what the
		// walk has counted.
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
			// Accepting it loops on one page until the attempt budget is gone.
			return nil, cursor{}, historybackfill.PermanentFailure("history_bitcoin_cursor_stalled",
				fmt.Errorf("address index walk did not descend past %s", state.LastSeen))
		}
	}
	return heights, next, nil
}

// verifyCompleteness runs at the one moment the completeness claim is made — the
// terminal page — and refuses to make it on an index that cannot support it.
//
// # What the two checks establish
//
// The tip check holds the index to the FROZEN BOUNDARY. History claims every
// transaction at or below H; an index that has itself only read to H-n cannot
// have served that range, and the way it says so is a short page, which is byte
// for byte the answer an address with no older history gives. It is retryable
// because an index behind the node catches up.
//
// The count check holds the index to ITS OWN ROW COUNT. chain_stats.tx_count is
// the index's statement of how many confirmed transactions this address has;
// the walk counts what it was actually handed. A short page that arrives before
// that many rows have been served is a contradiction inside one provider's own
// answers, not a wallet with no history, and no amount of retrying resolves a
// contradiction — so it is permanent and the job dies where an operator can see
// it.
//
// # What they do not establish
//
// Neither proves the index observed every transaction the chain contains for
// this address. An index that never saw a transaction reports a tx_count that
// does not include it and a walk that enumerates exactly that many rows, and the
// two agree perfectly. That residual is inherent to depending on an address
// index at all — the node has no address index to cross-check against, which is
// why Esplora is here — and it is bounded by running Esplora against the same
// deployment's own node rather than a third party's.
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
// that touch this wallet.
//
// A block carries everyone's transactions, so the filter is what stops a
// backfill for one deposit address from importing the whole chain. It matches on
// the DECODED effect addresses rather than on the index's row, which is what
// makes it agree with the live scanner's own notion of who a transaction
// touched — and it keeps a transaction that spends this wallet's coins as
// readily as one that pays it, because both sides produce effects naming the
// address. That symmetry is what lets bitcoinutxo mark a pre-cutover spend
// spent: without the input side, a wallet whose coins were spent before the
// cutover would import only the receipts and appear to hold money it no longer
// has.
func (a *Adapter) importHeights(
	ctx context.Context, job historybackfill.Job, heights []int64,
) ([]canonical.Transaction, []ImportedBlock, error) {
	if len(heights) == 0 {
		return nil, nil, nil
	}
	// Ascending, so a page's blocks are imported in chain order. Nothing
	// downstream requires it — the canonical writer sorts, and the UTXO lane
	// replays ascending on its own — but it costs nothing and keeps a page's
	// rows readable next to the chain.
	sort.Slice(heights, func(i, j int) bool { return heights[i] < heights[j] })

	var transactions []canonical.Transaction
	var blocks []ImportedBlock
	seen := make(map[int64]struct{}, len(heights))
	for _, height := range heights {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		// A block appears once per transaction of this wallet it contains.
		// Reading it twice is harmless but pointless, and these reads are the
		// expensive part of the lane: a Bitcoin block at the verbosity the
		// prevouts require is megabytes.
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
				// A stranger's transaction is not this wallet's problem, however
				// it is shaped. Only one whose raw inputs or outputs name this
				// wallet can fail the job, and that one is permanent: the same
				// block decodes the same way on every retry.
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
			// The index named a block this wallet is not in — an ordinary
			// outcome of a page whose other rows matched. Recording its identity
			// anyway would claim provenance nothing here uses.
			continue
		}
		if envelope.Hash == "" || envelope.ParentHash == "" || envelope.BlockTime.IsZero() {
			// A partial identity is worse than none: chain_blocks accepts NULLs,
			// and a row with a missing parent hash is one the live scanner would
			// later reject as differing from the node envelope — halting
			// ingestion on a block this lane wrote.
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
// wallet: a spent input or a created output. It is consulted only when
// decoding failed, so it must be a superset of what the decoder would have
// attributed; the decoder does nothing to an address but trim it, so neither
// does this.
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
// node is actually on.
//
// The frozen boundary is the comparison point because it is already trusted:
// its hash was written by the live scanner from the node, at a height the node
// has produced, and it is on this job. So one call answers the question with no
// new configuration to set, no genesis constant to keep per network, and
// nothing that can be set to the wrong value.
//
// It runs once per job, on the first page, beside the confirmed count — before
// any walk, because a walk against the wrong index returns a short page
// immediately and that short page is what marks the wallet complete.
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
