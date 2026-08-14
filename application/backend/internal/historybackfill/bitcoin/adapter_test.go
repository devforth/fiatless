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

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
	"fiatless/pkg/services/esplora"
)

// Real signet addresses. They must be real: the UTXO lane downstream derives a
// coin's locking script by decoding the address, so a synthetic string would
// pass here and fail at the step this whole lane exists to feed.
const (
	walletAddress = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	// A real, checksum-valid signet address rather than a hand-typed one. It is
	// decoded for real downstream — the UTXO lane derives a coin's locking
	// script from it — so a mistyped literal here would fail at exactly the step
	// this lane exists to feed.
	foreignAddress = "tb1qqgpqyqszqgpqyqszqgpqyqszqgpqyqszltzre5"
	// treasuryAddress is wallet_meta.main_wallet in the database-backed tests.
	// It is a THIRD address and appears in no fixture block, so a coin in the
	// set is always this deposit wallet's rather than the treasury's.
	treasuryAddress = "tb1qqvpsxqcrqvpsxqcrqvpsxqcrqvpsxqcr7mrzn4"
)

// testHash mimics Esplora, which spells a transaction id as BARE lowercase hex.
// The canonical side stores it 0x-prefixed, and keeping the two spellings apart
// in the fixtures is the point: a cursor written in the wrong one is rejected by
// the index on the next request.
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
	// cancel fires as the walk fails, reproducing the production ordering: the
	// worker shuts down WHILE the call is in flight, so what comes back is a
	// truncated body rather than the cancellation itself.
	cancel func()
	// indexHash is what the address index says is at the boundary height. It
	// defaults to the same block the test boundary froze, which is the only
	// arrangement in which this index is usable at all.
	indexHash    string
	indexHashSet bool
	indexHashErr error
	identities   int
	// order records every provider call by name, in the order it arrived. What
	// the index is asked FIRST is a safety property, not a detail: a walk that
	// reads an address before proving which network the index serves has already
	// read it from the wrong one.
	order []string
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

// stubBlocks records which heights were actually read, which is how the boundary
// test proves nothing above H was even fetched.
type stubBlocks struct {
	blocks    map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]
	requested []uint64
	err       error
}

func (s *stubBlocks) Block(
	_ context.Context, position uint64,
) (scan.BlockEnvelope[chainbitcoin.Observation], error) {
	s.requested = append(s.requested, position)
	if s.err != nil {
		return scan.BlockEnvelope[chainbitcoin.Observation]{}, s.err
	}
	envelope, ok := s.blocks[position]
	if !ok {
		return scan.BlockEnvelope[chainbitcoin.Observation]{},
			fmt.Errorf("no block at %d", position)
	}
	return envelope, nil
}

// blockWith wraps observations in the envelope the node source produces.
func blockWith(
	position uint64, observations ...chainbitcoin.Observation,
) scan.BlockEnvelope[chainbitcoin.Observation] {
	return scan.BlockEnvelope[chainbitcoin.Observation]{
		Position: position, Hash: "0x" + testHash(byte(position)),
		ParentHash: "0x" + testHash(byte(position-1)),
		BlockTime:  time.Unix(1700000000, 0).UTC(),
		Observations: append(
			[]chainbitcoin.Observation{coinbase(position)}, observations...),
	}
}

// coinbase is index 0 of every block. The node source cross-checks the shape
// against the position, so a fixture block without one is not a block.
func coinbase(position uint64) chainbitcoin.Observation {
	return chainbitcoin.Observation{
		TxID: testHash(byte(200 + position%50)), TransactionIndex: 0,
		BlockHash: "0x" + testHash(byte(position)), BlockNumber: position,
		BlockTime: time.Unix(1700000000, 0).UTC(), IsCoinbase: true,
		Outputs: []chainbitcoin.Output{{Index: 0, Address: foreignAddress, ValueSat: 5_000_000_000}},
	}
}

// deposit pays the wallet from somebody else's coin.
func deposit(position uint64, seed byte, valueSat int64) chainbitcoin.Observation {
	return chainbitcoin.Observation{
		TxID: testHash(seed), TransactionIndex: 1,
		BlockHash: "0x" + testHash(byte(position)), BlockNumber: position,
		BlockTime: time.Unix(1700000000, 0).UTC(),
		Inputs: []chainbitcoin.Input{{
			PrevTxID: testHash(seed + 100), PrevVout: 0,
			Address: foreignAddress, ValueSat: valueSat + 1000,
		}},
		Outputs: []chainbitcoin.Output{{Index: 0, Address: walletAddress, ValueSat: valueSat}},
	}
}

