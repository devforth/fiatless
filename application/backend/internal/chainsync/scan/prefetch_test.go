package scan

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/google/uuid"
)

// The prefetcher of a scanner that has no database: reading and decoding blocks needs none.
func newPrefetchFixture(t *testing.T, depth int) (*prefetcher, *Scanner[testObservation], *fakeSource) {
	t.Helper()
	inner := &fakeSource{
		blocks:      map[uint64]BlockEnvelope[testObservation]{},
		blockErrors: map[uint64]error{},
		headerCalls: map[uint64]int{},
		blockCalls:  map[uint64]int{},
	}
	for position := uint64(1); position <= 20; position++ {
		inner.setBlock(BlockEnvelope[testObservation]{
			Position: position, Hash: hashAt(position), ParentHash: hashAt(position - 1),
		})
	}
	decoder, err := newNativeTestDecoder(uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	scanner := &Scanner[testObservation]{source: inner, decoder: decoder, revision: 1}
	return newPrefetcher(scanner.decodeBlock, depth), scanner, inner
}

func hashAt(position uint64) string { return "0x" + string(rune('a'+position%26)) }

func waitForCalls(t *testing.T, inner *fakeSource, positions ...uint64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		inner.mu.RLock()
		missing := false
		for _, position := range positions {
			if inner.blockCalls[position] == 0 {
				missing = true
			}
		}
		inner.mu.RUnlock()
		if !missing {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	inner.mu.RLock()
	defer inner.mu.RUnlock()
	t.Fatalf("prefetch never requested every one of %v; calls = %v", positions, inner.blockCalls)
}

func calls(inner *fakeSource, position uint64) int {
	inner.mu.RLock()
	defer inner.mu.RUnlock()
	return inner.blockCalls[position]
}

func TestAServedBlockPutsTheNextOnesInFlight(t *testing.T) {
	prefetch, _, inner := newPrefetchFixture(t, 3)
	if _, err := prefetch.get(context.Background(), 5, 1); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, inner, 6, 7, 8)
	if got := calls(inner, 9); got != 0 {
		t.Fatalf("position 9 was requested %d times beyond the depth of 3", got)
	}
	for position := uint64(6); position <= 8; position++ {
		block, err := prefetch.get(context.Background(), position, 1)
		if err != nil || block.header.Position != position {
			t.Fatalf("get(%d) = %+v, %v", position, block, err)
		}
		if got := calls(inner, position); got != 1 {
			t.Fatalf("position %d was requested %d times, want the one prefetch", position, got)
		}
	}
}

func TestARequestBehindTheCursorDropsWhatWasPrefetched(t *testing.T) {
	prefetch, _, inner := newPrefetchFixture(t, 3)
	if _, err := prefetch.get(context.Background(), 5, 1); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, inner, 6, 7, 8)
	// The scanner asks for an earlier position first: the only way the prefetch learns of a rewind.
	inner.setBlock(BlockEnvelope[testObservation]{Position: 6, Hash: "0xreorged", ParentHash: hashAt(5)})
	if _, err := prefetch.get(context.Background(), 4, 1); err != nil {
		t.Fatal(err)
	}
	block, err := prefetch.get(context.Background(), 6, 1)
	if err != nil {
		t.Fatal(err)
	}
	if block.header.Hash != "0xreorged" {
		t.Fatalf("get(6) after a rewind served the prefetched %q, want the node's current %q", block.header.Hash, "0xreorged")
	}
}

func TestAFailedPrefetchIsNeverServed(t *testing.T) {
	prefetch, _, inner := newPrefetchFixture(t, 2)
	boom := errors.New("node hiccup")
	inner.setBlockError(7, boom)
	if _, err := prefetch.get(context.Background(), 5, 1); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, inner, 6, 7)
	if _, err := prefetch.get(context.Background(), 6, 1); err != nil {
		t.Fatal(err)
	}
	inner.setBlock(BlockEnvelope[testObservation]{Position: 7, Hash: hashAt(7), ParentHash: hashAt(6)})
	block, err := prefetch.get(context.Background(), 7, 1)
	if err != nil || block.header.Position != 7 {
		t.Fatalf("get(7) after the node recovered = %+v, %v; a failed prefetch was served", block, err)
	}
	if got := calls(inner, 7); got != 2 {
		t.Fatalf("position 7 was requested %d times, want the failed prefetch and one fresh fetch", got)
	}
}

