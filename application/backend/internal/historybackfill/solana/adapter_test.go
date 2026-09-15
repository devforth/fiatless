package solana

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/google/uuid"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/historybackfill"
	"fiatless/internal/solanaoutbound"
)

// Identifiers are built from raw bytes and encoded the way the chain does, so a
// hand-typed literal that fails validation can never be mistaken for an adapter
// bug.
func fill(size int, seed byte) []byte {
	raw := make([]byte, size)
	for index := range raw {
		raw[index] = byte(index*7+1) ^ seed
	}
	return raw
}

func address(seed byte) string   { return base58.Encode(fill(32, seed)) }
func signature(seed byte) string { return base58.Encode(fill(64, seed)) }
func blockhash(seed byte) string { return base58.Encode(fill(32, seed|0x40)) }

var (
	walletAddress = address(0x01)
	otherAddress  = address(0x02)
	thirdAddress  = address(0x03)
	usdcMint      = address(0xaa)
)

type discoveryCall struct{ address, before string }

// stubDiscovery serves a scripted page sequence per address and records exactly
// what each call was asked for. The record is the point: it is how the boundary
// and cursor tests prove which address was walked and from where.
type stubDiscovery struct {
	pages map[string][]DiscoveryPage
	calls []discoveryCall
	err   error
	// firstSlot is what the node claims it still retains. The zero value is
	// genesis, which is what a full archive reports and what the adapter's
	// default floor demands, so an ordinary fixture proves completeness without
	// having to say so.
	firstSlot     int64
	firstSlotErr  error
	firstSlotCall int
	// cancel fires as the call fails, reproducing the production ordering: the
	// worker shuts down WHILE the call is in flight, so what comes back is a
	// truncated body rather than the cancellation itself.
	cancel func()
}

func (s *stubDiscovery) SlotsForAddress(
	_ context.Context, account, before string, _ int,
) (DiscoveryPage, error) {
	s.calls = append(s.calls, discoveryCall{address: account, before: before})
	if s.err != nil {
		if s.cancel != nil {
			s.cancel()
		}
		return DiscoveryPage{}, s.err
	}
	pages := s.pages[account]
	if len(pages) == 0 {
		return DiscoveryPage{Exhausted: true}, nil
	}
	s.pages[account] = pages[1:]
	return pages[0], nil
}

func (s *stubDiscovery) FirstAvailableSlot(context.Context) (int64, error) {
	s.firstSlotCall++
	return s.firstSlot, s.firstSlotErr
}

// stubBlocks records which slots were actually read, which is how the boundary
// test proves nothing above H was even fetched.
type stubBlocks struct {
	blocks    map[uint64]scan.BlockEnvelope[chainsolana.Observation]
	requested []uint64
	err       error
}

func (s *stubBlocks) Block(
	_ context.Context, position uint64,
) (scan.BlockEnvelope[chainsolana.Observation], error) {
	s.requested = append(s.requested, position)
	if s.err != nil {
		return scan.BlockEnvelope[chainsolana.Observation]{}, s.err
	}
	return s.blocks[position], nil
}

type stubAssets struct {
	snapshot AssetSnapshot
	err      error
}

func (s stubAssets) LoadHistoryAssets(context.Context, historybackfill.Job) (AssetSnapshot, error) {
	return s.snapshot, s.err
}

func boundaryJSON(t *testing.T, position int64) historybackfill.Boundary {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"position":           position,
		"block_hash":         blockhash(0x11),
		"checkpoint_id":      uuid.New().String(),
		"checkpoint_version": 1,
		"checkpoint_stream":  "live:solana:canonical:v1",
	})
	if err != nil {
		t.Fatalf("encode boundary: %v", err)
	}
	return historybackfill.Boundary(raw)
}

func testJob(
	t *testing.T, blockchainID uuid.UUID, position int64, cursor json.RawMessage,
) historybackfill.Job {
	t.Helper()
	if len(cursor) == 0 {
		cursor = json.RawMessage(`{}`)
	}
	// A wallet THIS deployment allocated, which is the ordinary case: it carries a
	// recorded floor, so a short provider page may be believed. The wallet without
	// one has its own test — a fixture that omitted the floor would make every case
	// below assert the refusal instead of what it was written for.
	floor := int64(0)
	return historybackfill.Job{
		ID: uuid.New(), DepositWalletID: uuid.New(),
		BlockchainID: blockchainID, Address: walletAddress,
		Provider: ProviderSolanaRPC, Stream: StreamHistory,
		FrozenUpperBoundary:  boundaryJSON(t, position),
		HistoryFloorPosition: &floor,
		OpaqueCursor:         cursor, AllowlistRevision: 1, MaxAttempts: 5,
	}
}

