package historybackfill_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// TestAMainWalletIsWalkedAgainWhenTheManifestGrows: the treasury's history
// snapshot is the whole allowlist manifest at the revision it was walked at,
// because the live scanner attributes every admitted asset to it. Admitting a
// token publishes a larger manifest, so a treasury walked before the admission
// has a complete native ledger and NO ledger for the token: every token it
// received or sent before the admission is invisible, and its balance is
// wrong in the direction that overstates -- the treasury is mostly outbound.
// A deposit wallet cannot drift this way (its snapshot is bound by a foreign
// key to its immutable requested-asset set); only the main wallet can, so it
// is the main wallet that must be walked again whenever the manifest grows.
// seedWalkedTreasury seeds a treasury whose only completed walk covered
// revision walkedAt (native only), then admits a token at revision 3 and moves
// the live scanner onto it. It returns the main wallet and the token.
func seedWalkedTreasury(t *testing.T, fixture *enrollmentFixture, walkedAt int64) (uuid.UUID, uuid.UUID) {
	t.Helper()
	now := time.Now().UTC()
	mainWalletID := uuid.New()
	mustCreate(t, fixture.db, &models.Wallet{
		ID: mainWalletID, Address: "0x" + strings.Repeat("33", 20), MetaID: fixture.metaID,
		Index: 0, DerivationPath: "m/44'/60'/0'/0/0",
	})
	// The treasury was walked at revision walkedAt, native only, and completed.
	// Then a token is admitted: revision 3 lists both assets and the live
	// scanner has adopted it.
	tokenID, decimals := uuid.New(), 6
	contract := "0x" + strings.Repeat("7a", 20)
	mustCreate(t, fixture.db, &models.AssetAllowlistRevision{
		BlockchainID: fixture.blockchainID, Revision: 3,
		Manifest: datatypes.JSON([]byte(fmt.Sprintf(
			`[{"asset_id":%q},{"asset_id":%q}]`, fixture.assetID, tokenID))),
		AssetCount:  2,
		ContentHash: fmt.Sprintf("sha256:enroll-%s-3", fixture.blockchainID),
		CreatedBy:   "enrollment-test", ActivatedAt: now,
	})
	mustCreate(t, fixture.db, &models.CanonicalAsset{
		ID: tokenID, CoinID: fixture.coinID, BlockchainID: fixture.blockchainID,
		AssetKey: "evm:erc20:" + contract, Standard: models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity:           datatypes.JSON([]byte(`{"contract_address":"` + contract + `"}`)),
		RegisteredRevision: 3,
	})
	walkedJob := uuid.New()
	// The job and its snapshot are one commit, as the enqueuer writes them;
	// history_backfill_jobs_require_assets refuses a job committed without one.
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO history_backfill_jobs (
				id, project_id, wallet_id, blockchain_id, job_protocol, deposit_wallet_id,
				provider, stream, generation, frozen_upper_boundary, boundary_captured_at,
				opaque_cursor, allowlist_revision, status, attempt_count, delivery_count,
				max_attempts, completed_at, created_at, updated_at
			) VALUES (?, NULL, ?, ?, 1, NULL, 'etherscan_v2', 'evm_txlist', 1,
				'{"position": 100}'::jsonb, ?, '{}'::jsonb, ?, 'completed', 1, 1, 4, ?, ?, ?)`,
			walkedJob, mainWalletID, fixture.blockchainID, now, walkedAt, now, now.Add(-time.Hour), now).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO history_backfill_job_assets (
				history_backfill_job_id, deposit_wallet_id, blockchain_id, chain_asset_id,
				allowlist_revision, created_at
			) VALUES (?, NULL, ?, ?, ?, ?)`, walkedJob, fixture.blockchainID, fixture.assetID, walkedAt, now).Error
	}); err != nil {
		t.Fatalf("seed the treasury's completed walk: %v", err)
	}
	testutil.MustExec(t, fixture.db, `
		UPDATE wallet_meta SET history_sync_status = 'completed', history_sync_completed_at = ?
		 WHERE id = ?`, now, fixture.metaID)

	testutil.MustExec(t, fixture.db, `
		UPDATE chain_sync_checkpoints SET allowlist_revision = 3 WHERE blockchain_id = ?`,
		fixture.blockchainID)

	return mainWalletID, tokenID
}

