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

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
)

// Identifiers are encoded from raw bytes, so a mistyped literal can never pose as an adapter bug.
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

type stubDiscovery struct {
	pages map[string][]DiscoveryPage
	calls []discoveryCall
	err   error
	// firstSlot's zero value is genesis, what a full archive reports, so ordinary fixtures pass the floor check.
	firstSlot     int64
	firstSlotErr  error
	firstSlotCall int
	// cancel fires as the call fails: shutdown mid-call returns a truncated body, not the cancellation.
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

type stubBlocks struct {
	blocks    map[uint64]scan.BlockEnvelope[chainsolana.Observation]
	requested []uint64
	err       error
}

func (s *stubBlocks) Block(
	_ context.Context, position uint64, visit func(chainsolana.Observation) error,
) (scan.BlockHeader, error) {
	s.requested = append(s.requested, position)
	if s.err != nil {
		return scan.BlockHeader{}, s.err
	}
	return s.blocks[position].Replay(visit)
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
	// A recorded floor, as for an allocated wallet; without it every terminal page is refused.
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

// Newest-first: a busy wallet's first page lies entirely above H and must not end the walk.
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

// getSignaturesForAddress on the wallet does not list SPL transfers to its token account, so walk that.
func TestTheCursorWalksNativeThenEveryMint(t *testing.T) {
	tokenAccount, err := solanaoutbound.AssociatedTokenAccount(walletAddress, usdcMint)
	if err != nil {
		t.Fatalf("derive the associated token account: %v", err)
	}
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, []string{usdcMint})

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

// Pins the loader contract: the shipped SQLAssetLoader cannot drift, only a substituted one can.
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

// The transport returns either the cancellation or a body cut short by it, by race; both must reach
// the worker's errors.Is(context.Canceled) check, or every deploy costs an attempt.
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

func TestTheActivationPlanNamesThisAdaptersRegisteredKey(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t,
		&stubDiscovery{pages: map[string][]DiscoveryPage{}}, &stubBlocks{}, nil)
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		t.Fatalf("register the Solana history adapter: %v", err)
	}
	plan := EnrollmentPlan(blockchainID, time.Minute, 5)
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

// A pruned index ends in the same short page as an exhausted history; getSignaturesForAddress cannot tell.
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
	// The message must name both indexes: getFirstAvailableBlock proves the block store, not the address index.
	for _, required := range []string{"getSignaturesForAddress", "serves blocks only from slot"} {
		if !strings.Contains(safe.Error(), required) {
			t.Fatalf("failure %q does not say %q; it must name the index it read and "+
				"the one it could not, or it claims a completeness proof it does not have",
				safe.Error(), required)
		}
	}
}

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

// The two halves differ only in HistoryFloorPosition.
func TestAWalletWithNoRecordedFloorIsNeverCertified(t *testing.T) {
	// Positive control: the same walk with a floor completes.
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
	if discovery2.firstSlotCall != 0 {
		t.Fatalf("retention was asked %d times for a wallet that cannot be "+
			"certified either way", discovery2.firstSlotCall)
	}
}
