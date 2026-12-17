package bitcoin

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/services/esplora"
)

// Real signet addresses: the UTXO lane decodes them to derive locking scripts.
const (
	walletAddress  = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	foreignAddress = "tb1qqgpqyqszqgpqyqszqgpqyqszqgpqyqszltzre5"
	// treasuryAddress is the main wallet; it appears in no fixture block, so every coin is the deposit wallet's.
	treasuryAddress = "tb1qqvpsxqcrqvpsxqcrqvpsxqcrqvpsxqcr7mrzn4"
)

// testHash is bare lowercase hex, as Esplora and the canonical side both spell it.
func testHash(seed byte) string {
	raw := make([]byte, 32)
	raw[31] = seed
	return hex.EncodeToString(raw)
}

type discoveryCall struct{ address, lastSeen string }

type stubDiscovery struct {
	pages    []DiscoveryPage
	calls    []discoveryCall
	claimed  int64
	tip      int64
	counts   int
	tips     int
	walkErr  error
	countErr error
	tipErr   error
	// cancel fires as the walk fails: shutdown mid-call returns a truncated body, not the cancellation.
	cancel func()
	// indexHash overrides the index's block at the boundary height; the default matches the boundary.
	indexHash    string
	indexHashSet bool
	indexHashErr error
	identities   int
	order        []string
}

func (s *stubDiscovery) Transactions(
	_ context.Context, address, lastSeenTxID string,
) (DiscoveryPage, error) {
	s.order = append(s.order, "transactions")
	s.calls = append(s.calls, discoveryCall{address: address, lastSeen: lastSeenTxID})
	if s.walkErr != nil {
		if s.cancel != nil {
			s.cancel()
		}
		return DiscoveryPage{}, s.walkErr
	}
	if len(s.pages) == 0 {
		return DiscoveryPage{Exhausted: true}, nil
	}
	page := s.pages[0]
	s.pages = s.pages[1:]
	return page, nil
}

func (s *stubDiscovery) ConfirmedCount(context.Context, string) (int64, error) {
	s.order = append(s.order, "count")
	s.counts++
	if s.countErr != nil {
		return 0, s.countErr
	}
	return s.claimed, nil
}

func (s *stubDiscovery) BlockHashAt(_ context.Context, height int64) (string, error) {
	s.order = append(s.order, "identity")
	s.identities++
	if s.indexHashErr != nil {
		return "", s.indexHashErr
	}
	if s.indexHashSet {
		return s.indexHash, nil
	}
	_ = height
	return testHash(9), nil
}

func (s *stubDiscovery) TipHeight(context.Context) (int64, error) {
	s.tips++
	if s.tipErr != nil {
		return 0, s.tipErr
	}
	return s.tip, nil
}

type stubBlocks struct {
	blocks    map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]
	requested []uint64
	err       error
}

func (s *stubBlocks) Block(
	_ context.Context, position uint64, visit func(chainbitcoin.Observation) error,
) (scan.BlockHeader, error) {
	s.requested = append(s.requested, position)
	if s.err != nil {
		return scan.BlockHeader{}, s.err
	}
	envelope, ok := s.blocks[position]
	if !ok {
		return scan.BlockHeader{}, fmt.Errorf("no block at %d", position)
	}
	return envelope.Replay(visit)
}

func blockWith(
	position uint64, observations ...chainbitcoin.Observation,
) scan.BlockEnvelope[chainbitcoin.Observation] {
	return scan.BlockEnvelope[chainbitcoin.Observation]{
		Position: position, Hash: testHash(byte(position)),
		ParentHash: testHash(byte(position - 1)),
		BlockTime:  time.Unix(1700000000, 0).UTC(),
		Observations: append(
			[]chainbitcoin.Observation{coinbase(position)}, observations...),
	}
}

// Every block needs a coinbase at index 0: the node source checks the shape.
func coinbase(position uint64) chainbitcoin.Observation {
	return chainbitcoin.Observation{
		TxID: testHash(byte(200 + position%50)), TransactionIndex: 0,
		BlockHash: testHash(byte(position)), BlockNumber: position,
		BlockTime: time.Unix(1700000000, 0).UTC(), IsCoinbase: true,
		Outputs: []chainbitcoin.Output{{Index: 0, Address: foreignAddress, ValueSat: 5_000_000_000}},
	}
}

