// Package solana implements bounded, historical Solana imports. The node is
// both discovery and block source: getSignaturesForAddress says WHICH slots
// touched an address, and those slots are read through the live scanner's
// RPCSource and Decoder (getTransaction returns no block hash). An SPL
// transfer never names the wallet in its account keys, so the SPL phases walk
// the derived associated token account per allowlisted mint; the decoder
// attributes the movement to the owner, so one wallet filter keeps both.
package solana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/historybackfill"
	"fiatless/internal/solanaoutbound"
)

// sentinels are the conditions Classify may call permanent; a skipped slot is
// retryable because another backend behind the same URL may still hold it.
var sentinels = []historybackfill.Sentinel{
	{Err: chainsolana.ErrInvalidObservation, Code: "history_solana_malformed_observation"},
	{Err: chainsolana.ErrInvalidConfiguration, Code: "history_solana_malformed_observation"},
	{Err: chainsolana.ErrSlotSkipped, Code: "history_solana_slot_unavailable", Retryable: true},
}

const (
	// ProviderSolanaRPC names the discovery source; the cursor encodes
	// getSignaturesForAddress's pagination and must never be resumed elsewhere.
	ProviderSolanaRPC = "solana_rpc"
	// StreamHistory covers native SOL and every allowlisted SPL mint: a decoded
	// slot yields both at once, so splitting would import every slot twice.
	StreamHistory = "solana_history"

	cursorVersion = 1
	// defaultPageSize is far below the RPC's ceiling because every discovered
	// slot costs a getBlock on the node the live scanner shares.
	defaultPageSize = 100
	// maximumPageSize is the RPC's own ceiling on getSignaturesForAddress.
	maximumPageSize = 1000

	phaseNative = "native"
	phaseSPL    = "spl"
)

// DiscoveryPage is one page of the backward walk over an address's signature
// index. Next is the OLDEST signature on the page: `before` means "start below".
type DiscoveryPage struct {
	Slots []int64
	Next  string
	// Exhausted reports that this walk has no older pages.
	Exhausted bool
}

// Discovery is the node capability this adapter needs. The frozen boundary is
// applied by the caller on the slot number, never through `before`.
// FirstAvailableSlot is the floor of the BLOCK store, a different index from the
// per-address one SlotsForAddress reads; see verifyLedgerFloor.
type Discovery interface {
	SlotsForAddress(ctx context.Context, address, before string, limit int) (DiscoveryPage, error)
	FirstAvailableSlot(ctx context.Context) (int64, error)
}

// BlockSource produces the observations for one slot; *chainsolana.RPCSource
// satisfies it.
type BlockSource interface {
	Block(ctx context.Context, position uint64) (scan.BlockEnvelope[chainsolana.Observation], error)
}

// AssetSnapshot is the allowlist revision this job was frozen against; an asset
// admitted later cannot widen an in-flight import.
type AssetSnapshot struct {
	Revision int64
	Mints    []string
}

type AssetLoader interface {
	LoadHistoryAssets(ctx context.Context, job historybackfill.Job) (AssetSnapshot, error)
}

type Config struct {
	PageSize int
	// FloorSlot is the oldest slot this deployment asserts its node can serve; a
	// walk is refused unless the node's first available BLOCK is at or below it.
	// Zero is genesis, the strictest setting, not an "unset" sentinel. It bounds
	// the block store only: the address index has no observable floor.
	FloorSlot int64
	// AddressIndexRetentionAttested is the operator's statement that the RPC
	// provider retains the PER-ADDRESS signature index far enough back. No RPC
	// reports that floor, so it is an attestation, never a proof. False refuses.
	// A wallet this deployment allocated needs none (its floor is its own
	// activation); this exists only for an address that already existed.
	AddressIndexRetentionAttested bool
}

func (c Config) withDefaults() (Config, error) {
	if c.PageSize == 0 {
		c.PageSize = defaultPageSize
	}
	if c.PageSize < 1 || c.PageSize > maximumPageSize {
		return Config{}, fmt.Errorf(
			"Solana history page size must be between 1 and %d", maximumPageSize)
	}
	if c.FloorSlot < 0 {
		return Config{}, errors.New("Solana history floor slot cannot be negative")
	}
	return c, nil
}

// Adapter is immutable after construction and safe for concurrent use.
type Adapter struct {
	key       historybackfill.AdapterKey
	discovery Discovery
	blocks    BlockSource
	decoder   *chainsolana.Decoder
	assets    AssetLoader
	config    Config
	now       func() time.Time
}

