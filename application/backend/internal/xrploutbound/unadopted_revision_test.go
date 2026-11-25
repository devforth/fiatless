package xrploutbound

import (
	"context"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/repositories"

	"github.com/google/uuid"
)

// The shared claim takes a payout made before a revision its scanner has not adopted, so the API names no wait for it.
func TestAnXRPLPayoutsWaitingReasonFollowsItsClaimDuringAnUnadoptedRevision(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	// As XRPL's composition publishes it: its claim waits only for the payout's own revision.
	api, err := repositories.NewSQLExternalAPIStore(f.db, []uuid.UUID{f.blockchainID}, nil,
		[]repositories.RuntimeAssetCapability{{
			NetworkID: f.blockchainID, Standard: models.AssetStandardNative, AllowlistRevision: 1,
			DepositEnabled: true, WithdrawalEnabled: true,
		}})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `
		INSERT INTO asset_allowlist_revisions (blockchain_id, revision, manifest, asset_count, content_hash, created_by,
		                                       activated_at, created_at)
		VALUES (?, 2, '[]'::jsonb, 0, 'sha256:unadopted-xrpl-revision', 'unadopted-revision-test',
		        clock_timestamp(), clock_timestamp())`, f.blockchainID)

	record, err := api.GetWithdrawal(ctx, f.withdrawalID)
	if err != nil {
		t.Fatal(err)
	}
	if record.WaitingReason != nil {
		t.Fatalf("a payout from before the unadopted revision waits as %q, want no wait", *record.WaitingReason)
	}
	execution, err := f.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, 5*time.Minute)
	if err != nil || execution == nil || execution.Lease.WithdrawalID != f.withdrawalID {
		t.Fatalf("the claim during the unadopted revision = %+v, %v; want the payout", execution, err)
	}
}