func newTestAdapter(
	t *testing.T, discovery Discovery, blocks BlockSource, mints []string,
) (*Adapter, uuid.UUID) {
	t.Helper()
	blockchainID := uuid.New()
	decoder, err := chainsolana.NewDecoder(
		chainsolana.Asset{ChainAssetID: uuid.New(), Decimals: 9},
		map[string]chainsolana.Asset{usdcMint: {ChainAssetID: uuid.New(), Decimals: 6}},
	)
	if err != nil {
		t.Fatalf("build a decoder: %v", err)
	}
	adapter, err := NewAdapter(blockchainID, discovery, blocks, decoder,
		stubAssets{snapshot: AssetSnapshot{Revision: 1, Mints: mints}},
		Config{PageSize: 2})
	if err != nil {
		t.Fatalf("build the adapter: %v", err)
	}
	return adapter, blockchainID
}

// transferObservation is a 1.5 SOL payment costing a 5000 lamport fee.
func transferObservation(slot uint64, from, to string, seed byte) chainsolana.Observation {
	return chainsolana.Observation{
		Signature: signature(seed), BlockHash: blockhash(0x11), Slot: slot,
		AccountKeys:  []string{from, to},
		PreBalances:  []uint64{3_000_000_000, 0},
		PostBalances: []uint64{1_499_995_000, 1_500_000_000},
		FeeLamports:  5_000,
		Succeeded:    true,
	}
}

// TestSlotsAboveTheBoundaryAreNeverRead is the property the whole bounded design
// rests on.
//
// Live scanning owns everything from H+1. If history imported a slot above H the
// same transaction would be written by both lanes; the writer would dedupe the
// event, but the import would have read a slot whose contents live scanning is
// still responsible for reconciling through reorgs.
func TestSlotsAboveTheBoundaryAreNeverRead(t *testing.T) {
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {{Slots: []int64{1200, 900}, Next: signature(0x21), Exhausted: true}},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{
		900:  {Position: 900, Hash: blockhash(0x11), BlockTime: time.Now().UTC()},
		1200: {Position: 1200, Hash: blockhash(0x12), BlockTime: time.Now().UTC()},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	if _, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, nil)); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	for _, slot := range blocks.requested {
		if slot > 1000 {
			t.Fatalf("slot %d above the frozen boundary 1000 was read", slot)
		}
	}
	if len(blocks.requested) != 1 || blocks.requested[0] != 900 {
		t.Fatalf("read %v, want exactly slot 900", blocks.requested)
	}
}

// TestTheDescentContinuesPastNewHeadActivity is the positive assertion the
// newest-first design needs, because its failure mode is silence.
//
// getSignaturesForAddress is NEWEST FIRST. A wallet that saw traffic after its
// activation therefore has a first page consisting entirely of slots ABOVE the
// frozen boundary. If the walk treated that page as "nothing to import, done",
// the wallet would be marked history_sync_status = 'completed' having imported
// none of its actual history, with no error anywhere.
//
// So this asserts both cursor positions move and the older deposit really
// arrives: the walk stays in the native phase, its resume signature advances to
// the oldest entry of page one, and the SECOND delivery — resuming from exactly
// that signature — imports the below-boundary slot.
func TestTheDescentContinuesPastNewHeadActivity(t *testing.T) {
	oldestOfFirstPage := signature(0x31)
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {
			// Head activity, all above H: a full page, so the walk is not exhausted.
			{Slots: []int64{2100, 2000}, Next: oldestOfFirstPage},
			// The wallet's real deposit, below H.
			{Slots: []int64{900}, Next: signature(0x32), Exhausted: true},
		},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{
		900: {
			Position: 900, Hash: blockhash(0x11), BlockTime: time.Now().UTC(),
			Observations: []chainsolana.Observation{
				transferObservation(900, otherAddress, walletAddress, 0x41),
			},
		},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	first, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if first.Done {
		t.Fatal("the walk terminated on a page of post-activation slots; " +
			"every deposit below the boundary would be silently skipped")
	}
	var state cursor
	if err := json.Unmarshal(first.OpaqueCursor, &state); err != nil {
		t.Fatalf("decode cursor: %v", err)
	}
	if state.Phase != phaseNative {
		t.Fatalf("cursor phase = %q, want the native walk to continue", state.Phase)
	}
	if state.Before != oldestOfFirstPage {
		t.Fatalf("cursor resume = %q, want the OLDEST signature of the page (%q); "+
			"anything else re-reads the head forever", state.Before, oldestOfFirstPage)
	}

	second, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, first.OpaqueCursor))
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if len(discovery.calls) != 2 || discovery.calls[1].before != oldestOfFirstPage {
		t.Fatalf("discovery calls = %#v, want the second resumed below %q",
			discovery.calls, oldestOfFirstPage)
	}
	batch, ok := second.Payload.(canonical.Batch)
	if !ok {
		t.Fatalf("payload is %T, want canonical.Batch", second.Payload)
	}
	if len(batch.Transactions) != 1 {
		t.Fatalf("imported %d transactions on the second page, want the below-boundary deposit",
			len(batch.Transactions))
	}
}

