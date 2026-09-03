// Package solana implements bounded, historical Solana imports.
//
// # Why the node is both the discovery source and the block source
//
// EVM needs Etherscan and Tron needs Tronscan because a node of those chains
// cannot answer "what has this address ever done". A Solana validator can: it
// keeps a per-address signature index, and getSignaturesForAddress reads it. So
// there is no second trust domain here and no API key.
//
// What the signature index CANNOT do is describe the contents of a transaction:
// it returns a signature and a slot and nothing else. Rather than reach for
// getTransaction — which returns no block hash, and canonical/writer.go refuses
// a transaction with an empty Block.Hash — this adapter uses discovery for the
// one question it can answer, WHICH SLOTS touched this address, and then reads
// those slots through the same RPCSource the live scanner uses, decoded by the
// same Decoder. History and live therefore produce identical canonical output by
// construction rather than by careful agreement, and both the block hash and the
// transaction index are real node data.
//
// The cost is one getBlock per slot that actually touched the wallet. For a
// freshly allocated deposit wallet that is usually zero.
//
// # Why SPL discovery walks a different address
//
// getSignaturesForAddress on a WALLET does not return an ordinary SPL transfer
// into that wallet's associated token account: the account keys of such a
// transfer are the two token accounts, and the owner appears nowhere in the
// message. Enumerating by wallet alone would report zero token deposits for a
// funded wallet, with no error. So the SPL phases walk the derived associated
// token account per allowlisted mint instead.
//
// The DECODED side needs no such split: the decoder attributes an SPL movement
// to the token balance's owner, so the same wallet-address filter keeps both
// native and token transactions.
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
	solanalive "fiatless/internal/chainsync/solana/live"
	"fiatless/internal/historybackfill"
)

// sentinels are the proven conditions Classify may call permanent, plus the
// one pruned-backend answer that is retryable because another backend behind
// the same URL may still hold the slot.
var sentinels = []historybackfill.Sentinel{
	{Err: chainsolana.ErrInvalidObservation, Code: "history_solana_malformed_observation"},
	{Err: chainsolana.ErrInvalidConfiguration, Code: "history_solana_malformed_observation"},
	{Err: chainsolana.ErrSlotSkipped, Code: "history_solana_slot_unavailable", Retryable: true},
}

const (
	// ProviderSolanaRPC names the discovery source. It names the node's own wire
	// protocol because the cursor encodes getSignaturesForAddress's pagination
	// semantics: a cursor written against one pagination scheme must never be
	// resumed against another's.
	ProviderSolanaRPC = "solana_rpc"
	// StreamHistory is one stream covering native SOL and every allowlisted SPL
	// mint. The EVM adapter needs two because Etherscan exposes them as separate
	// endpoints with separate shapes; here a decoded slot yields both at once, so
	// splitting would mean importing every slot twice.
	StreamHistory = "solana_history"

	cursorVersion = 1
	// defaultPageSize is deliberately far below the RPC's 1000 ceiling: every
	// discovered slot costs a getBlock, and a bounded backfill competes with the
	// live scanner for the same node.
	defaultPageSize = 100
	// maximumPageSize is the RPC's own ceiling on getSignaturesForAddress.
	maximumPageSize = 1000

	phaseNative = "native"
	phaseSPL    = "spl"
)

// DiscoveryPage is one page of the backward walk over an address's signature
// index.
//
// Next is the resume point: the OLDEST signature on the page, because the index
// is newest-first and `before` means "start below this". Handing back the newest
// one instead would ask for the same page forever.
type DiscoveryPage struct {
	Slots []int64
	Next  string
	// Exhausted reports that this walk has no older pages.
	Exhausted bool
}

// Discovery is the node capability this adapter needs: which slots has an
// address appeared in. The frozen boundary is applied by the caller, on the slot
// number, never through a `before` signature — the boundary is a slot and a
// signature cannot express "at or below slot H" without first reading the very
// history this walk is trying to bound.
//
// FirstAvailableSlot is a PARTIAL completeness statement, and the limit matters:
// it is the floor of the node's block store (getFirstAvailableBlock), which is a
// different index from the per-address transaction-status index that
// SlotsForAddress reads. Solana's JSON-RPC exposes no retention statement for
// that second index at all, so the strongest honest claim is "this node can
// serve the blocks in the range", never "this node indexed every transaction in
// the range by address". See verifyLedgerFloor for what that leaves unproven.
type Discovery interface {
	SlotsForAddress(ctx context.Context, address, before string, limit int) (DiscoveryPage, error)
	FirstAvailableSlot(ctx context.Context) (int64, error)
}

// BlockSource produces the observations for one slot. *chainsolana.RPCSource
// satisfies it, which is the point: the live scanner reads through the same call.
type BlockSource interface {
	Block(ctx context.Context, position uint64) (scan.BlockEnvelope[chainsolana.Observation], error)
}

