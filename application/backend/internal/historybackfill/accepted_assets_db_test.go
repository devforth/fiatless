package historybackfill_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// A customer address's job covers every active asset of its network that a stream reads, one with deposits off too; an
// asset nobody enabled is refused, and one no stream reads fails no address.
func TestAHistoryJobCoversWhatItsAddressAccepts(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	asset := func(standard models.AssetStandard, active bool) uuid.UUID {
		id, decimals := uuid.New(), 6
		state, reason := models.ChainAssetStateActive, (*string)(nil)
		if !active {
			state, reason = models.ChainAssetStatePendingValidation, new("listed")
		}
		mustCreate(t, fixture.db, &models.CanonicalAsset{
			ID: id, CoinID: fixture.coinID, BlockchainID: fixture.blockchainID, AssetKey: "test:" + id.String(),
			Standard: standard, AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
			Identity: datatypes.JSON([]byte(`{"contract_address":"0x` + id.String()[:8] + `"}`)), RegisteredRevision: 1,
			State: state, ReasonCode: reason, VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)),
		})
		return id
	}
	depositsOff := asset(models.AssetStandardEVMERC20, true)
	listed := asset(models.AssetStandardEVMERC20, false)
	asset(models.AssetStandardTronTRC10, true)
	wallet := fixture.seedWallet(t, "customer", time.Now().UTC().Add(-time.Hour), 0)

	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		return insertHistoryJob(tx, fixture.blockchainID, wallet, listed, 1)
	})
	testutil.RequireRefusal(t, err, "23503", "history_job_asset_accepted_by_its_address", "a job over an asset nobody enabled")

	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(context.Background(), fixture.db,
		[]uuid.UUID{fixture.blockchainID}, 5); err != nil {
		t.Fatalf("enrollment pass: %v", err)
	}
	var covered []uuid.UUID
	if err := fixture.db.Raw(`
		SELECT snapshot.chain_asset_id FROM history_backfill_job_assets AS snapshot
		  JOIN history_backfill_jobs AS job ON job.id = snapshot.history_backfill_job_id
		 WHERE job.deposit_wallet_id = ? AND job.status = 'pending'`, wallet).Scan(&covered).Error; err != nil {
		t.Fatal(err)
	}
	if len(covered) != 2 || !slices.Contains(covered, fixture.assetID) || !slices.Contains(covered, depositsOff) {
		t.Fatalf("the enrolled jobs cover %v, want the native asset %s and the token with deposits off %s", covered,
			fixture.assetID, depositsOff)
	}
	if state := fixture.state(t, wallet); state.SyncStatus != "pending" || state.FailureCode != nil {
		t.Fatalf("the address after enrollment: %#v, want pending with its jobs", state)
	}
}

// A job and its one asset, in the caller's transaction, as the enrollment writes them; cancelled, so it holds no wallet.
func insertHistoryJob(tx *gorm.DB, network, wallet, asset uuid.UUID, generation int) error {
	job := uuid.New()
	if err := tx.Exec(`
		INSERT INTO history_backfill_jobs (
			id, wallet_id, blockchain_id, deposit_wallet_id, provider, stream, generation, frozen_upper_boundary,
			opaque_cursor, allowlist_revision, status, attempt_count, delivery_count, max_attempts, completed_at,
			created_at
		) VALUES (?, ?, ?, ?, 'evm_node', 'evm_history', ?, '{"position": 100}'::jsonb, '{}'::jsonb, 1, ?, 0, 0, 4,
		          now(), now())`, job, wallet, network, wallet, generation, models.HistoryBackfillJobStatusCancelled).Error; err != nil {
		return err
	}
	return tx.Exec(`
		INSERT INTO history_backfill_job_assets (history_backfill_job_id, deposit_wallet_id, blockchain_id, chain_asset_id)
		VALUES (?, ?, ?, ?)`, job, wallet, network, asset).Error
}