// The hung fetch ignores its context, as a stuck connection can: only dropping it frees the next step.
func TestAHungPrefetchDoesNotHoldTheLine(t *testing.T) {
	prefetch, _, inner := newPrefetchFixture(t, 2)
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	hung := make(chan context.Context, 1)
	inner.blockHook = func(ctx context.Context, position uint64) error {
		if position != 7 || !httpclient.IsBackground(ctx) {
			return nil
		}
		hung <- ctx
		<-stuck
		return errors.New("connection reset")
	}
	if _, err := prefetch.get(context.Background(), 6, 1); err != nil {
		t.Fatal(err)
	}
	fetch := <-hung
	step, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := prefetch.get(step, 7, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a step that waited out its budget on a hung prefetch = %v", err)
	}
	if fetch.Err() == nil {
		t.Fatal("the abandoned prefetch was left running")
	}
	next, cancelNext := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelNext()
	block, err := prefetch.get(next, 7, 1)
	if err != nil || block.header.Position != 7 {
		t.Fatalf("the next step waited on the abandoned prefetch instead of fetching: %+v, %v", block, err)
	}
}

func TestNothingPastTheObservedHeadIsRequested(t *testing.T) {
	prefetch, _, inner := newPrefetchFixture(t, 4)
	prefetch.setHead(6)
	if _, err := prefetch.get(context.Background(), 5, 1); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, inner, 6)
	time.Sleep(20 * time.Millisecond)
	for position := uint64(7); position <= 9; position++ {
		if got := calls(inner, position); got != 0 {
			t.Fatalf("position %d past the observed head 6 was requested", position)
		}
	}
}

func TestADepthOfZeroReadsOnlyTheAskedBlock(t *testing.T) {
	_, scanner, inner := newPrefetchFixture(t, 0)
	if _, err := scanner.readBlock(context.Background(), 5, Heads{Observed: Head{Position: 20}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	for position := uint64(6); position <= 8; position++ {
		if got := calls(inner, position); got != 0 {
			t.Fatalf("depth 0 requested position %d", position)
		}
	}
}

func TestPrefetchedBlocksAreRequestedAsBackgroundWork(t *testing.T) {
	prefetch, _, inner := newPrefetchFixture(t, 3)
	if _, err := prefetch.get(context.Background(), 5, 1); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, inner, 6, 7, 8)
	if inner.wasBackground(5) {
		t.Fatal("the scanner's own request was marked as background work")
	}
	for position := uint64(6); position <= 8; position++ {
		if !inner.wasBackground(position) {
			t.Fatalf("the prefetch of %d was not marked as background work", position)
		}
	}
}

// A prefetch holds decoded transactions, never observations, and a block past its budget is left to the
// step that needs it: depth times any block would otherwise sit in memory.
func TestABlockPastThePrefetchBudgetIsReadByItsOwnStep(t *testing.T) {
	prefetch, _, inner := newPrefetchFixture(t, 2)
	// Each transfer weighs four: itself, its two balance effects and its fee.
	heavy := BlockEnvelope[testObservation]{Position: 7, Hash: hashAt(7), ParentHash: hashAt(6)}
	to := testAddress(2)
	for index := 0; index <= prefetchBudget/4; index++ {
		heavy.Observations = append(heavy.Observations, testObservation{
			TxHash: fmt.Sprintf("0x%064x", index), BlockHash: heavy.Hash, BlockNumber: 7,
			TransactionIndex: uint64(index), From: testAddress(1), To: &to, ValueAtomic: "1", FeeAtomic: "1",
			Succeeded: true,
		})
	}
	inner.setBlock(heavy)
	if _, err := prefetch.get(context.Background(), 5, 1); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, inner, 6, 7)
	pending := func(position uint64) *prefetchResult {
		prefetch.mu.Lock()
		defer prefetch.mu.Unlock()
		return prefetch.inFlight[position]
	}
	<-pending(7).done
	if result := pending(7); !errors.Is(result.err, errOverPrefetchBudget) || len(result.block.transactions) != 0 {
		t.Fatalf("the prefetch of a block past its budget kept %d transactions, err %v",
			len(result.block.transactions), result.err)
	}
	if _, err := prefetch.get(context.Background(), 6, 1); err != nil {
		t.Fatal(err)
	}
	block, err := prefetch.get(context.Background(), 7, 1)
	if err != nil || len(block.transactions) != len(heavy.Observations) {
		t.Fatalf("the step itself read %d of the block's %d transactions, err %v",
			len(block.transactions), len(heavy.Observations), err)
	}
	if got := calls(inner, 7); got != 2 {
		t.Fatalf("position 7 was requested %d times, want the abandoned prefetch and the step's own read", got)
	}
}

