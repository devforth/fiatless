// Package solana imports Solana history: getSignaturesForAddress names the slots, the node supplies them.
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
	solanaclient "fiatless/pkg/blockchains/solana/client"
)

// A skipped slot is retryable: another backend behind the same URL may still hold it.
var sentinels = []historybackfill.Sentinel{
	{Err: chainsolana.ErrInvalidObservation, Code: "history_solana_malformed_observation"},
	{Err: chainsolana.ErrInvalidConfiguration, Code: "history_solana_malformed_observation"},
	{Err: chainsolana.ErrSlotSkipped, Code: "history_solana_slot_unavailable", Retryable: true},
	// The same slot or signature page is refused again on every attempt.
	{Err: solanaclient.ErrResponseTooLarge, Code: "history_solana_response_too_large"},
}

const (
	// The cursor encodes getSignaturesForAddress pagination; never resume it elsewhere.
	ProviderSolanaRPC = "solana_rpc"
	// One stream for SOL and every SPL mint: a decoded slot yields both, so splitting would import it twice.
	StreamHistory = "solana_history"

	cursorVersion = 1
	// Far below the RPC ceiling: every discovered slot costs a getBlock on the node live scanning shares.
	defaultPageSize = 100
	// maximumPageSize is the RPC's own ceiling on getSignaturesForAddress.
	maximumPageSize = 1000

	phaseNative = "native"
	phaseSPL    = "spl"
)

// Next is the OLDEST signature on the page: before means "start below".
type DiscoveryPage struct {
	Slots     []int64
	Next      string
	Exhausted bool
}

// The boundary is applied on the slot number, never through before. FirstAvailableSlot is the
// BLOCK store's floor, a different index from the per-address one SlotsForAddress reads.
type Discovery interface {
	SlotsForAddress(ctx context.Context, address, before string, limit int) (DiscoveryPage, error)
	FirstAvailableSlot(ctx context.Context) (int64, error)
}

type BlockSource interface {
	Block(ctx context.Context, position uint64, visit func(chainsolana.Observation) error) (scan.BlockHeader, error)
}

type AssetSnapshot struct {
	Revision int64
	Mints    []string
}

type AssetLoader interface {
	LoadHistoryAssets(ctx context.Context, job historybackfill.Job) (AssetSnapshot, error)
}

type Config struct {
	PageSize int
	// FloorSlot bounds the node's BLOCK store only (the address index has no observable floor). Zero is
	// genesis, the strictest setting, not "unset".
	FloorSlot int64
	// AddressIndexRetentionAttested is an operator attestation, never a proof: no RPC reports the
	// per-address index floor. Only a pre-existing address needs it.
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

// Phase+AssetIndex pick the walk (SOL, then each mint's token account); Before is the position within it.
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

	// An above-boundary slot must not stop the descent: a busy wallet's first page is entirely above it.
	kept := discovered.Slots[:0]
	for _, slot := range discovered.Slots {
		if slot >= 0 && slot <= boundary.Position {
			kept = append(kept, slot)
		}
	}

	// An SPL transfer's account keys name the token ACCOUNT; the owner is only in metadata old ledgers omit.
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

// A short getSignaturesForAddress page means "no older history" or "my index stops here", and the
// RPC cannot say which: only an allocated address's floor or the operator's attestation certifies.
func (a *Adapter) requireTrustworthyFloor(job historybackfill.Job) error {
	if job.HistoryFloorPosition != nil {
		return nil
	}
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

// Refuses a node whose BLOCK store starts above FloorSlot. It cannot prove the per-address index
// covered the range: that index has no queryable floor and ends with the same short page.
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

func advanceCursor(state cursor, mints int, page DiscoveryPage) (cursor, bool, error) {
	if !page.Exhausted {
		if page.Next == "" {
			return cursor{}, false, errors.New(
				"Solana signature page is not exhausted but named no resume signature")
		}
		if page.Next == state.Before {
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

// One wallet filter keeps SPL movements too: the decoder attributes them to the token account's owner.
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

		// Only this wallet's transactions are kept while the block streams by.
		var kept []scan.DecodedTransaction
		header, err := a.blocks.Block(ctx, uint64(slot), func(observation chainsolana.Observation) error {
			decoded, decodeErr := a.decoder.Decode(observation)
			if decodeErr != nil {
				// A stranger's malformed transaction is skipped; one naming a watched account fails the job.
				if !observationNames(observation, watched) {
					return nil
				}
				return historybackfill.PermanentFailure("history_solana_malformed_observation", decodeErr)
			}
			if len(decoded.Events) > 0 && historybackfill.TouchesAddress(decoded, job.Address) {
				kept = append(kept, decoded)
			}
			return nil
		})
		var unreadable *scan.ReadFailure
		if errors.As(err, &unreadable) && unreadable.Reason == chainsolana.TransactionUnreadable {
			// Waits as the live scanner does: spent attempts would leave the job failed after the operator's pass.
			return nil, historybackfill.BackPressure("history_solana_transaction_unreadable", err)
		}
		if err != nil {
			return nil, err
		}
		eventTime := header.BlockTime
		for _, decoded := range kept {
			transaction, canonicalErr := scan.CanonicalTransaction(
				decoded, nil, &eventTime, ProviderSolanaRPC+":block:"+header.Hash)
			if canonicalErr != nil {
				return nil, historybackfill.PermanentFailure("history_solana_batch_invalid", canonicalErr)
			}
			transactions = append(transactions, transaction)
		}
	}
	return transactions, nil
}

// Runs when decoding failed, so it must over-match: an unreadable key counts as a match.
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