// AssetSnapshot is the allowlist revision this job was frozen against. Mint
// discovery walks exactly these mints and no others, so an asset admitted after
// the wallet was created cannot silently widen an in-flight import.
type AssetSnapshot struct {
	Revision int64
	Mints    []string
}

type AssetLoader interface {
	LoadHistoryAssets(ctx context.Context, job historybackfill.Job) (AssetSnapshot, error)
}

type Config struct {
	PageSize int
	// FloorSlot is the oldest slot this deployment asserts its node can serve.
	// A walk is refused as incomplete unless the node's own first available
	// BLOCK is at or below it.
	//
	// The zero value is genesis, and it is deliberately the strictest setting
	// rather than an "unset" sentinel: a deployment that has thought about
	// nothing gets the answer that is safe, which is "prove you kept everything".
	// An operator running against a pruning RPC raises it, which is a recorded
	// statement that this deployment's imported history begins there and not
	// before.
	//
	// It bounds the block store only. The address index this adapter walks has no
	// observable floor — verifyLedgerFloor says exactly what that does and does
	// not establish.
	FloorSlot int64
	// AddressIndexRetentionAttested is the operator's statement that this
	// deployment's RPC provider retains the PER-ADDRESS signature index — not just
	// blocks — far enough back to have answered a wallet's whole walk.
	//
	// It is an attestation, never a proof. No Solana RPC reports that index's
	// floor, so there is nothing to verify it against; what it does is record that
	// a human took responsibility for the claim, so an incident can name who
	// asserted it rather than discovering the system assumed it.
	//
	// FALSE IS THE DEFAULT AND IT REFUSES. A wallet this deployment allocated needs
	// no attestation — its floor is its own activation and the range below is empty
	// by construction. This exists only for a wallet imported from an address that
	// already existed, where the alternative is refusing every such wallet forever.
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

// cursor carries TWO positions, and both are load-bearing.
//
// Phase plus AssetIndex say WHICH walk is in progress — native SOL first, then
// each allowlisted mint's associated token account. Before says where inside
// that walk the backward descent has reached.
//
// Collapsing them into one would break in the direction this project keeps
// paying for. With only a walk position the job terminates as soon as native
// history runs out and every token deposit is silently never imported, while the
// wallet is marked history_sync_status = 'completed'. With only a phase the
// descent restarts at the head of the index on every delivery: the same newest
// page forever, so the job never reaches older history and never terminates.
type cursor struct {
	Version    int    `json:"v"`
	Phase      string `json:"phase"`
	AssetIndex int    `json:"asset"`
	// Before is a base58 signature, and it is the OLDEST one already consumed:
	// getSignaturesForAddress is newest-first and `before` means "start below
	// this". Empty means the current walk starts at the head of the index.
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
	boundary, err := historybackfill.ParseBoundary(json.RawMessage(job.FrozenUpperBoundary), solanalive.Stream)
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
	// The loader is an interface, and this asserts the one thing an
	// implementation must never get wrong: the snapshot has to be the revision
	// the job froze, or the walk decodes against an asset set the job was not
	// admitted for. The shipped SQL loader cannot fail it — it builds the
	// snapshot from job.AllowlistRevision and validates every row against it —
	// so this fires only for a future or substituted loader.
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

	// The boundary is applied HERE, on the slot number, and it is the only place
	// it is applied. Anything above it belongs to live scanning, which owns
	// everything from H+1. Note that the descent is NOT stopped by an above-H
	// slot: the index is newest-first, so the first page of a wallet with
	// post-activation traffic is entirely above H, and stopping there would
	// import nothing while reporting success.
	kept := discovered.Slots[:0]
	for _, slot := range discovered.Slots {
		if slot >= 0 && slot <= boundary.Position {
			kept = append(kept, slot)
		}
	}

	// The wallet and its associated token account per mint: the raw account
	// keys of an SPL transfer name the token ACCOUNT, and the owner only
	// appears in balance metadata that old ledger data omits.
	watched := []string{job.Address}
	for _, mint := range mints {
		tokenAccount, err := associatedTokenAccount(job.Address, mint)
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
		// A terminal page must not advance the cursor — the worker compares it
		// against the previous one and a terminal page is allowed to repeat.
		return historybackfill.Page{
			OpaqueCursor: append(json.RawMessage(nil), job.OpaqueCursor...),
			Payload:      batch, Done: true,
		}, nil
	}
	return historybackfill.Page{OpaqueCursor: encoded, Payload: batch, Done: false}, nil
}

// requireTrustworthyFloor refuses to certify a walk whose lower bound nobody can
// vouch for. It runs BEFORE verifyLedgerFloor because it is the stronger question:
// a node whose block store reaches far enough still says nothing about how far its
// per-address index goes.
//
// # The ambiguity
//
// getSignaturesForAddress pages newest-first and stops. "This address has no older
// history" and "my address index does not reach that far" are the SAME response —
// a short page — and Solana's JSON-RPC offers no way to ask the index which one it
// meant. Believing the first reading marks the wallet 'completed', and nothing
// ever re-runs a completed wallet, so deposits below the index's real floor are
// missed permanently rather than late.
//
// # What makes a floor trustworthy
//
// Only that the range below it is EMPTY BY CONSTRUCTION. When this deployment
// allocated the address it did so at an observed checkpoint position, and nothing
// on chain can predate the address's own activation — so there is nothing below to
// have missed and the provider's short page needs no corroboration.
//
// A wallet enrolled because its address ALREADY existed has no such position. The
// alternative the plan allows is a provider contract stating the address index
// reaches the selected floor; no Solana RPC exposes one, so the honest outcome is
// this refusal rather than a completion that means less than it says.
//
// PERMANENT, not retryable: retrying asks the same node the same unanswerable
// question forever and leaves the job at 'running'. 'failed' reaches an operator,
// and it is the status the resume command accepts.
func (a *Adapter) requireTrustworthyFloor(job historybackfill.Job) error {
	if job.HistoryFloorPosition != nil {
		return nil
	}
	// The operator's retention contract is the alternative the plan allows, and
	// it is the only thing that can stand in for a floor here. Recorded as an
	// attestation rather than checked, because there is nothing to check it
	// against — see AddressIndexRetentionAttested.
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

// verifyLedgerFloor runs at the one moment the completeness claim is made — the
// terminal page — and refuses to make it on a node whose ledger provably starts
// too late. It is named for the index it actually reads, because it does not
// prove what this lane would like proven, and a check called verifyRetention
// reads as though it did.
//
// WHAT IT PROVES: getFirstAvailableBlock is the floor of the node's BLOCK STORE.
// If that floor is above FloorSlot, this node cannot serve the range the
// deployment says its history covers, so a walk that just reported "no more
// history" cannot possibly have read it, and the terminal page is refused.
//
// WHAT IT DOES NOT PROVE: that getSignaturesForAddress enumerated the whole
// range. That call reads the per-address transaction-status index, which is a
// SEPARATE index with a separate lifetime — an RPC provider can serve blocks
// from slot N while indexing addresses only from far later, and a node that
// pruned or never built the address index answers a walk off its end with a
// SHORT PAGE, byte for byte the same answer an address with no older history
// gives. Solana's JSON-RPC offers no way to ask that index how far back it goes,
// so the ambiguity survives this check and there is nothing here that closes it.
// The residual risk is a wallet marked 'completed' whose oldest deposits were
// never indexed by the node that answered — which is why the failure message
// below names the index it could not interrogate rather than implying the walk
// was verified.
//
// It is checked once per job rather than per page because the claim being
// verified is the job's, not the page's, and a bounded backfill should not spend
// an extra RPC on every delivery to re-answer a question about node retention.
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
			// Nothing left to walk. Not an error: an allowlist with no SPL assets
			// is an ordinary configuration.
			return DiscoveryPage{Exhausted: true}, nil
		}
		tokenAccount, err := associatedTokenAccount(address, mints[state.AssetIndex])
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
//
// Both cursor positions move here and nowhere else: Before descends inside a
// walk, and Phase/AssetIndex roll over when that walk is exhausted.
func advanceCursor(state cursor, mints int, page DiscoveryPage) (cursor, bool, error) {
	if !page.Exhausted {
		if page.Next == "" {
			// A non-exhausted page with no resume point would leave `before`
			// unset and the walk would re-read the head of the index forever.
			return cursor{}, false, errors.New(
				"Solana signature page is not exhausted but named no resume signature")
		}
		if page.Next == state.Before {
			// The node returned the page `before` was supposed to start below.
			// Accepting it loops on one page until the attempt budget is gone.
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

// importSlots reads each slot from the node and keeps only the transactions that
// touch this wallet.
//
// A slot carries everyone's transactions, so the filter is what stops a backfill
// for one deposit address from importing the whole chain. It matches on the
// DECODED effect addresses rather than on raw account keys, which is what makes
// it agree with the live scanner's own notion of who a transaction touched — and
// what makes one filter cover both native movements and SPL movements, whose
// effects the decoder attributes to the token account's OWNER.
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
		// A slot appears once per transaction of this wallet it contains. Reading
		// it twice is harmless but pointless.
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
				// A stranger's transaction is not this wallet's problem, however
				// it is shaped. Only one whose raw account keys name this wallet
				// or its token accounts can fail the job, and that one is
				// permanent: the same slot decodes the same way on every retry.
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
// watched account: a message account key or a token balance owner. It is
// consulted only when decoding failed, so it must be a superset of what the
// decoder would have attributed — a key that cannot be read counts as a
// match, because skipping a wallet's own malformed transaction is silent and
// failing a stranger's is visible.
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