// Prefetched reads share prefetchBytes evenly, counted as answers arrive (a client counts them so); a block whose
// answers pass its share is read by its own step, so depth answers at a client's ceiling never sit together.
func TestPrefetchedReadsHoldNoMoreThanTheirShareOfBytes(t *testing.T) {
	const depth = 8
	prefetch, _, inner := newPrefetchFixture(t, depth)
	share := int64(prefetchBytes / depth)
	answers := map[uint64]int64{6: share}
	for position := uint64(7); position <= 13; position++ {
		answers[position] = share + 1
	}
	var mu sync.Mutex
	var held, peak int64
	requested := map[uint64]int{}
	inner.blockHook = func(ctx context.Context, position uint64) error {
		size := answers[position]
		mu.Lock()
		requested[position]++
		mu.Unlock()
		if budget := httpclient.ReadBudgetOf(ctx); budget != nil {
			if err := budget.Take(size); err != nil {
				return err
			}
		}
		mu.Lock()
		held += size
		peak = max(peak, held)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		held -= size
		mu.Unlock()
		return nil
	}
	if _, err := prefetch.get(context.Background(), 5, 1); err != nil {
		t.Fatal(err)
	}
	prefetch.mu.Lock()
	pending := make([]*prefetchResult, 0, depth)
	for position := uint64(6); position <= 13; position++ {
		pending = append(pending, prefetch.inFlight[position])
	}
	prefetch.mu.Unlock()
	for _, result := range pending {
		<-result.done
	}
	for position := uint64(6); position <= 13; position++ {
		if block, err := prefetch.get(context.Background(), position, 1); err != nil || block.header.Position != position {
			t.Fatalf("get(%d) = %+v, %v", position, block, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if peak > prefetchBytes {
		t.Fatalf("prefetched reads held %d bytes at once, past the %d all of them may hold", peak, prefetchBytes)
	}
	if requested[6] != 1 {
		t.Fatalf("a block of exactly its share was requested %d times, want it prefetched once", requested[6])
	}
	for position := uint64(7); position <= 13; position++ {
		if requested[position] != 2 {
			t.Fatalf("a block past its share was requested %d times, want the refused prefetch and its own step",
				requested[position])
		}
	}
}

// Adoption swaps the decoder between steps: what was decoded before it is decoded again.
func TestABlockDecodedBeforeAnAdoptionIsReadAgain(t *testing.T) {
	prefetch, scanner, inner := newPrefetchFixture(t, 2)
	if _, err := prefetch.get(context.Background(), 5, 1); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, inner, 6)
	scanner.mu.Lock()
	scanner.revision = 2
	scanner.mu.Unlock()
	block, err := prefetch.get(context.Background(), 6, 2)
	if err != nil || block.header.Position != 6 || block.revision != 2 {
		t.Fatalf("get(6) under revision 2 = %+v, %v", block, err)
	}
	if got := calls(inner, 6); got != 2 {
		t.Fatalf("position 6 was requested %d times, want the prefetch under revision 1 and a read under 2", got)
	}
}