func NewAdapter(
	blockchainID uuid.UUID,
	discovery Discovery,
	blocks BlockSource,
	decoder *chainsolana.Decoder,
	assets AssetLoader,
	config Config,
) (*Adapter, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("Solana history adapter requires a blockchain id")
	}
	if discovery == nil || blocks == nil || decoder == nil || assets == nil {
		return nil, errors.New(
			"Solana history adapter requires discovery, a block source, a decoder and an asset loader")
	}
	resolved, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	return &Adapter{
		key: historybackfill.AdapterKey{
			BlockchainID: blockchainID, Provider: ProviderSolanaRPC, Stream: StreamHistory,
		},
		discovery: discovery, blocks: blocks, decoder: decoder,
		assets: assets, config: resolved, now: time.Now,
	}, nil
}

func (a *Adapter) Key() historybackfill.AdapterKey { return a.key }

// cursor carries two positions: Phase plus AssetIndex say WHICH walk is in
// progress (native SOL, then each mint's associated token account), Before says
// where inside that walk the descent has reached. With only the first, token
// deposits are never imported; with only the second, the walk restarts at the
// head of the index on every delivery.
type cursor struct {
	Version    int    `json:"v"`
	Phase      string `json:"phase"`
	AssetIndex int    `json:"asset"`
	// Before is the OLDEST signature already consumed; empty starts at the head.
	Before string `json:"before,omitempty"`
}

func parseCursor(raw json.RawMessage) (cursor, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return cursor{}, errors.New("cursor must be a JSON object")
	}
	if len(object) == 0 {
		return cursor{Version: cursorVersion, Phase: phaseNative}, nil
	}
	var state cursor
	if err := json.Unmarshal(raw, &state); err != nil {
		return cursor{}, err
	}
	if state.Version != cursorVersion {
		return cursor{}, fmt.Errorf("unsupported Solana history cursor version %d", state.Version)
	}
	if state.Phase != phaseNative && state.Phase != phaseSPL {
		return cursor{}, fmt.Errorf("unknown Solana history cursor phase %q", state.Phase)
	}
	if state.AssetIndex < 0 {
		return cursor{}, errors.New("Solana history cursor asset index cannot be negative")
	}
	return state, nil
}

// FetchPage discovers one page of slots and imports them.
func (a *Adapter) FetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	page, err := a.fetchPage(ctx, job)
	if err != nil {
		return historybackfill.Page{}, historybackfill.Classify(ctx, "history_solana", err, sentinels...)
	}
	return page, nil
}

func (a *Adapter) fetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	if job.Stream != StreamHistory || job.Provider != ProviderSolanaRPC {
		return historybackfill.Page{}, historybackfill.PermanentFailure(
			"history_solana_stream_mismatch",
			fmt.Errorf("job stream %s/%s is not this adapter's", job.Provider, job.Stream))
	}
	boundary, err := historybackfill.ParseBoundary(json.RawMessage(job.FrozenUpperBoundary), chainsolana.Stream)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_solana_boundary_invalid", err)
	}
	state, err := parseCursor(job.OpaqueCursor)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_solana_cursor_invalid", err)
	}
	snapshot, err := a.assets.LoadHistoryAssets(ctx, job)
	if err != nil {
		return historybackfill.Page{}, err
	}
	// The snapshot must be the revision the job froze, or the walk decodes
	// against an asset set the job was not admitted for.
	if snapshot.Revision != job.AllowlistRevision {
		return historybackfill.Page{}, historybackfill.PermanentFailure(
			"history_solana_allowlist_drift",
			fmt.Errorf("job froze revision %d but the snapshot is %d",
				job.AllowlistRevision, snapshot.Revision))
	}
	mints := append([]string(nil), snapshot.Mints...)
	sort.Strings(mints)

	discovered, err := a.discover(ctx, job.Address, mints, state)
	if err != nil {
		return historybackfill.Page{}, err
	}

	// The boundary is applied here and only here. An above-boundary slot does
	// NOT stop the descent: the first page of a wallet with post-activation
	// traffic is entirely above it.
	kept := discovered.Slots[:0]
	for _, slot := range discovered.Slots {
		if slot >= 0 && slot <= boundary.Position {
			kept = append(kept, slot)
		}
	}

	// The raw account keys of an SPL transfer name the token ACCOUNT; the owner
	// appears only in balance metadata that old ledger data omits.
	watched := []string{job.Address}
	for _, mint := range mints {
		tokenAccount, err := solanaoutbound.AssociatedTokenAccount(job.Address, mint)
		if err != nil {
			return historybackfill.Page{}, historybackfill.PermanentFailure(
				"history_solana_token_account_invalid", err)
		}
		watched = append(watched, tokenAccount)
	}
	transactions, err := a.importSlots(ctx, job, kept, watched)
	if err != nil {
		return historybackfill.Page{}, err
	}

	next, done, err := advanceCursor(state, len(mints), discovered)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_solana_cursor_stalled", err)
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_solana_cursor_encoding_failed", err)
	}
	batch, err := historybackfill.NewBatch(job, boundary, transactions, a.now().UTC())
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_solana_batch_invalid", err)
	}
	if done {
		if err := a.requireTrustworthyFloor(job); err != nil {
			return historybackfill.Page{}, err
		}
		if err := a.verifyLedgerFloor(ctx); err != nil {
			return historybackfill.Page{}, err
		}
		// A terminal page must not advance the cursor; the worker allows it to repeat.
		return historybackfill.Page{
			OpaqueCursor: append(json.RawMessage(nil), job.OpaqueCursor...),
			Payload:      batch, Done: true,
		}, nil
	}
	return historybackfill.Page{OpaqueCursor: encoded, Payload: batch, Done: false}, nil
}

