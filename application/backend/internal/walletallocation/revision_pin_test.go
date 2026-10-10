package walletallocation

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// A listing publishes revision 2 and moves every asset state of the network to it while an address waits,
// pinned at 1. Pinned below a revision that still lists its asset, the address activates; dropped, it does not.
func TestAnAddressQueuedBeforeAListingActivatesUnlessItsAssetWasDropped(t *testing.T) {
	for name, listed := range map[string]bool{"still listed": true, "dropped": false} {
		t.Run(name, func(t *testing.T) {
			fixture := newWorkerFixture(t)
			jobID := fixture.seedJob(t, "test_address", 3, databaseTime(time.Now()))
			assetID := fixture.seedRequestedAsset(t, jobID, models.AssetStandardEVMERC20)
			// Dropped: the revision lists another asset, so the check must find this one, not just any.
			listedID := uuid.New()
			if listed {
				listedID = assetID
			}
			manifest := fmt.Sprintf(`[{"asset_id":%q}]`, listedID)
			testutil.MustExec(t, fixture.db, `
				INSERT INTO asset_allowlist_revisions (blockchain_id, revision, manifest, asset_count, content_hash,
				                                       created_by, activated_at, created_at)
				VALUES (?, 2, ?::jsonb, 1, ?, 'listing-test', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
				fixture.networkID, manifest, "sha256:listing-"+uuid.NewString())
			testutil.MustExec(t, fixture.db, `
				UPDATE chain_asset_states SET allowlist_revision = 2, updated_at = clock_timestamp()
				 WHERE blockchain_id = ?`, fixture.networkID)

			runtime, err := gorm.Open(postgres.Open(
				testutil.PostgresRoleDSN(t, fixture.db, testutil.PostgresRuntimeRole)), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if pool, err := runtime.DB(); err == nil {
				t.Cleanup(func() { _ = pool.Close() })
			}
			worker, _ := newFixtureWorker(t, workerFixture{
				db: runtime, coinID: fixture.coinID, networkID: fixture.networkID, manager: fixture.manager,
			}, "test_address", defaultConfig(), managerCreate(fixture.manager))
			_, err = worker.RunOnce(context.Background())
			var wallet models.DepositWallet
			if loadErr := fixture.db.First(&wallet, "id = ?", jobID).Error; loadErr != nil {
				t.Fatal(loadErr)
			}
			if listed {
				if err != nil || wallet.Status != models.DepositWalletStatusActive {
					t.Fatalf("an address pinned below a revision that still lists its asset is %s: %v", wallet.Status, err)
				}
				return
			}
			if wallet.Status == models.DepositWalletStatusActive || err == nil ||
				!strings.Contains(err.Error(), "requested_asset_revision_changed") {
				t.Fatalf("an address whose asset the new revision dropped is %s: %v", wallet.Status, err)
			}
		})
	}
}