// TestTheCursorWalksNativeThenEveryMint. Nothing else advances the phase, so a
// cursor that stalled would leave SPL history unimported while the job reported
// success — the wallet would be marked synchronised having read only its SOL.
//
// It also pins WHICH address the token walk asks about. getSignaturesForAddress
// on a wallet does not list an ordinary SPL transfer into its associated token
// account, so a token phase that walked the wallet again would report zero token
// deposits for a funded wallet and no error at all.
func TestTheCursorWalksNativeThenEveryMint(t *testing.T) {
	tokenAccount, err := solanaoutbound.AssociatedTokenAccount(walletAddress, usdcMint)
	if err != nil {
		t.Fatalf("derive the associated token account: %v", err)
	}
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, []string{usdcMint})

	// Native is exhausted immediately, so the cursor must move to the token phase
	// rather than terminating.
	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if page.Done {
		t.Fatal("the walk terminated before reaching the token phase; " +
			"SPL history would never be imported")
	}
	var state cursor
	if err := json.Unmarshal(page.OpaqueCursor, &state); err != nil {
		t.Fatalf("decode cursor: %v", err)
	}
	if state.Phase != phaseSPL || state.AssetIndex != 0 || state.Before != "" {
		t.Fatalf("cursor = %#v, want the first token walk at the head of the index", state)
	}

	final, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, page.OpaqueCursor))
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if !final.Done {
		t.Fatal("the walk did not terminate after its only mint was exhausted")
	}
	if len(discovery.calls) != 2 {
		t.Fatalf("discovery calls = %#v, want one per walk", discovery.calls)
	}
	if discovery.calls[0].address != walletAddress {
		t.Fatalf("native walk asked about %s, want the wallet", discovery.calls[0].address)
	}
	if discovery.calls[1].address != tokenAccount {
		t.Fatalf("token walk asked about %s, want the derived associated token account %s",
			discovery.calls[1].address, tokenAccount)
	}
}

// TestAWalletWithNoMintsStillTerminates. An allowlist with no SPL assets is an
// ordinary configuration, and a walk that could not terminate would retry until
// it exhausted its attempt budget and failed a healthy wallet.
func TestAWalletWithNoMintsStillTerminates(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t,
		&stubDiscovery{pages: map[string][]DiscoveryPage{}},
		&stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{}}, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !page.Done {
		t.Fatal("a wallet with no mints and no SOL history did not terminate")
	}
}

// TestAStalledDescentIsRefused. A node that ignores `before` hands back the page
// it was told to start below. Accepting it walks the same page until the attempt
// budget is gone and then fails the wallet for a reason unrelated to the cause.
func TestAStalledDescentIsRefused(t *testing.T) {
	resume := signature(0x51)
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {{Slots: []int64{900, 800}, Next: resume}},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery,
		&stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{}}, nil)

	cursorJSON, err := json.Marshal(cursor{
		Version: cursorVersion, Phase: phaseNative, Before: resume,
	})
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	_, err = adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, cursorJSON))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable || safe.Code != "history_solana_cursor_stalled" {
		t.Fatalf("got %v, want a permanent stalled-cursor SafeError", err)
	}
}

