package tron

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// The treasury's re-walk freezes the revision an in-process listing adopted, and the lane keeps the previous decoder
// until the live scanner reloads: that decoder knows no USDT, so the transfer would be dropped and the walk complete.
func TestAJobAheadOfTheDecodersRevisionWaitsForTheRebuiltLane(t *testing.T) {
	blockchainID := uuid.New()
	native := chaintron.Asset{ChainAssetID: uuid.New(), Decimals: 6}
	funding := usdtTransferObservation(t, otherAddress, walletAddress, 100_000_000)
	funding.BlockNumber = 62
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		62: {Position: 62, Hash: repeat("33", 32), ParentHash: repeat("32", 32),
			Observations: []chaintron.Observation{funding}},
	}}
	discovery := &stubDiscovery{trx: map[int][]int64{}, token: map[string]map[int][]int64{usdtContract: {0: {62}}}}
	// What SQLAssetLoader returns for a job frozen at revision 2: its own revision, USDT among its assets.
	assets := stubAssets{snapshot: AssetSnapshot{Revision: 2, Contracts: []string{usdtContract}}}
	job := testJob(t, blockchainID, 81, nil)
	job.AllowlistRevision = 2

	previous, err := chaintron.NewDecoder(native, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Composed without its revision, every job would read as ahead of it and wait forever.
	if _, err := NewAdapter(blockchainID, discovery, blocks, previous, 0, assets, Config{}); err == nil {
		t.Fatal("an adapter was composed without its decoder's allowlist revision")
	}
	stale, err := NewAdapter(blockchainID, discovery, blocks, previous, 1, assets, Config{PageSize: 50})
	if err != nil {
		t.Fatal(err)
	}
	page, err := stale.FetchPage(context.Background(), job)
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_tron_decoder_behind_revision" || !safe.BackPressure ||
		page.Done || len(blocks.requested) != 0 || discovery.trxCalls != 0 || discovery.tipReads != 0 {
		t.Fatalf("revision-1 decoder on a revision-2 job: page %+v err %v, blocks read %v, Tronscan reads %d; want "+
			"back-pressure history_tron_decoder_behind_revision before any read", page, err, blocks.requested,
			discovery.trxCalls+discovery.tipReads)
	}

	current, err := chaintron.NewDecoder(native, map[string]chaintron.Asset{
		usdtContract: {ChainAssetID: uuid.New(), Decimals: 6},
	})
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := NewAdapter(blockchainID, discovery, blocks, current, 2, assets, Config{PageSize: 50})
	if err != nil {
		t.Fatal(err)
	}
	imported := 0
	for pages := 0; pages < 6 && !page.Done; pages++ {
		if page, err = rebuilt.FetchPage(context.Background(), job); err != nil {
			t.Fatalf("page %d with the revision-2 decoder: %v", pages, err)
		}
		if batch, ok := page.Payload.(canonical.Batch); ok {
			imported += len(batch.Transactions)
		}
		job.OpaqueCursor = page.OpaqueCursor
	}
	if !page.Done || imported != 1 {
		t.Fatalf("revision-2 decoder: done=%v with %d transaction(s), want the walk to import the 100 USDT transfer",
			page.Done, imported)
	}
}
