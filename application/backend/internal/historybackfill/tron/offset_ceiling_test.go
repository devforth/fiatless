package tron

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

type windowRow struct{ block, at int64 }

// Tronscan as measured on 2026-11-03: rows newest first, end_timestamp inclusive on block time, a count that
// ignores the window, and no offset past its 10,000-row ceiling (start 10000 answers nothing, past it 400).
type windowedIndex struct {
	rows []windowRow
	// The TRC-20 phase reports the sentinel instead of a count.
	token bool
	// Runs before each read: what Tronscan changes between two pages.
	before func(*windowedIndex, int64, int)
	asked  []string
}

func (w *windowedIndex) IndexedThrough(context.Context) (int64, error) { return 1 << 40, nil }

func (w *windowedIndex) BlocksForAddress(_ context.Context, _ string, end int64, offset, limit int) (DiscoveryPage, error) {
	return w.page(end, offset, limit)
}

func (w *windowedIndex) BlocksForToken(
	_ context.Context, _, _ string, end int64, offset, limit int,
) (DiscoveryPage, error) {
	return w.page(end, offset, limit)
}

func (w *windowedIndex) page(end int64, offset, limit int) (DiscoveryPage, error) {
	if w.before != nil {
		w.before(w, end, offset)
	}
	w.asked = append(w.asked, fmt.Sprintf("%d@%d", offset, end))
	if offset > tronscanCountCeiling {
		return DiscoveryPage{}, errors.New("HTTP 400: some parameters are invalid or out of range")
	}
	var window []windowRow
	for _, row := range w.rows {
		if end == 0 || row.at <= end {
			window = append(window, row)
		}
	}
	// At start 10000 Tronscan answers no transaction row and one TRC-20 row.
	take := limit
	if offset >= tronscanCountCeiling && !w.token {
		take = 0
	}
	if offset >= tronscanCountCeiling && w.token {
		take = 1
	}
	rows := window[min(offset, len(window)):min(offset+take, len(window))]
	total := int64(len(w.rows))
	if w.token {
		total = tronscanCountCeiling
	}
	return discoveryPage(rows, func(r windowRow) (int64, int64) { return r.block, r.at }, total, limit), nil
}

// count rows newest first, three to a block and the blocks three seconds apart, so pages split blocks.
func windowRows(count int, newest int64) []windowRow {
	rows := make([]windowRow, count)
	for i := range rows {
		block := newest - int64(i/3)
		rows[i] = windowRow{block: block, at: block * 3000}
	}
	return rows
}

func walkWindowed(t *testing.T, index *windowedIndex, job historybackfill.Job, adapter *Adapter) error {
	t.Helper()
	ctx := context.Background()
	for page := 0; page < 1000; page++ {
		result, err := adapter.FetchPage(ctx, job)
		if err != nil {
			return err
		}
		if result.Done {
			return nil
		}
		job.OpaqueCursor = result.OpaqueCursor
	}
	t.Fatalf("the walk never ended; asked %v", index.asked[max(0, len(index.asked)-5):])
	return nil
}

func requireEveryBlockRead(t *testing.T, rows []windowRow, blocks *stubBlocks) {
	t.Helper()
	for _, row := range rows {
		if !slices.Contains(blocks.requested, uint64(row.block)) {
			t.Fatalf("block %d, which Tronscan listed, was never read (%d blocks read)", row.block, len(blocks.requested))
		}
	}
}

// More rows than Tronscan's offset reaches: the walk goes on below the oldest block it read, and completes.
func TestATronWalkPastTronscansOffsetCeilingCompletes(t *testing.T) {
	for _, phase := range []string{phaseTRX, phaseTRC20} {
		t.Run(phase, func(t *testing.T) {
			index := &windowedIndex{rows: windowRows(25_123, 900_000), token: phase == phaseTRC20}
			blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
			var contracts []string
			if phase == phaseTRC20 {
				contracts = []string{usdtContract}
			}
			adapter, blockchainID := newPagedTestAdapter(t, index, blocks, contracts)
			start := `{"v":1,"phase":"` + phase + `","asset":0,"offset":0}`
			if err := walkWindowed(t, index, testJob(t, blockchainID, 1_000_000, []byte(start)), adapter); err != nil {
				t.Fatalf("a walk past Tronscan's ceiling ended %v; asked %v", err, index.asked[max(0, len(index.asked)-3):])
			}
			requireEveryBlockRead(t, index.rows, blocks)
			// Unbounded, every page ends at or before the ceiling, the last within one page of it.
			last := -1
			for _, asked := range index.asked {
				var offset int
				var end int64
				if _, err := fmt.Sscanf(asked, "%d@%d", &offset, &end); err == nil && end == 0 {
					if offset+50 > tronscanCountCeiling {
						t.Fatalf("asked offset %d unbounded, past Tronscan's ceiling", offset)
					}
					last = max(last, offset)
				}
			}
			if last < tronscanCountCeiling-100 || len(index.asked) == 0 || index.asked[0] != "0@0" {
				t.Fatalf("the unbounded walk stopped at offset %d (asked %d page(s)), want it to reach the ceiling",
					last, len(index.asked))
			}
		})
	}
}