// TestOnlyThisWalletsTransactionsAreImported. A Solana slot carries everyone's
// transactions, so without this filter a backfill for one deposit address would
// import the whole chain into the project's ledger.
func TestOnlyThisWalletsTransactionsAreImported(t *testing.T) {
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {{Slots: []int64{900}, Next: signature(0x61), Exhausted: true}},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{
		900: {
			Position: 900, Hash: blockhash(0x11), BlockTime: time.Now().UTC(),
			Observations: []chainsolana.Observation{
				transferObservation(900, otherAddress, walletAddress, 0x62),
				transferObservation(900, otherAddress, thirdAddress, 0x63),
			},
		},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	batch, ok := page.Payload.(canonical.Batch)
	if !ok {
		t.Fatalf("payload is %T, want canonical.Batch", page.Payload)
	}
	if len(batch.Transactions) != 1 {
		t.Fatalf("imported %d transactions, want only this wallet's 1", len(batch.Transactions))
	}
	touched := false
	for _, event := range batch.Transactions[0].Events {
		for _, effect := range event.Effects {
			if effect.Address == walletAddress {
				touched = true
			}
		}
	}
	if !touched {
		t.Fatal("the imported transaction does not touch this wallet")
	}
}

// TestABoundaryFromAnotherChainIsRefused. A boundary frozen by a different
// scanner carries a position from a different height space; importing against it
// would apply an unrelated ceiling.
func TestABoundaryFromAnotherChainIsRefused(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t,
		&stubDiscovery{pages: map[string][]DiscoveryPage{}}, &stubBlocks{}, nil)
	job := testJob(t, blockchainID, 1000, nil)
	raw, err := json.Marshal(map[string]any{
		"position": 1000, "block_hash": blockhash(0x11),
		"checkpoint_id": uuid.New().String(), "checkpoint_version": 1,
		"checkpoint_stream": "live:tron:canonical:v1",
	})
	if err != nil {
		t.Fatalf("encode boundary: %v", err)
	}
	job.FrozenUpperBoundary = historybackfill.Boundary(raw)

	_, err = adapter.FetchPage(context.Background(), job)
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable {
		t.Fatalf("got %v, want a permanent SafeError", err)
	}
}

// TestAnAllowlistDriftIsRefused. The job froze a revision; a snapshot from a
// different one describes assets this boundary was never computed against.
// TestAnAllowlistDriftIsRefused pins the loader interface's contract, not a
// state the shipped loader can reach: SQLAssetLoader builds the snapshot from
// job.AllowlistRevision, so only a substituted implementation can lie here. The
// stub is therefore the point of the test rather than a shortcut in it.
func TestAnAllowlistDriftIsRefused(t *testing.T) {
	blockchainID := uuid.New()
	decoder, err := chainsolana.NewDecoder(
		chainsolana.Asset{ChainAssetID: uuid.New(), Decimals: 9}, nil)
	if err != nil {
		t.Fatalf("decoder: %v", err)
	}
	adapter, err := NewAdapter(blockchainID,
		&stubDiscovery{pages: map[string][]DiscoveryPage{}}, &stubBlocks{}, decoder,
		stubAssets{snapshot: AssetSnapshot{Revision: 7}}, Config{})
	if err != nil {
		t.Fatalf("adapter: %v", err)
	}
	_, err = adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable {
		t.Fatalf("got %v, want a permanent allowlist-drift SafeError", err)
	}
}

// TestProviderFailuresAreClassified. Everything-is-retryable burns a wallet's
// whole attempt budget before anyone is told about a node that genuinely rejects
// it; everything-is-permanent fails a healthy wallet on one rate limit.
func TestProviderFailuresAreClassified(t *testing.T) {
	cases := []struct {
		name      string
		cause     error
		retryable bool
	}{
		{"rate limited", &historybackfill.StatusError{Code: 429, Err: errors.New("too many requests")}, true},
		{"node rejected", &historybackfill.StatusError{Code: 400, Err: errors.New("bad request")}, false},
		{"pruned slot", chainsolana.ErrSlotSkipped, true},
		{"malformed observation", chainsolana.ErrInvalidObservation, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			discovery := &stubDiscovery{err: testCase.cause}
			adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{}, nil)
			_, err := adapter.FetchPage(
				context.Background(), testJob(t, blockchainID, 1000, nil))
			var safe *historybackfill.SafeError
			if !errors.As(err, &safe) {
				t.Fatalf("got %v, want a SafeError", err)
			}
			if safe.Retryable != testCase.retryable {
				t.Fatalf("%s classified retryable=%v, want %v (code %s)",
					testCase.name, safe.Retryable, testCase.retryable, safe.Code)
			}
		})
	}
}