// spend takes a coin the wallet holds. Its input effect is what makes the
// outpoint reachable as spent; a history import that kept only the deposit side
// would leave the wallet appearing to hold money the chain already took.
func spend(position uint64, seed, fundingSeed byte, valueSat int64) chainbitcoin.Observation {
	return chainbitcoin.Observation{
		TxID: testHash(seed), TransactionIndex: 1,
		BlockHash: "0x" + testHash(byte(position)), BlockNumber: position,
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
		"block_hash":         "0x" + testHash(9),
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

// effectKeys flattens a batch to the identities the UTXO lane materialises from:
// "out:<vout>" for a coin created and "in:<prevtxid>:<prevvout>" for one spent.
// A history import that produces movements instead of these is exactly the
// import this lane replaced.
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

// TestTheFrozenBoundaryIsTheOnlyCeilingImported is the property the bounded
// design rests on.
//
// Live scanning has owned everything from H+1 since the wallet was activated.
// The index is newest-first, so a wallet with post-activation traffic returns
// those rows FIRST — and the descent must consume them without importing them
// and without stopping, because stopping there imports nothing while reporting
// success.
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

// TestTheImportProducesOutpointsNotMovements is the whole reason Bitcoin's
// history lane had to be rewritten.
//
// A net movement figure cannot be spent. internal/bitcoinutxo materialises the
// spendable set from canonical effect KEYS — "out:<vout>" creates a coin and
// "in:<prevtxid>:<prevvout>" takes one — so an import that reduced a transaction
// to a signed delta would leave a pre-cutover wallet with a credited balance and
// an empty coin set, which no withdrawal and no consolidation can spend.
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

	creation := "0x" + testHash(1) + " out:0"
	if keys[creation] != walletAddress {
		t.Fatalf("effects %v carry no %q for this wallet; without the exact outpoint "+
			"the coin can never enter bitcoin_utxos", keys, creation)
	}
	// The SPEND side, and it is not optional. A wallet whose coins were spent
	// before the cutover must not appear to hold them, and this key is the only
	// thing that marks the outpoint spent.
	consumption := "0x" + testHash(3) + " in:0x" + testHash(1) + ":0"
	if keys[consumption] != walletAddress {
		t.Fatalf("effects %v carry no %q; a pre-cutover spend that is not imported "+
			"leaves the wallet holding money the chain already took", keys, consumption)
	}
}

// TestTheWalkDescendsPastEveryPage pins the resume point to the OLDEST row of a
// page.
//
// Esplora is newest-first and last_seen_txid means "start below this". Handing
// back the newest row instead asks for the same page forever: the job burns its
// whole attempt budget without importing a single older transaction, and every
// page it did fetch looks like progress.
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
	// The count is captured once and carried, not re-read on every delivery.
	if discovery.counts != 1 {
		t.Fatalf("asked the index for its row count %d times, want once per job",
			discovery.counts)
	}
}

// TestAnIndexThatDoesNotDescendIsRefused covers the other half of the same
// trap: a provider that answers a resumed request with the page it was told to
// start below.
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

// TestAShortWalkAgainstTheIndexOwnCountIsRefused is this lane's completeness
// proof, and it is the equivalent of holding rippled to its searched range and
// Tronscan to its row count.
//
// A short page is a PROVIDER'S CLAIM that an address has no older history. It is
// byte for byte the same answer a truncated, throttled or half-reindexed
// response gives. chain_stats.tx_count is the same provider's statement of how
// many confirmed transactions the address has, so a walk that ends before
// serving that many rows is a contradiction inside one provider's own answers —
// and marking the wallet 'completed' on it would silently drop the oldest, and
// usually largest, deposits.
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

// TestAWalkThatMeetsTheIndexOwnCountCompletes is the positive half. Without it
// the check above would pass on an adapter that refused every terminal page.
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
	// A terminal page repeats the cursor: the worker compares it to the previous
	// one and only a NONTERMINAL page is required to have moved.
	if string(page.OpaqueCursor) != `{}` {
		t.Fatalf("terminal cursor = %s, want the previous one unchanged", page.OpaqueCursor)
	}
}

// TestAnIndexBehindTheFrozenBoundaryIsRefused closes the other way an address
// index reports "no more history".
//
// History claims every transaction at or below H. An index that has itself only
// read to H-n cannot have served that range, and the way it says so is a short
// page — indistinguishable from an address with nothing older. Retryable, not
// permanent: an index behind the node catches up, and burning the job would need
// an operator to clear a state that fixes itself.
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

// TestAnUnconfirmedRowIsRefused holds the index to its own endpoint contract.
// /txs/chain excludes the mempool; importing an unconfirmed transaction that
// later vanishes would leave a credit with no chain behind it, and on this chain
// a coin in the spendable set with no transaction to back it.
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

// TestTheIndexNeverSuppliesTheContents proves the trust split. Discovery names a
// block; the node supplies it. A height the node cannot serve fails rather than
// being imported from whatever the index said about it.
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
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) {
		t.Fatalf("error %v is not a classified failure", err)
	}
}

