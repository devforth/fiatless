package tron

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/historybackfill"

	"github.com/google/uuid"
)

// Tronscan's `total` and `rangeTotal` for a relatedAddress-filtered TRC-20
// walk are not a count of that address's rows. Measured on Nile, 2026-09-14:
// an address with 89 DFCN transfers reported 10000/10000, an address with 50
// reported 10000/10000, and the contract itself, unfiltered, reported its true
// 355. The value is the endpoint's ceiling used as a sentinel, so holding a
// token walk to it refused every wallet with any token history as
// history_tron_coverage_incomplete, permanently -- which is what the first
// TRC-20 deposit wallet on Nile met. Rows above the frozen boundary are
// counted but not imported, which is what these fixtures rely on.

// newPagedTestAdapter is newTestAdapter with Tronscan's real page size, so a
// fixture keyed by the offsets a live walk uses (0, 50, ...) lines up.
func newPagedTestAdapter(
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
		Config{PageSize: 50})
	if err != nil {
		t.Fatalf("build the adapter: %v", err)
	}
	return adapter, blockchainID
}

func tokenRows(first int64, n int) []int64 {
	rows := make([]int64, n)
	for i := range rows {
		rows[i] = first + int64(i)
	}
	return rows
}

// TestATokenWalkEndingShortOfTronscansSentinelCountCompletes: a token walk
// that ends on a short page below the ceiling has read everything Tronscan
// offers, and the sentinel is not a statement that contradicts it.
func TestATokenWalkEndingShortOfTronscansSentinelCountCompletes(t *testing.T) {
	sentinel := int64(10000)
	discovery := &stubDiscovery{
		trx:        map[int][]int64{},
		token:      map[string]map[int][]int64{usdtContract: {0: tokenRows(5000, 50), 50: tokenRows(6000, 39)}},
		tokenTotal: &sentinel,
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	adapter, blockchainID := newPagedTestAdapter(t, discovery, blocks, []string{usdtContract})
	ctx := context.Background()
	page, err := adapter.FetchPage(ctx, testJob(t, blockchainID, 1000, nil))
	if err != nil || page.Done {
		t.Fatalf("TRX phase: page %+v err %v", page, err)
	}
	page, err = adapter.FetchPage(ctx, testJob(t, blockchainID, 1000, page.OpaqueCursor))
	if err != nil || page.Done {
		t.Fatalf("first token page: page %+v err %v, want a full page and more to come", page, err)
	}
	final, err := adapter.FetchPage(ctx, testJob(t, blockchainID, 1000, page.OpaqueCursor))
	if err != nil {
		t.Fatalf("a token walk that ended short of Tronscan's sentinel count was refused: %v", err)
	}
	if !final.Done {
		t.Fatal("the token walk read everything Tronscan offered and did not terminate")
	}
}

// TestATokenWalkAtTronscansCeilingIsIncomplete: a walk that reaches the
// ceiling has NOT read everything -- the endpoint offers nothing past it by
// offset -- and must still be refused, permanently, by name.
func TestATokenWalkAtTronscansCeilingIsIncomplete(t *testing.T) {
	sentinel := int64(10000)
	discovery := &stubDiscovery{
		trx:        map[int][]int64{},
		token:      map[string]map[int][]int64{usdtContract: {9950: tokenRows(5000, 50)}},
		tokenTotal: &sentinel,
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	adapter, blockchainID := newPagedTestAdapter(t, discovery, blocks, []string{usdtContract})
	ctx := context.Background()
	start := json.RawMessage(`{"v":1,"phase":"trc20","asset":0,"offset":9950}`)
	page, err := adapter.FetchPage(ctx, testJob(t, blockchainID, 1000, start))
	if err != nil || page.Done {
		t.Fatalf("page at the ceiling's edge: page %+v err %v", page, err)
	}
	final, err := adapter.FetchPage(ctx, testJob(t, blockchainID, 1000, page.OpaqueCursor))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_tron_coverage_incomplete" || safe.Retryable {
		t.Fatalf("got page %+v err %v, want a permanent history_tron_coverage_incomplete refusal", final, err)
	}
	if final.Done {
		t.Fatal("a token walk cut off at Tronscan's ceiling completed the wallet")
	}
}