// A cursor at Tronscan's ceiling would read the one row Tronscan answers there and end a TRC-20 walk complete: no
// walk writes one, so it is refused by name before anything is asked.
func TestACursorPastTheCeilingIsRefused(t *testing.T) {
	index := &windowedIndex{rows: windowRows(12_001, 900_000), token: true}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	adapter, blockchainID := newPagedTestAdapter(t, index, blocks, []string{usdtContract})
	start := []byte(`{"v":1,"phase":"trc20","asset":0,"offset":10000}`)
	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1_000_000, start))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_tron_cursor_invalid" || safe.Retryable || page.Done {
		t.Fatalf("a cursor past the ceiling: page %+v err %v, want a permanent history_tron_cursor_invalid", page, err)
	}
	if len(index.asked) != 0 {
		t.Fatalf("a refused cursor asked Tronscan %v", index.asked)
	}
}

// Rows that arrive after the first window opened sit above every window and do not count against the walk.
func TestAWindowedWalkMeetsTheCountTakenWhenItsFirstWindowOpened(t *testing.T) {
	index := &windowedIndex{rows: windowRows(12_001, 900_000)}
	index.before = func(w *windowedIndex, end int64, offset int) {
		if end > 0 && offset == 0 {
			w.rows = append([]windowRow{{block: 1_100_000, at: 1_100_000 * 3000}}, w.rows...)
		}
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	adapter, blockchainID := newPagedTestAdapter(t, index, blocks, nil)
	if err := walkWindowed(t, index, testJob(t, blockchainID, 1_000_000, nil), adapter); err != nil {
		t.Fatalf("a walk whose wallet kept moving was refused: %v", err)
	}
	requireEveryBlockRead(t, windowRows(12_001, 900_000), blocks)
}

// A window Tronscan cut short is caught by the count: the windows must add up to it.
func TestAWindowTronscanCutShortIsIncomplete(t *testing.T) {
	index := &windowedIndex{rows: windowRows(12_001, 900_000)}
	index.before = func(w *windowedIndex, end int64, offset int) {
		if end > 0 && offset == 0 && len(w.rows) == 12_001 {
			w.rows = slices.Delete(w.rows, 11_000, 11_001)
		}
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	adapter, blockchainID := newPagedTestAdapter(t, index, blocks, nil)
	err := walkWindowed(t, index, testJob(t, blockchainID, 1_000_000, nil), adapter)
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_tron_coverage_incomplete" || safe.Retryable ||
		!strings.Contains(err.Error(), "reports 12001 row(s)") || !strings.Contains(err.Error(), "history-resume") {
		t.Fatalf("a window missing a row ended %v, want a permanent coverage refusal naming the count and the next step", err)
	}
}

// A row Tronscan drops above a page's edge between two reads moves every older row up by one: the next page must
// still offer the row that crossed the edge, whose count no longer contradicts the walk (W5 U1).
func TestARowTronscanDropsMidWalkHidesNoOlderRow(t *testing.T) {
	for _, phase := range []string{phaseTRX, phaseTRC20} {
		for dropped := 1; dropped <= 2; dropped++ {
			t.Run(fmt.Sprintf("%s, %d dropped", phase, dropped), func(t *testing.T) {
				rows := []windowRow{{1300, 3900}, {1200, 3600}, {1100, 3300}, {900, 2700}, {800, 2400}}
				index := &windowedIndex{rows: rows, token: phase == phaseTRC20}
				index.before = func(w *windowedIndex, _ int64, offset int) {
					if offset > 0 && len(w.rows) == len(rows) {
						w.rows = w.rows[dropped:]
					}
				}
				blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
				var contracts []string
				if phase == phaseTRC20 {
					contracts = []string{usdtContract}
				}
				adapter, blockchainID := newTestAdapter(t, index, blocks, contracts)
				adapter.config.PageSize = 3
				start := `{"v":1,"phase":"` + phase + `","asset":0,"offset":0}`
				if err := walkWindowed(t, index, testJob(t, blockchainID, 1000, []byte(start)), adapter); err != nil {
					t.Fatalf("the walk ended %v", err)
				}
				for _, below := range []uint64{900, 800} {
					if !slices.Contains(blocks.requested, below) {
						t.Fatalf("block %d, below the boundary, was never read after Tronscan dropped %d newer "+
							"row(s) mid-walk; asked %v, read %v", below, dropped, index.asked, blocks.requested)
					}
				}
			})
		}
	}
}

// With no block time to go on from, the walk cannot pass the ceiling: refused, naming the next step.
func TestAWalkAtTheCeilingWithNoBlockTimeIsIncomplete(t *testing.T) {
	sentinel := int64(tronscanCountCeiling)
	discovery := &stubDiscovery{
		trx:        map[int][]int64{},
		token:      map[string]map[int][]int64{usdtContract: {9950: tokenRows(5000, 50)}},
		tokenTotal: &sentinel,
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	adapter, blockchainID := newPagedTestAdapter(t, discovery, blocks, []string{usdtContract})
	start := []byte(`{"v":1,"phase":"trc20","asset":0,"offset":9950}`)
	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, start))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_tron_coverage_incomplete" || safe.Retryable ||
		!strings.Contains(err.Error(), "count its funding in the console") {
		t.Fatalf("got page %+v err %v, want a permanent coverage refusal naming the next step", page, err)
	}
	if page.Done {
		t.Fatal("a token walk cut off at Tronscan's ceiling completed the wallet")
	}
}
