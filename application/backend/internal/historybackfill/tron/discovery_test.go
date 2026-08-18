package tron

import (
	"context"
	"testing"

	"fiatless/pkg/services/tronscan"
)

// stubTronscan answers with exactly what the real client decodes out of the
// endpoint envelope: a row slice and the `total` the endpoint reported.
type stubTronscan struct {
	trx   tronscan.TransactionPage
	trc20 tronscan.TRC20Page
}

func (s *stubTronscan) ListTransactions(
	context.Context, string, int64, int64, int, int,
) (tronscan.TransactionPage, error) {
	return s.trx, nil
}

func (s *stubTronscan) ListTRC20Transfers(
	context.Context, string, string, int64, int64, int, int,
) (tronscan.TRC20Page, error) {
	return s.trc20, nil
}

// TestDiscoveryReportsRowsAndTotalUnjudged pins the mapping that
// verifyWalkCoverage is entirely built on, and that the adapter's own stub
// cannot exercise.
//
// Rows and Total are the only evidence the Tron completeness check has, and
// this is the sole place they are produced from a live response. Two mistakes
// here are indistinguishable from a working lane at the adapter's level:
//
//   - Total taken from the row slice instead of the envelope makes
//     `consumed >= total` true on every page, so verifyWalkCoverage silently
//     becomes a no-op and a truncated Tronscan walk completes the wallet again —
//     the exact defect the check was added to close, restored without a failing
//     adapter test anywhere.
//   - Rows counted off the FILTERED block slice understates how far the offset
//     walk reached, so a wallet holding one row with no block number is refused
//     forever with history_tron_coverage_incomplete.
//
// The fixture therefore makes the three counts mutually distinct: 3 rows, of
// which 2 carry a block, out of a reported total of 9.
func TestDiscoveryReportsRowsAndTotalUnjudged(t *testing.T) {
	client := &stubTronscan{
		trx: tronscan.TransactionPage{Total: 9, Rows: []tronscan.TransactionRow{
			{Block: 11}, {Block: 0}, {Block: 12},
		}},
		trc20: tronscan.TRC20Page{Total: 9, Transfers: []tronscan.TRC20Transfer{
			{Block: 21}, {Block: 0}, {Block: 22},
		}},
	}
	discovery, err := NewTronscanDiscovery(client)
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}

	for _, walk := range []struct {
		name   string
		blocks []int64
		call   func() (DiscoveryPage, error)
	}{
		{name: "trx", blocks: []int64{11, 12}, call: func() (DiscoveryPage, error) {
			return discovery.BlocksForAddress(context.Background(), "TAddr", 0, 5)
		}},
		{name: "trc20", blocks: []int64{21, 22}, call: func() (DiscoveryPage, error) {
			return discovery.BlocksForToken(context.Background(), "TAddr", "TContract", 0, 5)
		}},
	} {
		t.Run(walk.name, func(t *testing.T) {
			page, err := walk.call()
			if err != nil {
				t.Fatalf("discover: %v", err)
			}
			if page.Total != 9 {
				t.Fatalf("Total = %d, want the endpoint's reported 9; a total derived "+
					"from the returned rows can never contradict them, which makes "+
					"verifyWalkCoverage a no-op and re-opens the truncated-walk hole",
					page.Total)
			}
			if page.Rows != 3 {
				t.Fatalf("Rows = %d, want 3 — every row the endpoint returned, including "+
					"the one carrying no block number, because Tronscan's `start` is a ROW "+
					"offset and a filtered count understates the walk's position", page.Rows)
			}
			if len(page.Blocks) != len(walk.blocks) {
				t.Fatalf("Blocks = %v, want %v", page.Blocks, walk.blocks)
			}
			for i, block := range walk.blocks {
				if page.Blocks[i] != block {
					t.Fatalf("Blocks = %v, want %v", page.Blocks, walk.blocks)
				}
			}
			if !page.Exhausted {
				t.Fatal("3 rows against a limit of 5 is a short page; the walk must end")
			}
		})
	}
}
