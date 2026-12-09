package tron

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

const (
	walletAddress = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	// Not the burn address: it cannot sign, and the decoder refuses a zero sender.
	otherAddress = "TBADRMJNrGMqCN8EC9FN5kBTqjgyzaXmpH"
	thirdAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	usdtContract = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
)

type stubDiscovery struct {
	trx   map[int][]int64
	token map[string]map[int][]int64
	// trxTotal overrides the reported row count; nil reports every row the stub holds.
	trxTotal   *int64
	tokenTotal *int64
	trxCalls   int
	err        error
	// cancel fires as the call fails: shutdown mid-call returns a truncated body, not the cancellation.
	cancel func()
	// tip is Tronscan's indexed tip; nil reports an index past any boundary.
	tip      *int64
	tipReads int
}

func (s *stubDiscovery) IndexedThrough(context.Context) (int64, error) {
	s.tipReads++
	if s.tip == nil {
		return 1 << 40, nil
	}
	return *s.tip, nil
}

func (s *stubDiscovery) BlocksForAddress(
	_ context.Context, _ string, _ int64, offset, limit int,
) (DiscoveryPage, error) {
	s.trxCalls++
	if s.err != nil {
		if s.cancel != nil {
			s.cancel()
		}
		return DiscoveryPage{}, s.err
	}
	return stubPage(rowsFrom(s.trx, offset, limit), limit, reportedTotal(s.trx, s.trxTotal)), nil
}

// Pages are keyed by the row offset they start at; a read from any offset gets the rows from there on.
func rowsFrom(pages map[int][]int64, offset, limit int) []int64 {
	var rows []int64
	for position := offset; position < offset+limit; position++ {
		found := false
		for start, page := range pages {
			if position >= start && position < start+len(page) {
				rows, found = append(rows, page[position-start]), true
				break
			}
		}
		if !found {
			break
		}
	}
	return rows
}

func (s *stubDiscovery) BlocksForToken(
	_ context.Context, _, contract string, _ int64, offset, limit int,
) (DiscoveryPage, error) {
	if s.err != nil {
		return DiscoveryPage{}, s.err
	}
	pages := s.token[contract]
	return stubPage(rowsFrom(pages, offset, limit), limit, reportedTotal(pages, s.tokenTotal)), nil
}

// Copies the rows: the adapter filters the returned slice in place.
func stubPage(rows []int64, limit int, total int64) DiscoveryPage {
	return DiscoveryPage{
		Blocks: append([]int64(nil), rows...), Rows: len(rows),
		Total: total, Exhausted: len(rows) < limit,
	}
}

func reportedTotal(pages map[int][]int64, override *int64) int64 {
	if override != nil {
		return *override
	}
	var total int64
	for _, rows := range pages {
		total += int64(len(rows))
	}
	return total
}

type stubBlocks struct {
	blocks    map[uint64]scan.BlockEnvelope[chaintron.Observation]
	requested []uint64
	err       error
}

func (s *stubBlocks) Block(
	_ context.Context, position uint64,
) (scan.BlockEnvelope[chaintron.Observation], error) {
	s.requested = append(s.requested, position)
	if s.err != nil {
		return scan.BlockEnvelope[chaintron.Observation]{}, s.err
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
		"block_hash":         repeat("ab", 32),
		"checkpoint_id":      uuid.New().String(),
		"checkpoint_version": 1,
		"checkpoint_stream":  "live:tron:canonical:v1",
	})
	if err != nil {
		t.Fatalf("encode boundary: %v", err)
	}
	return historybackfill.Boundary(raw)
}

func repeat(unit string, times int) string {
	out := ""
	for i := 0; i < times; i++ {
		out += unit
	}
	return out
}

func testJob(t *testing.T, blockchainID uuid.UUID, position int64, cursor json.RawMessage) historybackfill.Job {
	t.Helper()
	if len(cursor) == 0 {
		cursor = json.RawMessage(`{}`)
	}
	return historybackfill.Job{
		ID: uuid.New(), BlockchainID: blockchainID, Address: walletAddress,
		Provider: ProviderTronscan, Stream: StreamHistory,
		FrozenUpperBoundary: boundaryJSON(t, position),
		OpaqueCursor:        cursor, AllowlistRevision: 1, MaxAttempts: 5,
	}
}

