package tron

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/historybackfill"
)

const (
	walletAddress = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	otherAddress  = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
	thirdAddress  = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	usdtContract  = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
)

type stubDiscovery struct {
	trx      map[int][]int64
	token    map[string]map[int][]int64
	trxCalls int
	err      error
}

func (s *stubDiscovery) BlocksForAddress(
	_ context.Context, _ string, offset, limit int,
) ([]int64, bool, error) {
	s.trxCalls++
	if s.err != nil {
		return nil, true, s.err
	}
	rows := s.trx[offset]
	return rows, len(rows) < limit, nil
}

func (s *stubDiscovery) BlocksForToken(
	_ context.Context, _, contract string, offset, limit int,
) ([]int64, bool, error) {
	if s.err != nil {
		return nil, true, s.err
	}
	rows := s.token[contract][offset]
	return rows, len(rows) < limit, nil
}

// stubBlocks records which positions were actually read, which is how the
// boundary test proves nothing above H was even fetched.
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
		"block_hash":         "0x" + repeat("ab", 32),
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
	adapter, err := NewAdapter(blockchainID, discovery, blocks, decoder,
		stubAssets{snapshot: AssetSnapshot{Revision: 1, Contracts: contracts}},
		Config{PageSize: 2})
	if err != nil {
		t.Fatalf("build the adapter: %v", err)
	}
	return adapter, blockchainID
}

// TestBlocksAboveTheBoundaryAreNeverRead is the property the whole bounded
// design rests on.
//
// Live scanning owns everything from H+1. If history imported a block above H
// the same transaction would be written by both lanes; the writer would dedupe
// the event, but the import would have read a block whose contents live
// scanning is still responsible for reconciling through reorgs. The boundary is
// applied on the block NUMBER, never through Tronscan's millisecond filter,
// because a timestamp range cannot express "at or below block H".
func TestBlocksAboveTheBoundaryAreNeverRead(t *testing.T) {
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900, 1200}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		900:  {Position: 900, Hash: "0x" + repeat("11", 32), BlockTime: time.Now().UTC()},
		1200: {Position: 1200, Hash: "0x" + repeat("22", 32), BlockTime: time.Now().UTC()},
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

// TestOnlyThisWalletsTransactionsAreImported. A Tron block carries everyone's
// transactions, so without this filter a backfill for one deposit address would
// import the whole chain into the project's ledger.
func TestOnlyThisWalletsTransactionsAreImported(t *testing.T) {
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		900: {
			Position: 900, Hash: "0x" + repeat("11", 32), BlockTime: time.Now().UTC(),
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
	// And it really is the wallet's, not merely the first one in the block.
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

// TestTheCursorWalksTRXThenEveryToken. Nothing else advances the phase, so a
// cursor that stalled would leave token history unimported while the job
// reported success — the wallet would be marked synchronised having read only
// its TRX.
func TestTheCursorWalksTRXThenEveryToken(t *testing.T) {
	discovery := &stubDiscovery{trx: map[int][]int64{}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, []string{usdtContract})

	// TRX is exhausted immediately, so the cursor must move to the token phase
	// rather than terminating.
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

	// The token phase then exhausts and the walk terminates.
	final, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, page.OpaqueCursor))
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if !final.Done {
		t.Fatal("the walk did not terminate after its only token was exhausted")
	}
}

// TestAWalletWithNoTokensStillTerminates. An allowlist with no TRC-20 assets is
// an ordinary configuration, and a walk that could not terminate would retry
// until it exhausted its attempt budget and failed a healthy wallet.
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

// TestABoundaryFromAnotherChainIsRefused. A boundary frozen by a different
// scanner carries a position from a different height space; importing against
// it would apply an unrelated ceiling.
func TestABoundaryFromAnotherChainIsRefused(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t,
		&stubDiscovery{}, &stubBlocks{}, nil)
	job := testJob(t, blockchainID, 1000, nil)
	raw, err := json.Marshal(map[string]any{
		"position": 1000, "block_hash": "0x" + repeat("ab", 32),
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

// TestAnAllowlistDriftIsRefused. The job froze a revision; a snapshot from a
// different one describes assets this boundary was never computed against.
func TestAnAllowlistDriftIsRefused(t *testing.T) {
	blockchainID := uuid.New()
	decoder, err := chaintron.NewDecoder(
		chaintron.Asset{ChainAssetID: uuid.New(), Decimals: 6}, nil)
	if err != nil {
		t.Fatalf("decoder: %v", err)
	}
	adapter, err := NewAdapter(blockchainID, &stubDiscovery{}, &stubBlocks{}, decoder,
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

func transferObservation(from, to, valueSun string) chaintron.Observation {
	recipient := to
	return chaintron.Observation{
		TxHash:       "0x" + repeat("cd", 32),
		BlockHash:    "0x" + repeat("11", 32),
		BlockNumber:  900,
		ContractType: "TransferContract",
		From:         from, To: &recipient,
		ValueSun: valueSun, FeeSun: "1000", Succeeded: true,
	}
}

// TestAdvanceCursorFullPageAdvancesByPageSize pins the offset arithmetic to
// Tronscan's actual pagination contract: `start` is a ROW offset, so consuming
// a full page moves it by the page size. This was `Offset++`, which re-read 49
// of every 50 rows on each request.
func TestAdvanceCursorFullPageAdvancesByPageSize(t *testing.T) {
	next, done := advanceCursor(cursor{Phase: phaseTRX, Offset: 100}, 3, 50, false)
	if done {
		t.Fatal("a non-exhausted page must not finish the backfill")
	}
	if next.Offset != 150 {
		t.Fatalf("full page advanced offset 100 -> %d, want 150 (row offset moves by page size)", next.Offset)
	}
	if next.Phase != phaseTRX || next.AssetIndex != 0 {
		t.Fatalf("a full page must not change phase: got %+v", next)
	}

	// Exhaustion still rolls phases with a reset offset.
	next, done = advanceCursor(cursor{Phase: phaseTRX, Offset: 150}, 1, 50, true)
	if done || next.Phase != phaseTRC20 || next.AssetIndex != 0 || next.Offset != 0 {
		t.Fatalf("TRX exhaustion should enter TRC20 at offset 0: got %+v done=%v", next, done)
	}
	next, done = advanceCursor(cursor{Phase: phaseTRC20, AssetIndex: 0, Offset: 150}, 1, 50, true)
	if !done {
		t.Fatalf("exhausting the last contract should finish: got %+v", next)
	}
}