// TestCancellationDoesNotConsumeAnAttempt. A cancelled context is the worker
// shutting down or a lease expiring; charging it to the wallet's failure budget
// would kill healthy wallets on every deploy.
//
// Two cases, because the transport picks between them by race. Only "reports a
// truncated body" is the one that used to strand the wallet: a body cut short by
// our own shutdown reaches the JSON decoder as "unexpected end of JSON input",
// which classifyAdapterError read as a permanent malformed observation. A
// fixture that only ever injects context.Canceled makes the right and the wrong
// answer identical and proves nothing.
func TestCancellationDoesNotConsumeAnAttempt(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		providerErr error
	}{
		{"node reports the cancellation", context.Canceled},
		{"node reports a truncated body", errors.New("solana getSignaturesForAddress: malformed response: unexpected end of JSON input")},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			adapter, blockchainID := newTestAdapter(t,
				&stubDiscovery{err: testCase.providerErr, cancel: cancel}, &stubBlocks{}, nil)
			_, err := adapter.FetchPage(ctx, testJob(t, blockchainID, 1000, nil))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want the cancellation to reach the worker's own "+
					"errors.Is(context.Canceled) check unbroken", err)
			}
		})
	}
}

// TestTheActivationPlanNamesThisAdaptersRegisteredKey is the reachability proof.
//
// The worker claims only rows whose (blockchain, provider, stream) is a
// registered adapter key, and the activation plan is what writes that triple
// onto the row. If they drift, wallet allocation still succeeds and a durable
// job still appears — it is simply never claimed, so the wallet stays at
// history_sync_status = 'pending' forever, every sweep query skips it, and
// nothing anywhere errors. That silence is why this is a test and not a review
// note.
func TestTheActivationPlanNamesThisAdaptersRegisteredKey(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t,
		&stubDiscovery{pages: map[string][]DiscoveryPage{}}, &stubBlocks{}, nil)
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		t.Fatalf("register the Solana history adapter: %v", err)
	}
	plan := ActivationPlan(blockchainID, time.Minute, 5, false)
	if plan.BlockchainID != blockchainID {
		t.Fatalf("plan network = %s, want %s", plan.BlockchainID, blockchainID)
	}
	if len(plan.Streams) == 0 {
		t.Fatal("the activation plan enqueues no stream, so no wallet can ever complete history")
	}
	for _, stream := range plan.Streams {
		key := historybackfill.AdapterKey{
			BlockchainID: blockchainID, Provider: stream.Provider, Stream: stream.Stream,
		}
		if _, ok := registry.Adapter(key); !ok {
			t.Fatalf("activation enqueues %s but no adapter is registered for it; "+
				"every wallet on this network would stay history_sync_status='pending'", key)
		}
	}
}

// TestAPrunedNodeCannotCompleteAWallet is the completeness proof, and it is the
// difference between reading a wallet's history and believing you did.
//
// getSignaturesForAddress has no searched-range field and no error for exhausted
// retention. A walk that reaches the bottom of a PRUNED index returns a short
// page — byte for byte what an address with no older history returns — and the
// adapter would call that Done. The resulting history_sync_status='completed' is
// permanent: nothing re-runs a completed job, and every consolidation query
// treats the flag as proof the address was fully read.
func TestAPrunedNodeCannotCompleteAWallet(t *testing.T) {
	discovery := &stubDiscovery{
		pages:     map[string][]DiscoveryPage{},
		firstSlot: 250_000_000,
	}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{}, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_solana_ledger_floor_incomplete" {
		t.Fatalf("got page %+v err %v, want a history_solana_ledger_floor_incomplete refusal",
			page, err)
	}
	if page.Done {
		t.Fatal("a pruning RPC completed the wallet")
	}
	if safe.Retryable {
		t.Fatal("retention was scheduled for retry; the same node returns the same " +
			"answer and the budget expires into a generic exhaustion code")
	}
	if !strings.Contains(safe.Error(), "250000000") {
		t.Fatalf("failure %q does not name the slot the node actually retains from",
			safe.Error())
	}
	// The check reads getFirstAvailableBlock, which is the BLOCK STORE's floor,
	// and the walk it is vouching for reads the per-address transaction-status
	// index — a different index with no observable floor. An operator who is told
	// "retention verified" will provision an archive node's block store and
	// believe the walk was proven; the message has to say which index was
	// actually asked, or the refusal misrepresents itself in the one place an
	// operator reads it.
	for _, required := range []string{"getSignaturesForAddress", "serves blocks only from slot"} {
		if !strings.Contains(safe.Error(), required) {
			t.Fatalf("failure %q does not say %q; it must name the index it read and "+
				"the one it could not, or it claims a completeness proof it does not have",
				safe.Error(), required)
		}
	}
}