func newTestAdapter(
	t *testing.T, discovery Discovery, blocks BlockSource, contracts []string,
) (*Adapter, uuid.UUID) {
	t.Helper()
	blockchainID := uuid.New()
	decoder, err := chaintron.NewDecoder(
		chaintron.Asset{ChainAssetID: uuid.New(), Decimals: 6}, nil)
	if err != nil {
		t.Fatalf("build a decoder: %v", err)
	}
	adapter, err := NewAdapter(blockchainID, discovery, blocks, decoder, 1,
		stubAssets{snapshot: AssetSnapshot{Revision: 1, Contracts: contracts}},
		Config{PageSize: 2})
	if err != nil {
		t.Fatalf("build the adapter: %v", err)
	}
	return adapter, blockchainID
}

// The boundary is applied on block NUMBER: a millisecond range cannot express "at or below block H".
func TestBlocksAboveTheBoundaryAreNeverRead(t *testing.T) {
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900, 1200}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		900:  {Position: 900, Hash: repeat("11", 32), BlockTime: time.Now().UTC()},
		1200: {Position: 1200, Hash: repeat("22", 32), BlockTime: time.Now().UTC()},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	if _, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, nil)); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	for _, position := range blocks.requested {
		if position > 1000 {
			t.Fatalf("block %d above the frozen boundary 1000 was read", position)
		}
	}
	if len(blocks.requested) != 1 || blocks.requested[0] != 900 {
		t.Fatalf("read %v, want exactly block 900", blocks.requested)
	}
}

func TestOnlyThisWalletsTransactionsAreImported(t *testing.T) {
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		900: {
			Position: 900, Hash: repeat("11", 32), BlockTime: time.Now().UTC(),
			Observations: []chaintron.Observation{
				transferObservation(walletAddress, otherAddress, "5000000"),
				transferObservation(otherAddress, thirdAddress, "9000000"),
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
		t.Fatalf("imported %d transactions, want only this wallet's 1",
			len(batch.Transactions))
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

func TestTheCursorWalksTRXThenEveryToken(t *testing.T) {
	discovery := &stubDiscovery{trx: map[int][]int64{}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, []string{usdtContract})

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if page.Done {
		t.Fatal("the walk terminated before reaching the token phase; " +
			"TRC-20 history would never be imported")
	}
	var state cursor
	if err := json.Unmarshal(page.OpaqueCursor, &state); err != nil {
		t.Fatalf("decode cursor: %v", err)
	}
	if state.Phase != phaseTRC20 {
		t.Fatalf("cursor phase = %q, want %q", state.Phase, phaseTRC20)
	}

	final, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, page.OpaqueCursor))
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if !final.Done {
		t.Fatal("the walk did not terminate after its only token was exhausted")
	}
}

func TestAWalletWithNoTokensStillTerminates(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t,
		&stubDiscovery{trx: map[int][]int64{}},
		&stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !page.Done {
		t.Fatal("a wallet with no tokens and no TRX history did not terminate")
	}
}

func TestABoundaryFromAnotherChainIsRefused(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t,
		&stubDiscovery{}, &stubBlocks{}, nil)
	job := testJob(t, blockchainID, 1000, nil)
	raw, err := json.Marshal(map[string]any{
		"position": 1000, "block_hash": repeat("ab", 32),
		"checkpoint_id": uuid.New().String(), "checkpoint_version": 1,
		"checkpoint_stream": "live:evm:canonical:v1",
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

func TestAnAllowlistDriftIsRefused(t *testing.T) {
	blockchainID := uuid.New()
	decoder, err := chaintron.NewDecoder(
		chaintron.Asset{ChainAssetID: uuid.New(), Decimals: 6}, nil)
	if err != nil {
		t.Fatalf("decoder: %v", err)
	}
	adapter, err := NewAdapter(blockchainID, &stubDiscovery{}, &stubBlocks{}, decoder, 1,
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

// A capped start offset or a proxy also ends a walk with a short page; only Tronscan's total contradicts it.
func TestATruncatedTronscanWalkCannotCompleteAWallet(t *testing.T) {
	total := int64(500)
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900}}, trxTotal: &total}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{}, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_tron_coverage_incomplete" {
		t.Fatalf("got page %+v err %v, want a history_tron_coverage_incomplete refusal",
			page, err)
	}
	if page.Done {
		t.Fatal("a truncated Tronscan walk completed the wallet")
	}
	if safe.Retryable {
		t.Fatal("a truncation was scheduled for retry; the same endpoint truncates the " +
			"same way and the budget expires into a generic exhaustion code")
	}
	if !strings.Contains(safe.Error(), "500") {
		t.Fatalf("failure %q does not name the row count Tronscan itself reported",
			safe.Error())
	}
}

// Rows with no total prove nothing, and "nothing" must not read as "fine".
func TestASilentRowCountCannotCompleteAWallet(t *testing.T) {
	silent := int64(0)
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900}}, trxTotal: &silent}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{}, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_tron_coverage_unproven" {
		t.Fatalf("got page %+v err %v, want a history_tron_coverage_unproven refusal",
			page, err)
	}
	if page.Done {
		t.Fatal("a walk with no row count completed the wallet")
	}
}