func deposit(position uint64, seed byte, valueSat int64) chainbitcoin.Observation {
	return chainbitcoin.Observation{
		TxID: testHash(seed), TransactionIndex: 1,
		BlockHash: testHash(byte(position)), BlockNumber: position,
		BlockTime: time.Unix(1700000000, 0).UTC(),
		Inputs: []chainbitcoin.Input{{
			PrevTxID: testHash(seed + 100), PrevVout: 0,
			Address: foreignAddress, ValueSat: valueSat + 1000,
		}},
		Outputs: []chainbitcoin.Output{{Index: 0, Address: walletAddress, ValueSat: valueSat}},
	}
}

func spend(position uint64, seed, fundingSeed byte, valueSat int64) chainbitcoin.Observation {
	return chainbitcoin.Observation{
		TxID: testHash(seed), TransactionIndex: 1,
		BlockHash: testHash(byte(position)), BlockNumber: position,
		BlockTime: time.Unix(1700000000, 0).UTC(),
		Inputs: []chainbitcoin.Input{{
			PrevTxID: testHash(fundingSeed), PrevVout: 0,
			Address: walletAddress, ValueSat: valueSat,
		}},
		Outputs: []chainbitcoin.Output{{
			Index: 0, Address: foreignAddress, ValueSat: valueSat - 1000,
		}},
	}
}

func boundaryJSON(t *testing.T, position int64) historybackfill.Boundary {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"position":           position,
		"block_hash":         testHash(9),
		"checkpoint_id":      uuid.New().String(),
		"checkpoint_version": 1,
		"checkpoint_stream":  "live:bitcoin:canonical:v1",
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
	return historybackfill.Job{
		ID: uuid.New(), BlockchainID: blockchainID, Address: walletAddress,
		Provider: ProviderEsplora, Stream: StreamHistory,
		FrozenUpperBoundary: boundaryJSON(t, position),
		OpaqueCursor:        cursor, AllowlistRevision: 1, MaxAttempts: 5,
	}
}

func newTestAdapter(
	t *testing.T, discovery Discovery, blocks BlockSource,
) (*Adapter, uuid.UUID) {
	t.Helper()
	blockchainID := uuid.New()
	decoder, err := chainbitcoin.NewDecoder(chainbitcoin.Asset{ChainAssetID: uuid.New()})
	if err != nil {
		t.Fatalf("build a decoder: %v", err)
	}
	adapter, err := NewAdapter(blockchainID, discovery, blocks, decoder)
	if err != nil {
		t.Fatalf("build the adapter: %v", err)
	}
	return adapter, blockchainID
}

func importedOf(t *testing.T, page historybackfill.Page) ImportedPage {
	t.Helper()
	imported, ok := page.Payload.(ImportedPage)
	if !ok {
		t.Fatalf("payload has type %T, want ImportedPage", page.Payload)
	}
	return imported
}

func batchOf(t *testing.T, page historybackfill.Page) canonical.Batch {
	t.Helper()
	return importedOf(t, page).Batch
}

// effectKeys maps "txhash out:<vout>" (created) and "txhash in:<prevtxid>:<prevvout>" (spent) to addresses.
func effectKeys(batch canonical.Batch) map[string]string {
	keys := make(map[string]string)
	for _, transaction := range batch.Transactions {
		for _, event := range transaction.Events {
			for _, effect := range event.Effects {
				keys[transaction.TxHash+" "+effect.EffectKey] = effect.Address
			}
		}
	}
	return keys
}

