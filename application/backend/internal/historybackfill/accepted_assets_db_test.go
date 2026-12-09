package historybackfill_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// An address made for every asset requests none, so its job's assets are what it accepts; one made for listed assets
// still covers only those, and no address covers an asset its network does not take deposits in.
func TestAHistoryJobCoversWhatItsAddressAccepts(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	decimals := 6
	closed := uuid.New()
	mustCreate(t, fixture.db, &models.CanonicalAsset{
		ID: closed, CoinID: fixture.coinID, BlockchainID: fixture.blockchainID, AssetKey: "evm:erc20:0x" + closed.String()[:8],
		Standard: models.AssetStandardEVMERC20, AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity:           datatypes.JSON([]byte(`{"contract_address":"0x7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a"}`)),
		RegisteredRevision: 1, State: models.ChainAssetStateActive, DepositEnabled: false,
		VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)),
	})
	listed := fixture.seedWallet(t, "listed", time.Now().UTC().Add(-time.Hour), 1)
	every := fixture.seedEveryAssetWallet(t, "every-asset")

	for generation, testCase := range []struct {
		name           string
		wallet, asset  uuid.UUID
		refusedBecause string
	}{
		{name: "a listed address's asset", wallet: listed, asset: fixture.assetID},
		{name: "an asset a listed address did not request", wallet: listed, asset: closed,
			refusedBecause: "history_job_asset_accepted_by_its_address"},
		{name: "an every-asset address's deposit asset", wallet: every, asset: fixture.assetID},
		{name: "an asset that takes no deposits", wallet: every, asset: closed,
			refusedBecause: "history_job_asset_accepted_by_its_address"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			err := fixture.db.Transaction(func(tx *gorm.DB) error {
				return insertHistoryJob(tx, fixture.blockchainID, testCase.wallet, testCase.asset, generation+1)
			})
			if testCase.refusedBecause == "" {
				if err != nil {
					t.Fatalf("a job over an asset the address accepts: %v", err)
				}
				return
			}
			testutil.RequireRefusal(t, err, "23503", testCase.refusedBecause, testCase.name)
		})
	}

	// The enrollment pass plans it as it plans a listed address: its job covers the deposit asset.
	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(context.Background(), fixture.db,
		[]uuid.UUID{fixture.blockchainID}, 5); err != nil {
		t.Fatalf("enrollment pass: %v", err)
	}
	var covered []uuid.UUID
	if err := fixture.db.Raw(`
		SELECT snapshot.chain_asset_id FROM history_backfill_job_assets AS snapshot
		  JOIN history_backfill_jobs AS job ON job.id = snapshot.history_backfill_job_id
		 WHERE job.deposit_wallet_id = ? AND job.status = 'pending'`, every).Scan(&covered).Error; err != nil {
		t.Fatal(err)
	}
	if len(covered) != 1 || covered[0] != fixture.assetID {
		t.Fatalf("the every-asset address's enrolled job covers %v, want its network's deposit asset %s alone", covered,
			fixture.assetID)
	}
	if state := fixture.state(t, every); state.SyncStatus != "pending" || state.FailureCode != nil {
		t.Fatalf("the every-asset address after enrollment: %#v, want pending with its job", state)
	}
}

// A wallet created without assets, as POST /wallets creates one.
func (f *enrollmentFixture) seedEveryAssetWallet(t *testing.T, label string) uuid.UUID {
	t.Helper()
	f.index++
	walletID, now := uuid.New(), time.Now().UTC().Add(-time.Minute)
	address, addressType := fmt.Sprintf("0x%040x", f.index), "evm_hex"
	mustCreate(t, f.db, &models.Wallet{
		ID: walletID, Address: address, MetaID: f.metaID, DerivationIndex: f.index,
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", f.index),
	})
	mustCreate(t, f.db, &models.DepositWallet{
		ID: walletID, BlockchainID: f.blockchainID, WalletID: &walletID, ExternalID: label + "-" + walletID.String(),
		ActualAddressType: &addressType, Address: &address, AcceptsAllAssets: true,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: models.DepositHistorySyncStatusPending,
		RequestedBy: "enrollment-test", CreatedAt: now, UpdatedAt: now,
	})
	return walletID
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