// requireTrustworthyFloor refuses to certify a walk whose lower bound nobody can
// vouch for. A short getSignaturesForAddress page means either "no older
// history" or "my index does not reach that far", and the RPC cannot say which;
// believing the first marks the wallet completed and nothing re-runs it. The
// floor is trustworthy only when the range below it is empty by construction:
// an address this deployment allocated cannot have history before its own
// activation. Permanent, not retryable: the node cannot answer differently.
func (a *Adapter) requireTrustworthyFloor(job historybackfill.Job) error {
	if job.HistoryFloorPosition != nil {
		return nil
	}
	// The operator's attestation is the only thing that can stand in for a floor.
	if a.config.AddressIndexRetentionAttested {
		return nil
	}
	return historybackfill.PermanentFailure("history_solana_untrusted_floor", fmt.Errorf(
		"deposit wallet %s has no recorded history floor, so a short "+
			"getSignaturesForAddress page cannot be told apart from an address index "+
			"that stops above this wallet's oldest activity; certifying it would "+
			"claim coverage of a range nothing has read. Let this deployment allocate the "+
			"address; or, on testnet only, set "+
			"SOLANA_HISTORY_ADDRESS_INDEX_RETENTION_ATTESTED=true to record that your "+
			"provider retains the per-address index far enough back. That attestation is "+
			"refused on mainnet — a deployment carrying it will not start — because it "+
			"certifies coverage nothing verified, and the wallet it certifies becomes "+
			"sweepable",
		job.DepositWalletID))
}

// verifyLedgerFloor refuses the terminal page on a node whose BLOCK store
// starts above FloorSlot: such a node cannot have served the range. It does not
// prove that getSignaturesForAddress enumerated the range: the per-address
// index is separate, has no queryable floor, and answers a walk off its end
// with the same short page an exhausted history gives. Checked once per job,
// on the terminal page.
func (a *Adapter) verifyLedgerFloor(ctx context.Context) error {
	first, err := a.discovery.FirstAvailableSlot(ctx)
	if err != nil {
		return err
	}
	if first < 0 {
		return historybackfill.PermanentFailure("history_solana_ledger_floor_unproven",
			fmt.Errorf("Solana node reported first available block %d", first))
	}
	if first > a.config.FloorSlot {
		return historybackfill.PermanentFailure("history_solana_ledger_floor_incomplete",
			fmt.Errorf(
				"Solana node serves blocks only from slot %d but this lane must read "+
					"from slot %d, so this walk cannot have covered its range; note that "+
					"even an in-range block store does not establish that "+
					"getSignaturesForAddress indexed the range, which no Solana RPC "+
					"can be asked",
				first, a.config.FloorSlot))
	}
	return nil
}