// TestAnArchiveNodeStillCompletesTheWallet is the other half: the guard must not
// be a blanket refusal, and it must cost exactly one call rather than one per
// page.
func TestAnArchiveNodeStillCompletesTheWallet(t *testing.T) {
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{}}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{}, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("an archive node was refused: %v", err)
	}
	if !page.Done {
		t.Fatal("an exhausted walk on an archive node did not terminate")
	}
	if discovery.firstSlotCall != 1 {
		t.Fatalf("retention was asked %d times, want exactly once per completed job",
			discovery.firstSlotCall)
	}
}

// TestRetentionIsNotAskedBeforeTheWalkEnds. The claim being checked is the JOB's,
// not the page's, and a bounded backfill must not spend an extra RPC on every
// delivery re-answering a question about node retention.
func TestRetentionIsNotAskedBeforeTheWalkEnds(t *testing.T) {
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {{Slots: []int64{900}, Next: signature(0x31)}},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{
		900: {Position: 900, Hash: blockhash(0x11), BlockTime: time.Now().UTC()},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if page.Done {
		t.Fatal("a non-exhausted page terminated the walk")
	}
	if discovery.firstSlotCall != 0 {
		t.Fatalf("retention was asked %d times on a nonterminal page, want none",
			discovery.firstSlotCall)
	}
}

// TestAnUnreachableRetentionAnswerIsRetryable. A node that could not answer at
// all is a transport failure, not a proven gap: it must come back rather than
// permanently failing a wallet whose history may be perfectly available.
func TestAnUnreachableRetentionAnswerIsRetryable(t *testing.T) {
	discovery := &stubDiscovery{
		pages:        map[string][]DiscoveryPage{},
		firstSlotErr: errors.New("connection reset by peer"),
	}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{}, nil)

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || !safe.Retryable {
		t.Fatalf("got %v, want a retryable provider failure", err)
	}
}

// TestAWalletWithNoRecordedFloorIsNeverCertified.
//
// getSignaturesForAddress pages newest-first and stops. "This address has no
// older history" and "my address index does not reach that far" are the same
// short page, and no Solana RPC can be asked which one it meant. Marking the
// wallet 'completed' picks the first reading, and nothing ever re-runs a
// completed wallet — so deposits below the index's real floor are missed
// permanently rather than late.
//
// A wallet THIS deployment allocated has a floor recorded at its activation
// checkpoint, and the range below it is empty by construction: there is nothing
// to have missed. A wallet enrolled from an address that already existed has no
// such position, and the plan's alternative — a provider contract stating the
// index reaches the floor — does not exist on Solana.
//
// The two halves here differ in exactly one field.
func TestAWalletWithNoRecordedFloorIsNeverCertified(t *testing.T) {
	// POSITIVE CONTROL. An identical walk with a floor completes, so the refusal
	// below is about the floor rather than about the walk being unfinished.
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{}}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{}, nil)
	allocated := testJob(t, blockchainID, 1000, nil)
	page, err := adapter.FetchPage(context.Background(), allocated)
	if err != nil || !page.Done {
		t.Fatalf("an allocated wallet did not complete: done=%v err=%v", page.Done, err)
	}

	enrolled := testJob(t, blockchainID, 1000, nil)
	enrolled.HistoryFloorPosition = nil

	discovery2 := &stubDiscovery{pages: map[string][]DiscoveryPage{}}
	adapter2, blockchainID2 := newTestAdapter(t, discovery2, &stubBlocks{}, nil)
	enrolled.BlockchainID = blockchainID2

	page, err = adapter2.FetchPage(context.Background(), enrolled)
	if err == nil {
		t.Fatalf("a wallet with no recorded floor was certified complete: %+v", page)
	}
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) {
		t.Fatalf("failure is not a SafeError: %v", err)
	}
	if safe.Retryable {
		t.Fatalf("failure is retryable (%+v); the job would ask the same "+
			"unanswerable question forever and sit at 'running' instead of "+
			"reaching an operator", safe)
	}
	if safe.Code != "history_solana_untrusted_floor" {
		t.Fatalf("failure code = %q, want history_solana_untrusted_floor", safe.Code)
	}
	// The refusal must come BEFORE the node round trip: asking a node about its
	// block store cannot answer a question about the address index, and spending
	// the call implies it might.
	if discovery2.firstSlotCall != 0 {
		t.Fatalf("retention was asked %d times for a wallet that cannot be "+
			"certified either way", discovery2.firstSlotCall)
	}
}