// The walk's position is offset plus this page's rows, not this page alone nor the kept blocks.
func TestAMultiPageWalkIsMeasuredFromItsOffset(t *testing.T) {
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900, 901}, 2: {902}}}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{}, nil)

	first, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Done {
		t.Fatal("a full page ended the walk")
	}
	cursor := first.OpaqueCursor
	for page := 0; page < 4; page++ {
		next, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, cursor))
		if err != nil {
			t.Fatalf("a complete three-row walk was refused: %v", err)
		}
		if next.Done {
			return
		}
		cursor = next.OpaqueCursor
	}
	t.Fatal("the walk did not terminate after reading every row Tronscan reported")
}

func transferObservation(from, to, valueSun string) chaintron.Observation {
	recipient := to
	return chaintron.Observation{
		TxHash:       repeat("cd", 32),
		BlockHash:    repeat("11", 32),
		BlockNumber:  900,
		ContractType: "TransferContract",
		From:         from, To: &recipient,
		ValueSun: valueSun, FeeSun: "1000", Succeeded: true,
	}
}

// start is a ROW offset, so a full page moves it by the page size, less the rows it re-reads.
func TestAdvanceCursorFullPageAdvancesByPageSize(t *testing.T) {
	full := DiscoveryPage{Rows: 50}
	next, done, err := advanceCursor(cursor{Phase: phaseTRX, Offset: 100}, full, 3, 50)
	if done || err != nil {
		t.Fatalf("a non-exhausted page must not finish the backfill: done=%v err=%v", done, err)
	}
	if next.Offset != 145 {
		t.Fatalf("full page advanced offset 100 -> %d, want 145 (the page size less %d re-read rows)",
			next.Offset, pageOverlap)
	}
	if one, _, _ := advanceCursor(cursor{Phase: phaseTRX, Offset: 7}, DiscoveryPage{Rows: 1}, 0, 1); one.Offset != 8 {
		t.Fatalf("a one-row page advanced offset 7 -> %d, want 8: re-reading its only row would never advance", one.Offset)
	}
	if next.Phase != phaseTRX || next.AssetIndex != 0 {
		t.Fatalf("a full page must not change phase: got %+v", next)
	}

	short := DiscoveryPage{Rows: 3, Exhausted: true}
	next, done, _ = advanceCursor(cursor{Phase: phaseTRX, Offset: 150, End: 7, Base: 9, Count: 11}, short, 1, 50)
	if done || next != (cursor{Phase: phaseTRC20}) {
		t.Fatalf("TRX exhaustion should enter TRC20 at offset 0 with no window: got %+v done=%v", next, done)
	}
	next, done, _ = advanceCursor(cursor{Phase: phaseTRC20, AssetIndex: 0, Offset: 150}, short, 1, 50)
	if !done {
		t.Fatalf("exhausting the last contract should finish: got %+v", next)
	}
}
