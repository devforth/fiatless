package tron

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"

	"github.com/google/uuid"
)

// Fixture rows sit above the frozen boundary: counted by the walk, never imported, so no blocks are needed.

// Tronscan's real page size, so fixture offsets (0, 50, ...) match a live walk.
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
	adapter, err := NewAdapter(blockchainID, discovery, blocks, decoder, 1,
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