func TestAMainWalletIsWalkedAgainWhenTheManifestGrows(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	mainWalletID, tokenID := seedWalkedTreasury(t, fixture, 2)

	enqueuer, err := historybackfill.NewActivationEnqueuer(historybackfill.ActivationPlan{
		BlockchainID: fixture.blockchainID, CheckpointStream: "live:evm:canonical:v1",
		CheckpointMaxAge: time.Minute, MaxAttempts: 4,
		// A provider that certifies a pre-existing address, as Tronscan does.
		CertifiesPreexistingAddresses: true,
		Streams: []historybackfill.StreamPlan{{
			Provider: "etherscan_v2", Stream: "evm_txlist",
			AssetStandards: []models.AssetStandard{
				models.AssetStandardNative, models.AssetStandardEVMERC20,
			},
		}},
	})
	if err != nil {
		t.Fatalf("construct the enqueuer: %v", err)
	}
	result, err := enqueuer.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5)
	if err != nil {
		t.Fatalf("enrollment pass: %v", err)
	}
	if result.Processed != 1 {
		t.Fatalf("enrollment pass = %+v, want the treasury walked again for the grown manifest", result)
	}

	var status string
	if err := fixture.db.Raw(`SELECT history_sync_status FROM wallet_meta WHERE id = ?`,
		fixture.metaID).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	if status != "pending" {
		t.Fatalf("wallet_meta.history_sync_status = %q, want pending while the new walk runs", status)
	}
	var job struct {
		ID         uuid.UUID `gorm:"column:id"`
		Generation int64     `gorm:"column:generation"`
		Revision   int64     `gorm:"column:allowlist_revision"`
		Status     string    `gorm:"column:status"`
	}
	if err := fixture.db.Raw(`
		SELECT id, generation, allowlist_revision, status FROM history_backfill_jobs
		 WHERE wallet_id = ? ORDER BY generation DESC LIMIT 1`, mainWalletID).Scan(&job).Error; err != nil {
		t.Fatal(err)
	}
	if job.Generation != 2 || job.Revision != 3 || job.Status != "pending" {
		t.Fatalf("newest treasury job = %+v, want generation 2 at revision 3, pending", job)
	}
	var covers int64
	if err := fixture.db.Raw(`
		SELECT COUNT(*) FROM history_backfill_job_assets
		 WHERE history_backfill_job_id = ? AND chain_asset_id = ?`, job.ID, tokenID).Scan(&covers).Error; err != nil {
		t.Fatal(err)
	}
	if covers != 1 {
		t.Fatal("the new walk does not cover the admitted token")
	}
}

// TestAMainWalletWalkedAtTheLiveManifestIsLeftAlone is the other side of the
// same boundary: once a walk has covered the live revision, the treasury must
// stay 'completed'. A re-enrollment that fired on equality would walk the
// treasury again on every pass, forever.
func TestAMainWalletWalkedAtTheLiveManifestIsLeftAlone(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	mainWalletID, _ := seedWalkedTreasury(t, fixture, 3)

	enqueuer, err := historybackfill.NewActivationEnqueuer(historybackfill.ActivationPlan{
		BlockchainID: fixture.blockchainID, CheckpointStream: "live:evm:canonical:v1",
		CheckpointMaxAge: time.Minute, MaxAttempts: 4, CertifiesPreexistingAddresses: true,
		Streams: []historybackfill.StreamPlan{{
			Provider: "etherscan_v2", Stream: "evm_txlist",
			AssetStandards: []models.AssetStandard{
				models.AssetStandardNative, models.AssetStandardEVMERC20,
			},
		}},
	})
	if err != nil {
		t.Fatalf("construct the enqueuer: %v", err)
	}
	result, err := enqueuer.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 5)
	if err != nil {
		t.Fatalf("enrollment pass: %v", err)
	}
	if result.Processed != 0 {
		t.Fatalf("enrollment pass = %+v, want a treasury walked at the live revision left alone", result)
	}
	var status string
	if err := fixture.db.Raw(`SELECT history_sync_status FROM wallet_meta WHERE id = ?`,
		fixture.metaID).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	if status != "completed" {
		t.Fatalf("wallet_meta.history_sync_status = %q, want completed", status)
	}
	var jobs int64
	if err := fixture.db.Raw(`SELECT COUNT(*) FROM history_backfill_jobs WHERE wallet_id = ?`,
		mainWalletID).Scan(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if jobs != 1 {
		t.Fatalf("%d treasury jobs, want only the completed walk", jobs)
	}
}
