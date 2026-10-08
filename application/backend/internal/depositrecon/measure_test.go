package depositrecon

import (
	"os"
	"slices"
	"testing"
	"time"
)

// Measures the cost per 10,000 wallets, each with the native asset and a token, every one quiet: FIATLESS_RECON_MEASURE
// =1. Two simulated days of one-minute cycles from a cold start; one read is one node call per asset on EVM, Solana
// and XRPL, plus two head reads a cycle on Tron, Bitcoin and an XRPL cycle with an unfunded account.
func TestMeasureTheReadsOfTenThousandWallets(t *testing.T) {
	if os.Getenv("FIATLESS_RECON_MEASURE") == "" {
		t.Skip("set FIATLESS_RECON_MEASURE=1 to measure")
	}
	f := seed(t)
	f.scanThrough(t, 6)
	f.addQuietWallets(t, 9999)
	view := at(5, nil)
	var perDay [2]int
	var busiest, slowestCycle int
	var took []time.Duration
	for cycle := 0; cycle < 2*24*60; cycle++ {
		before := len(view.reads)
		started := time.Now()
		f.mustRun(t, view)
		took = append(took, time.Since(started))
		read := len(view.reads) - before
		perDay[cycle/(24*60)] += read
		busiest = max(busiest, read)
		if took[cycle] > took[slowestCycle] {
			slowestCycle = cycle
		}
		f.age(t, "1 minute")
	}
	var compared int64
	if err := f.db.Raw(`SELECT count(*) FROM deposit_balance_readings WHERE compared_at IS NOT NULL`).
		Row().Scan(&compared); err != nil {
		t.Fatal(err)
	}
	slowest := took[slowestCycle]
	slices.Sort(took)
	t.Logf("10,000 wallets x 2 assets: day 1 (cold) %d wallet reads, day 2 %d; at most %d wallets (%d calls) a "+
		"cycle; %d of 20,000 pairs compared; a cycle took %s at the median, %s at the 99th percentile, %s at most "+
		"(cycle %d)", perDay[0], perDay[1], busiest, 2*busiest, compared, took[len(took)/2], took[len(took)*99/100],
		slowest, slowestCycle)
}