// The index is newest-first, so post-activation rows come first: consume them, import nothing, keep going.
func TestTheFrozenBoundaryIsTheOnlyCeilingImported(t *testing.T) {
	discovery := &stubDiscovery{claimed: 2, tip: 2000, pages: []DiscoveryPage{{
		Transactions: []DiscoveredTransaction{
			{TxID: testHash(2), Height: 1500, Confirmed: true},
			{TxID: testHash(1), Height: 900, Confirmed: true},
		},
		Exhausted: true,
	}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		900:  blockWith(900, deposit(900, 1, 700_000)),
		1500: blockWith(1500, deposit(1500, 2, 500_000)),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !page.Done {
		t.Fatal("a short page did not terminate the walk")
	}
	for _, position := range blocks.requested {
		if position > 1000 {
			t.Fatalf("read block %d, above the frozen boundary 1000; live scanning "+
				"already owns it and importing it double-counts", position)
		}
	}
	if len(blocks.requested) != 1 || blocks.requested[0] != 900 {
		t.Fatalf("read blocks %v, want only the one at or below the boundary",
			blocks.requested)
	}
	batch := batchOf(t, page)
	if len(batch.Transactions) != 1 || batch.Transactions[0].Block.Position != 900 {
		t.Fatalf("imported %d transactions %v, want the one below the boundary",
			len(batch.Transactions), batch.Transactions)
	}
}

func TestTheImportProducesOutpointsNotMovements(t *testing.T) {
	discovery := &stubDiscovery{claimed: 2, tip: 2000, pages: []DiscoveryPage{{
		Transactions: []DiscoveredTransaction{
			{TxID: testHash(3), Height: 950, Confirmed: true},
			{TxID: testHash(1), Height: 900, Confirmed: true},
		},
		Exhausted: true,
	}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		900: blockWith(900, deposit(900, 1, 700_000)),
		950: blockWith(950, spend(950, 3, 1, 700_000)),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	keys := effectKeys(batchOf(t, page))

	creation := testHash(1) + " out:0"
	if keys[creation] != walletAddress {
		t.Fatalf("effects %v carry no %q for this wallet; without the exact outpoint "+
			"the coin can never enter bitcoin_utxos", keys, creation)
	}
	consumption := testHash(3) + " in:" + testHash(1) + ":0"
	if keys[consumption] != walletAddress {
		t.Fatalf("effects %v carry no %q; a pre-cutover spend that is not imported "+
			"leaves the wallet holding money the chain already took", keys, consumption)
	}
}

// Esplora is newest-first and last_seen_txid means "start below this", so resume from the oldest row.
func TestTheWalkDescendsPastEveryPage(t *testing.T) {
	discovery := &stubDiscovery{claimed: 3, tip: 2000, pages: []DiscoveryPage{
		{Transactions: []DiscoveredTransaction{
			{TxID: testHash(5), Height: 900, Confirmed: true},
			{TxID: testHash(4), Height: 800, Confirmed: true},
		}},
		{Transactions: []DiscoveredTransaction{
			{TxID: testHash(1), Height: 700, Confirmed: true},
		}, Exhausted: true},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		700: blockWith(700, deposit(700, 1, 100_000)),
		800: blockWith(800, deposit(800, 4, 200_000)),
		900: blockWith(900, deposit(900, 5, 300_000)),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	first, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if first.Done {
		t.Fatal("a full page terminated the walk")
	}
	second, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, first.OpaqueCursor))
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if !second.Done {
		t.Fatal("a short page did not terminate the walk")
	}
	if len(discovery.calls) != 2 {
		t.Fatalf("discovery calls = %#v, want one per delivery", discovery.calls)
	}
	if discovery.calls[0].lastSeen != "" {
		t.Fatalf("the first call resumed below %q, want the head of the index",
			discovery.calls[0].lastSeen)
	}
	if discovery.calls[1].lastSeen != testHash(4) {
		t.Fatalf("the second call resumed below %q, want the OLDEST row of page one (%s); "+
			"resuming below the newest asks for the same page forever",
			discovery.calls[1].lastSeen, testHash(4))
	}
	if discovery.counts != 1 {
		t.Fatalf("asked the index for its row count %d times, want once per job",
			discovery.counts)
	}
}

func TestAnIndexThatDoesNotDescendIsRefused(t *testing.T) {
	repeated := DiscoveryPage{Transactions: []DiscoveredTransaction{
		{TxID: testHash(4), Height: 800, Confirmed: true},
	}}
	discovery := &stubDiscovery{claimed: 1, tip: 2000, pages: []DiscoveryPage{repeated}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		800: blockWith(800, deposit(800, 4, 200_000)),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	cursor, err := json.Marshal(cursor{Version: cursorVersion, LastSeen: testHash(4)})
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	_, err = adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, cursor))
	assertPermanent(t, err, "history_bitcoin_cursor_stalled")
}

// A short page is only the provider's claim; ending below its own chain_stats.tx_count contradicts it.
func TestAShortWalkAgainstTheIndexOwnCountIsRefused(t *testing.T) {
	discovery := &stubDiscovery{claimed: 9, tip: 2000, pages: []DiscoveryPage{{
		Transactions: []DiscoveredTransaction{
			{TxID: testHash(1), Height: 900, Confirmed: true},
		},
		Exhausted: true,
	}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		900: blockWith(900, deposit(900, 1, 700_000)),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	assertPermanent(t, err, "history_bitcoin_incomplete_enumeration")
	if !strings.Contains(err.Error(), "9") {
		t.Fatalf("failure %v does not name the count the index claimed", err)
	}
}

func TestAWalkThatMeetsTheIndexOwnCountCompletes(t *testing.T) {
	discovery := &stubDiscovery{claimed: 2, tip: 2000, pages: []DiscoveryPage{{
		Transactions: []DiscoveredTransaction{
			{TxID: testHash(2), Height: 1500, Confirmed: true},
			{TxID: testHash(1), Height: 900, Confirmed: true},
		},
		Exhausted: true,
	}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		900: blockWith(900, deposit(900, 1, 700_000)),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !page.Done {
		t.Fatal("the walk did not terminate on a proven-complete short page")
	}
	if string(page.OpaqueCursor) != `{}` {
		t.Fatalf("terminal cursor = %s, want the previous one unchanged", page.OpaqueCursor)
	}
}

// Retryable, not permanent: an index behind the node catches up.
func TestAnIndexBehindTheFrozenBoundaryIsRefused(t *testing.T) {
	discovery := &stubDiscovery{claimed: 1, tip: 950, pages: []DiscoveryPage{{
		Transactions: []DiscoveredTransaction{
			{TxID: testHash(1), Height: 900, Confirmed: true},
		},
		Exhausted: true,
	}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		900: blockWith(900, deposit(900, 1, 700_000)),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) {
		t.Fatalf("error %v is not a classified failure", err)
	}
	if safe.Code != "history_bitcoin_index_behind_boundary" || !safe.Retryable {
		t.Fatalf("failure = %s (retryable %t), want history_bitcoin_index_behind_boundary, retryable",
			safe.Code, safe.Retryable)
	}
}

func TestAnUnconfirmedRowIsRefused(t *testing.T) {
	discovery := &stubDiscovery{claimed: 1, tip: 2000, pages: []DiscoveryPage{{
		Transactions: []DiscoveredTransaction{
			{TxID: testHash(1), Height: 0, Confirmed: false},
		},
		Exhausted: true,
	}}}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{})

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	assertPermanent(t, err, "history_bitcoin_unconfirmed_history")
}

// Discovery names a block; the node supplies it, so a block the node cannot serve fails.
func TestTheIndexNeverSuppliesTheContents(t *testing.T) {
	discovery := &stubDiscovery{claimed: 1, tip: 2000, pages: []DiscoveryPage{{
		Transactions: []DiscoveredTransaction{
			{TxID: testHash(1), Height: 900, Confirmed: true},
		},
		Exhausted: true,
	}}}
	// The node holds no block at 900.
	adapter, blockchainID := newTestAdapter(t, discovery,
		&stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{}})

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err == nil {
		t.Fatal("a block the node could not serve was imported anyway")
	}
	if _, ok := errors.AsType[*historybackfill.SafeError](err); !ok {
		t.Fatalf("error %v is not a classified failure", err)
	}
}

func TestOnlyThisWalletsTransactionsAreImported(t *testing.T) {
	stranger := chainbitcoin.Observation{
		TxID: testHash(7), TransactionIndex: 2,
		BlockHash: testHash(144), BlockNumber: 900,
		BlockTime: time.Unix(1700000000, 0).UTC(),
		Inputs: []chainbitcoin.Input{{
			PrevTxID: testHash(60), PrevVout: 0,
			Address: foreignAddress, ValueSat: 900_000,
		}},
		Outputs: []chainbitcoin.Output{{Index: 0, Address: foreignAddress, ValueSat: 800_000}},
	}
	discovery := &stubDiscovery{claimed: 1, tip: 2000, pages: []DiscoveryPage{{
		Transactions: []DiscoveredTransaction{
			{TxID: testHash(1), Height: 900, Confirmed: true},
		},
		Exhausted: true,
	}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		900: blockWith(900, deposit(900, 1, 700_000), stranger),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	batch := batchOf(t, page)
	if len(batch.Transactions) != 1 {
		t.Fatalf("imported %d transactions, want only this wallet's", len(batch.Transactions))
	}
	if batch.Transactions[0].TxHash != testHash(1) {
		t.Fatalf("imported %s, want this wallet's deposit", batch.Transactions[0].TxHash)
	}
}

func TestABoundaryFromAnotherStreamIsRefused(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t, &stubDiscovery{}, &stubBlocks{})
	job := testJob(t, blockchainID, 1000, nil)
	raw, err := json.Marshal(map[string]any{
		"position": 1000, "block_hash": testHash(9),
		"checkpoint_id": uuid.New().String(), "checkpoint_version": 1,
		"checkpoint_stream": "live:evm:canonical:v1",
	})
	if err != nil {
		t.Fatalf("encode boundary: %v", err)
	}
	job.FrozenUpperBoundary = historybackfill.Boundary(raw)

	_, err = adapter.FetchPage(context.Background(), job)
	assertPermanent(t, err, "history_bitcoin_boundary_invalid")
}

func TestAnotherAdaptersJobIsRefused(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t, &stubDiscovery{}, &stubBlocks{})
	job := testJob(t, blockchainID, 1000, nil)
	job.Stream = "evm_txlist"

	_, err := adapter.FetchPage(context.Background(), job)
	assertPermanent(t, err, "history_bitcoin_stream_mismatch")
}

func assertPermanent(t *testing.T, err error, code string) {
	t.Helper()
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) {
		t.Fatalf("error %v is not a classified failure", err)
	}
	if safe.Code != code {
		t.Fatalf("failure code = %q, want %q (%v)", safe.Code, code, err)
	}
	if safe.Retryable {
		t.Fatalf("failure %q is retryable; a provider contradiction does not fix itself "+
			"and retrying hides it until the attempt budget is gone", code)
	}
}

// An index of another network, such as a public mainnet one, answers a signet address with an empty history.
func TestTheAddressIndexMustBeOnThisDeploymentsNetwork(t *testing.T) {
	tests := []struct {
		name      string
		arrange   func(*stubDiscovery)
		code      string
		retryable bool
	}{
		{
			name: "another network's index",
			arrange: func(d *stubDiscovery) {
				// Another network's block at the boundary height.
				d.indexHash, d.indexHashSet = testHash(7), true
			},
			code: "history_bitcoin_index_network_mismatch",
		},
		{
			name: "index proves nothing",
			arrange: func(d *stubDiscovery) {
				d.indexHash, d.indexHashSet = "   ", true
			},
			code: "history_bitcoin_index_network_unproven",
		},
		{
			name: "index cannot be reached",
			arrange: func(d *stubDiscovery) {
				d.indexHashErr = esplora.ErrRateLimited
			},
			code: "history_bitcoin_provider_unavailable", retryable: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			discovery := &stubDiscovery{claimed: 0, tip: 2000, pages: []DiscoveryPage{{Exhausted: true}}}
			test.arrange(discovery)
			blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{}}
			adapter, blockchainID := newTestAdapter(t, discovery, blocks)

			page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
			if err == nil {
				t.Fatalf("a wallet was synchronized against an unproven index: %+v", page)
			}
			var safe *historybackfill.SafeError
			if !errors.As(err, &safe) {
				t.Fatalf("error %T %v is not a SafeError", err, err)
			}
			if safe.Code != test.code || safe.Retryable != test.retryable {
				t.Fatalf("failure = %+v, want %s retryable=%v", safe, test.code, test.retryable)
			}
			if page.Done || page.Payload != nil || page.OpaqueCursor != nil {
				t.Fatalf("a refused page carried state: %+v", page)
			}
			if discovery.counts != 0 || len(discovery.calls) != 0 {
				t.Fatalf("the walk ran against an unproven index: counts=%d walks=%d",
					discovery.counts, len(discovery.calls))
			}
		})
	}
}

func TestTheIndexIdentityIsProvedOncePerJob(t *testing.T) {
	discovery := &stubDiscovery{claimed: 2, tip: 2000, pages: []DiscoveryPage{
		{Transactions: []DiscoveredTransaction{{TxID: testHash(1), Height: 900, Confirmed: true}}},
		{Transactions: []DiscoveredTransaction{{TxID: testHash(2), Height: 800, Confirmed: true}}, Exhausted: true},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		800: blockWith(800, deposit(800, 2, 500_000)),
		900: blockWith(900, deposit(900, 1, 700_000)),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	job := testJob(t, blockchainID, 1000, nil)
	first, err := adapter.FetchPage(context.Background(), job)
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	job.OpaqueCursor = first.OpaqueCursor
	if _, err := adapter.FetchPage(context.Background(), job); err != nil {
		t.Fatalf("second page: %v", err)
	}
	if discovery.identities != 1 {
		t.Fatalf("index identity proved %d times, want once per job", discovery.identities)
	}
}

// Completeness is a count, so a row re-served by an overlapping page must not be counted twice.
func TestADuplicatedRowCannotSatisfyTheIndexOwnCount(t *testing.T) {
	discovery := &stubDiscovery{claimed: 3, tip: 2000, pages: []DiscoveryPage{
		{
			Transactions: []DiscoveredTransaction{
				{TxID: testHash(3), Height: 1500, Confirmed: true},
				{TxID: testHash(2), Height: 900, Confirmed: true},
			},
		},
		{
			// Re-serves the row the cursor starts below, then ends: two unique transactions, three rows.
			Transactions: []DiscoveredTransaction{
				{TxID: testHash(2), Height: 900, Confirmed: true},
			},
			Exhausted: true,
		},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		900: blockWith(900, deposit(900, 1, 700_000)),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	first, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch the first page: %v", err)
	}
	_, err = adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, first.OpaqueCursor))
	assertPermanent(t, err, "history_bitcoin_incomplete_enumeration")
	if !strings.Contains(err.Error(), "3") {
		t.Fatalf("failure %v does not name the count the index claimed", err)
	}
}

func TestAWalkThatAscendsIsRefused(t *testing.T) {
	discovery := &stubDiscovery{claimed: 4, tip: 2000, pages: []DiscoveryPage{
		{Transactions: []DiscoveredTransaction{
			{TxID: testHash(4), Height: 1500, Confirmed: true},
			{TxID: testHash(3), Height: 900, Confirmed: true},
		}},
		{Transactions: []DiscoveredTransaction{
			{TxID: testHash(2), Height: 1400, Confirmed: true},
		}, Exhausted: true},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		900: blockWith(900, deposit(900, 1, 700_000)),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks)

	first, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch the first page: %v", err)
	}
	_, err = adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, first.OpaqueCursor))
	assertPermanent(t, err, "history_bitcoin_walk_ascended")
}

func TestTheIndexNetworkIsProvedBeforeAnythingIsReadFromIt(t *testing.T) {
	discovery := &stubDiscovery{claimed: 0, tip: 2000, pages: []DiscoveryPage{{
		Exhausted: true,
	}}}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{})

	if _, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, nil)); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(discovery.order) == 0 || discovery.order[0] != "identity" {
		t.Fatalf("the index was asked %v; the network identity must be proved before "+
			"anything is read from it, or a wrong-network answer has already arrived",
			discovery.order)
	}
}

func TestAWrongNetworkIndexIsRefusedBeforeTheAddressIsRead(t *testing.T) {
	discovery := &stubDiscovery{
		claimed: 0, tip: 2000,
		// Another network's block at the same height.
		indexHash: testHash(0xbe), indexHashSet: true,
		pages: []DiscoveryPage{{Exhausted: true}},
	}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{})

	if _, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, nil)); err == nil {
		t.Fatal("an index on another network served a history walk")
	}
	for _, call := range discovery.order {
		if call == "transactions" || call == "count" {
			t.Fatalf("the index was asked %v after failing its identity check; the "+
				"answer to that question came from another network", discovery.order)
		}
	}
}
