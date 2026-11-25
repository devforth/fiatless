package repositories_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/evmoutbound"
)

// R26-MONEY-7: while the network's newest activated revision is unadopted the EVM claim takes nothing, so a payout made
// under the older revision waits as network_unavailable, as the balance reads it, and goes out once the scanner adopts.
func TestAPayoutWaitsAsNetworkUnavailableWhileItsNetworksRevisionIsUnadopted(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	payout := f.queuePayout(t, "0.05")
	store, err := evmoutbound.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := evmoutbound.NewWorkerWithConfig(store, evmoutbound.WorkerConfig{
		Owner: "unadopted-revision", LeaseDuration: 2 * time.Minute, ObservationTimeout: 30 * time.Second,
		BroadcastTimeout: 30 * time.Second, RetryDelay: bscPayoutRetry, ReorgDepth: 64,
	}, map[uuid.UUID]evmoutbound.Network{f.asset.BlockchainID: {
		Provider: "drain-rpc", Node: f.world, Signer: sweepFixtureTreasurySigner(t), Policy: testSweepFeePolicy(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	tick := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := worker.ProcessNext(ctx); err != nil {
			t.Fatalf("a payout tick: %v", err)
		}
	}
	reads := func(t *testing.T, wantReport, wantReason string, spendable bool) {
		t.Helper()
		record, err := newExternalStore(t, f.db, f.asset.BlockchainID).GetWithdrawal(t.Context(), payout.ID)
		if err != nil {
			t.Fatal(err)
		}
		reason := ""
		if record.WaitingReason != nil {
			reason = string(*record.WaitingReason)
		}
		balance := runtimeBalances(t, f.db, f.asset.BlockchainID)[f.asset.NativeAssetID]
		if report := f.payoutReport(t, payout.ID); report != wantReport || reason != wantReason ||
			balance.Spendable != spendable {
			t.Fatalf("%s, waiting_reason %q, balance spendable %t; want %s, %q, %t", report, reason,
				balance.Spendable, wantReport, wantReason, spendable)
		}
	}
	queued := `payout queued attempts=0 last_error="" failure=""`
	reads(t, queued, "", true)

	// The network activates a revision; nothing adopts it yet.
	if err := f.db.Exec(`
		INSERT INTO asset_allowlist_revisions (blockchain_id, revision, manifest, asset_count, content_hash, created_by,
		                                       activated_at, created_at)
		SELECT blockchain_id, max(revision) + 1, '[]'::jsonb, 0, 'sha256:unadopted-revision-wait', 'revision-wait',
		       clock_timestamp(), clock_timestamp()
		  FROM asset_allowlist_revisions WHERE blockchain_id = ? GROUP BY blockchain_id`, f.asset.BlockchainID).
		Error; err != nil {
		t.Fatal(err)
	}
	tick()
	reads(t, queued, "network_unavailable", false)

	// The scanner adopts it, as provisioning's adoption does.
	for _, adopt := range []string{
		`UPDATE chain_sync_checkpoints SET allowlist_revision = (
		    SELECT max(revision) FROM asset_allowlist_revisions WHERE blockchain_id = ?) WHERE blockchain_id = ?`,
		`UPDATE chain_asset_states SET allowlist_revision = (
		    SELECT max(revision) FROM asset_allowlist_revisions WHERE blockchain_id = ?) WHERE blockchain_id = ?`,
	} {
		if err := f.db.Exec(adopt, f.asset.BlockchainID, f.asset.BlockchainID).Error; err != nil {
			t.Fatal(err)
		}
	}
	tick()
	reads(t, `payout broadcast attempts=1 last_error="" failure=""`, "", true)
}