// TestOnlyThisWalletsTransactionsAreImported is what stops a backfill for one
// deposit address from importing the whole chain. A Bitcoin block carries
// everyone's transactions, and the filter runs on DECODED effect addresses so it
// agrees with the live scanner's own notion of who a transaction touched.
func TestOnlyThisWalletsTransactionsAreImported(t *testing.T) {
	stranger := chainbitcoin.Observation{
		TxID: testHash(7), TransactionIndex: 2,
		BlockHash: "0x" + testHash(144), BlockNumber: 900,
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
	if batch.Transactions[0].TxHash != "0x"+testHash(1) {
		t.Fatalf("imported %s, want this wallet's deposit", batch.Transactions[0].TxHash)
	}
}

// TestABoundaryFromAnotherStreamIsRefused. A boundary frozen by another chain's
// scanner carries a position from a different height space entirely, and
// applying it here would filter Bitcoin blocks against an EVM block number.
func TestABoundaryFromAnotherStreamIsRefused(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t, &stubDiscovery{}, &stubBlocks{})
	job := testJob(t, blockchainID, 1000, nil)
	raw, err := json.Marshal(map[string]any{
		"position": 1000, "block_hash": "0x" + testHash(9),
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

// TestAnotherAdaptersJobIsRefused. The registry keys claims on
// (blockchain, provider, stream), and a job that reached the wrong adapter would
// be walked with the wrong pagination semantics against the wrong cursor.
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

// TestTheAddressIndexMustBeOnThisDeploymentsNetwork covers the R1 clause that
// names Signet explicitly.
//
// NewEsploraDiscovery("") falls back to the public MAINNET endpoint, so a signet
// deployment that never set BITCOIN_ESPLORA_URL asks mainnet about a signet
// address. Mainnet answers honestly: no such history. The walk is short, the
// confirmed count is zero, the completeness check passes, and the wallet is
// marked history_sync_status='completed' with every coin it holds invisible —
// no error, no retry, nothing to notice. Every other call this adapter makes
// gives the same answer on both networks; the block hash is the one that does
// not.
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
				// A real mainnet block hash at the same height as the signet
				// block this deployment's node froze.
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
			// Refused BEFORE the walk: a walk against the wrong index is what
			// produces the short page that marks the wallet complete.
			if discovery.counts != 0 || len(discovery.calls) != 0 {
				t.Fatalf("the walk ran against an unproven index: counts=%d walks=%d",
					discovery.counts, len(discovery.calls))
			}
		})
	}
}

// TestTheIndexIdentityIsProvedOncePerJob keeps the check off the per-page path:
// it is captured with the confirmed count, on the first page only.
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

// TestADuplicatedRowCannotSatisfyTheIndexOwnCount is R1's uniqueness half.
//
// The completeness proof is a COUNT: the walk is complete when it has been
// handed as many transactions as the index says the address has. A page that
// overlaps the one before it — a reorg between requests, a provider that
// resumes inclusively, a retried page — hands back rows already counted. If
// those are counted again the walk reaches the index's own total while having
// seen fewer transactions than the index claims, so the wallet is marked
// 'completed' with real history missing, and every later balance, sweep and
// withdrawal is computed from it. Nothing logs, because from the outside a
// wallet with three transactions and a wallet with two look identical.
func TestADuplicatedRowCannotSatisfyTheIndexOwnCount(t *testing.T) {
	discovery := &stubDiscovery{claimed: 3, tip: 2000, pages: []DiscoveryPage{
		{
			Transactions: []DiscoveredTransaction{
				{TxID: testHash(3), Height: 1500, Confirmed: true},
				{TxID: testHash(2), Height: 900, Confirmed: true},
			},
		},
		{
			// The provider re-serves the row the cursor was supposed to start
			// below, then ends. Two unique transactions, three rows.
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

// TestAWalkThatAscendsIsRefused closes the other overlap shape. A newest-first
// walk descends; a page that returns to a height already passed is the index
// re-serving an earlier window, and every row of it would be counted again at a
// height the deduplication set no longer holds.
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

// TestTheIndexNetworkIsProvedBeforeAnythingIsReadFromIt is R3's ordering rule.
//
// NewEsploraDiscovery("") falls back to the public MAINNET endpoint, so a signet
// deployment that forgets to set the URL asks mainnet about a signet address and
// is told — correctly — that the address has no history. The walk then completes,
// the wallet is marked history_sync_status='completed', and every coin it holds
// is invisible forever, with no error anywhere and a green status page.
//
// The identity probe is what closes that, and only if it comes FIRST. An index
// asked for an address's history before it has proved which network it serves
// has already answered from the wrong one; proving it afterwards would refuse
// the job while leaving the answer that was already read.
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

// TestAWrongNetworkIndexIsRefusedBeforeTheAddressIsRead is the same rule from
// the other side: when the identity does not match, the walk must stop without
// having asked the index anything about the address at all.
func TestAWrongNetworkIndexIsRefusedBeforeTheAddressIsRead(t *testing.T) {
	discovery := &stubDiscovery{
		claimed: 0, tip: 2000,
		// A real block hash, from another network's chain at the same height.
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
