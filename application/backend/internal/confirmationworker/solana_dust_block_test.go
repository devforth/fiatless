package confirmationworker

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chainsolana "fiatless/internal/chainsync/solana"
)

// Agave's 60M CU of the cheapest transfer to a tracked address: one signature (720), the payer's and the
// recipient's write locks (600), a compute-budget limit and the transfer (300) and a loaded page (8).
const solanaDustTransfers = 60_000_000 / 1_632

// The lanes as the Solana runtime makes them: a 45 s live run on a 90 s lease, 60 s confirmation runs of 1,000.
const (
	solanaLiveRun             = 45 * time.Second
	solanaLease               = 90 * time.Second
	solanaConfirmationRun     = 60 * time.Second
	solanaConfirmationPerRun  = 1000
	solanaDustRecipientsCount = 2
)

// A block filled with 1-lamport transfers to customers, the next stage after the read: every transaction is
// tracked, so the writer stores them all in one commit, and the confirmation lane confirms them run after run.
// Statistics are absent, as on a fresh deployment. FIATLESS_SOLANA_PROTOCOL_MAX=1 writes the block's every
// transfer; by default an eighth.
func TestASolanaBlockOfDustToCustomersCommitsAndConfirmsInsideItsLanes(t *testing.T) {
	transfers := dustCount(solanaDustTransfers / 8)
	if os.Getenv("FIATLESS_SOLANA_PROTOCOL_MAX") == "1" {
		transfers = solanaDustTransfers
	}
	f := seedSolanaCustomers(t)
	recipients := [solanaDustRecipientsCount]string{f.customer, f.treasury}
	payload := make([]chainsolana.Observation, 0, transfers)
	for index := range transfers {
		payload = append(payload, chainsolana.Observation{
			Signature: fmt.Sprintf("0x%0128x", index+1), TransactionIndex: uint64(index),
			AccountKeys: []string{f.stranger, recipients[index%solanaDustRecipientsCount],
				solanaKeyOf(0)},
			PreBalances: []uint64{1_000_000_000, 2_039_280, 1}, PostBalances: []uint64{999_994_999, 2_039_281, 1},
			FeeLamports: 5000, Succeeded: true,
		})
	}
	node := &forkingNode[chainsolana.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		payload: payload, prefix: "0x",
		stamp: func(observation chainsolana.Observation, hash string, position uint64) chainsolana.Observation {
			observation.BlockHash, observation.Slot = hash, position
			return observation
		},
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	runtime := runtimeConnection(t, f.db)
	decoder, err := chainsolana.NewDecoder(chainsolana.Asset{ChainAssetID: f.native, Decimals: 9},
		map[string]chainsolana.Asset{f.mint: {ChainAssetID: f.token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(runtime, canonical.WithAddressMode(f.blockchainID, canonical.AddressExact))
	if err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(runtime, "solana-live")
	if err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewScanner[chainsolana.Observation](runtime, scan.Envelopes[chainsolana.Observation](node),
		decoder, writer, scan.Config{
			Stream: chainsolana.Stream, BlockchainID: f.blockchainID, AllowlistRevision: 1, Owner: "solana-live",
			Provider: "solana-rpc", LeaseDuration: solanaLease, MaxReorgDepth: 32, ReorgProjector: processor,
			AddressMode: canonical.AddressExact, ReadWithinLease: true,
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	node.move("a", 15)
	written := time.Now()
	runPast(t, f.db, f.blockchainID, chainsolana.Stream, 12, 1, func() (scan.DrainResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), solanaLiveRun)
		defer cancel()
		return scan.Drain(ctx, scanner, 250)
	}, 0)
	writeTook := time.Since(written)

	confirmed, runs, slowest := 0, 0, time.Duration(0)
	for confirmed < transfers {
		runs++
		started := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), solanaConfirmationRun)
		result, err := Drain(ctx, processor, f.blockchainID, chainsolana.Stream, solanaConfirmationPerRun)
		cancel()
		slowest = max(slowest, time.Since(started))
		if err != nil || result.Processed == 0 {
			t.Fatalf("confirmation run %d processed %d after %d of %d: %v", runs, result.Processed, confirmed,
				transfers, err)
		}
		confirmed += result.Processed
	}
	var stored struct{ Transactions, Confirmed int64 }
	if err := f.db.Raw(`
		SELECT count(*) AS transactions, count(*) FILTER (WHERE state = 'confirmed') AS confirmed
		  FROM chain_transactions WHERE blockchain_id = ?`, f.blockchainID).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	t.Logf("%d transfers to customers: the block committed in %s (%s run, %s lease); %d confirmation runs of "+
		"at most %d, the slowest %s of its %s", transfers, writeTook.Round(time.Millisecond), solanaLiveRun,
		solanaLease, runs, solanaConfirmationPerRun, slowest.Round(time.Millisecond), solanaConfirmationRun)
	if stored.Transactions != int64(transfers) || stored.Confirmed != int64(transfers) {
		t.Fatalf("stored %+v, want all %d transfers confirmed", stored, transfers)
	}
	if slowest > solanaConfirmationRun/2 {
		t.Errorf("a confirmation run took %s, past half its %s", slowest, solanaConfirmationRun)
	}
}