// discover asks the node's signature index for one page of the current walk.
func (a *Adapter) discover(
	ctx context.Context, address string, mints []string, state cursor,
) (DiscoveryPage, error) {
	switch state.Phase {
	case phaseNative:
		page, err := a.discovery.SlotsForAddress(ctx, address, state.Before, a.config.PageSize)
		return page, err
	case phaseSPL:
		if state.AssetIndex >= len(mints) {
			// An allowlist with no SPL assets is an ordinary configuration.
			return DiscoveryPage{Exhausted: true}, nil
		}
		tokenAccount, err := solanaoutbound.AssociatedTokenAccount(address, mints[state.AssetIndex])
		if err != nil {
			return DiscoveryPage{}, historybackfill.PermanentFailure("history_solana_token_account_invalid", err)
		}
		page, err := a.discovery.SlotsForAddress(ctx, tokenAccount, state.Before, a.config.PageSize)
		return page, err
	default:
		return DiscoveryPage{}, historybackfill.PermanentFailure("history_solana_cursor_invalid",
			fmt.Errorf("unknown phase %q", state.Phase))
	}
}

// advanceCursor moves through native SOL, then every mint, then terminates.
// Both cursor positions move here and nowhere else.
func advanceCursor(state cursor, mints int, page DiscoveryPage) (cursor, bool, error) {
	if !page.Exhausted {
		if page.Next == "" {
			// Without a resume point the walk would re-read the head forever.
			return cursor{}, false, errors.New(
				"Solana signature page is not exhausted but named no resume signature")
		}
		if page.Next == state.Before {
			// The node returned the page `before` was supposed to start below.
			return cursor{}, false, fmt.Errorf(
				"Solana signature walk did not descend past %s", state.Before)
		}
		state.Before = page.Next
		return state, false, nil
	}
	if state.Phase == phaseNative {
		state.Phase, state.AssetIndex, state.Before = phaseSPL, 0, ""
		return state, mints == 0, nil
	}
	state.AssetIndex++
	state.Before = ""
	return state, state.AssetIndex >= mints, nil
}

// importSlots reads each slot from the node and keeps only the transactions
// whose DECODED effects name this wallet, which covers SPL movements too because
// the decoder attributes them to the token account's owner.
func (a *Adapter) importSlots(
	ctx context.Context, job historybackfill.Job, slots []int64, watched []string,
) ([]canonical.Transaction, error) {
	if len(slots) == 0 {
		return nil, nil
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })

	var transactions []canonical.Transaction
	seenSlot := make(map[int64]struct{}, len(slots))
	for _, slot := range slots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A slot appears once per transaction of this wallet it contains.
		if _, repeat := seenSlot[slot]; repeat {
			continue
		}
		seenSlot[slot] = struct{}{}

		envelope, err := a.blocks.Block(ctx, uint64(slot))
		if err != nil {
			return nil, err
		}
		eventTime := envelope.BlockTime
		for _, observation := range envelope.Observations {
			decoded, decodeErr := a.decoder.Decode(observation)
			if decodeErr != nil {
				// A stranger's malformed transaction is not this wallet's problem;
				// one naming a watched account fails the job permanently.
				if !observationNames(observation, watched) {
					continue
				}
				return nil, historybackfill.PermanentFailure("history_solana_malformed_observation", decodeErr)
			}
			if len(decoded.Events) == 0 || !historybackfill.TouchesAddress(decoded, job.Address) {
				continue
			}
			transaction, canonicalErr := scan.CanonicalTransaction(
				decoded, nil, &eventTime, ProviderSolanaRPC+":block:"+envelope.Hash)
			if canonicalErr != nil {
				return nil, historybackfill.PermanentFailure("history_solana_batch_invalid", canonicalErr)
			}
			transactions = append(transactions, transaction)
		}
	}
	return transactions, nil
}

// observationNames reports whether the RAW observation could involve any
// watched account. It is consulted only when decoding failed, so it must be a
// superset of what the decoder would have attributed: an unreadable key counts
// as a match.
func observationNames(observation chainsolana.Observation, watched []string) bool {
	candidates := append([]string(nil), observation.AccountKeys...)
	for _, balances := range [][]chainsolana.TokenBalance{
		observation.PreTokenBalances, observation.PostTokenBalances,
	} {
		for _, balance := range balances {
			if balance.Owner != nil {
				candidates = append(candidates, *balance.Owner)
			}
		}
	}
	for _, raw := range candidates {
		normalized, err := chainsolana.NormalizeAddress(raw)
		if err != nil || slices.Contains(watched, normalized) {
			return true
		}
	}
	return false
}
