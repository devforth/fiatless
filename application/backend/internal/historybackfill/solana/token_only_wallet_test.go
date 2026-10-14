package solana

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"fiatless/internal/assets"
	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
)

// A wallet opened for one SPL token alone: until its history completes no sweep selects it.
func TestATokenOnlySolanaWalletCompletesItsHistory(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, tokenID := seedSolanaNetworkWithMint(t, db, usdcMint)
	walletID := enqueueSolanaTokenHistory(t, db, networkID, tokenID)

	worker := newHistoryWorker(t, db, networkID)
	for cycle := 0; cycle < 3; cycle++ {
		if _, err := worker.RunOnce(context.Background()); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}
	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q (code %v), want completed", deposit.HistorySyncStatus,
			deposit.HistorySyncFailureCode)
	}
}

// A job's assets are frozen with it, so a refusal of one repeats on every retry: it fails at once and names it.
func TestARefusedSolanaHistoryAssetFailsAtOnceAndNamesTheAsset(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	// The key names one mint, the identity another: walking it would read another token account.
	networkID, tokenID := seedSolanaNetworkWithMint(t, db, address(0xbb))
	walletID := enqueueSolanaTokenHistory(t, db, networkID, tokenID)

	_, err := newHistoryWorker(t, db, networkID).RunOnce(context.Background())
	if err == nil ||
		!strings.Contains(err.Error(), "failed permanently with code history_solana_asset_snapshot_invalid") ||
		!strings.Contains(err.Error(), tokenID.String()) {
		t.Fatalf("first delivery = %v, want a permanent history_solana_asset_snapshot_invalid naming asset %s",
			err, tokenID)
	}
	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusFailed || deposit.HistorySyncFailureCode == nil ||
		*deposit.HistorySyncFailureCode != "history_solana_asset_snapshot_invalid" ||
		deposit.HistorySyncFailureMessage == nil || !strings.Contains(*deposit.HistorySyncFailureMessage, tokenID.String()) {
		t.Fatalf("wallet = %q %v / %v, want failed with the code and the asset", deposit.HistorySyncStatus,
			deposit.HistorySyncFailureCode, deposit.HistorySyncFailureMessage)
	}
}

// Complete refuses an SPL deposit wallet today (asset_account_activation_required); this does its work past that check.
func enqueueSolanaTokenHistory(t *testing.T, db *gorm.DB, networkID, tokenID uuid.UUID) uuid.UUID {
	t.Helper()
	walletID := seedQueuedDepositWallet(t, db, networkID, tokenID)
	seedLiveCheckpoint(t, db, networkID)
	enqueuer, err := historybackfill.NewActivationEnqueuer(ActivationPlan(networkID, time.Minute, 5, false))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	allocations, err := walletallocation.NewSQLStore(db, enqueuer)
	if err != nil {
		t.Fatalf("compose the allocation store: %v", err)
	}
	ctx := context.Background()
	job, err := allocations.Claim(ctx, "token-only-test", []uuid.UUID{networkID}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim the queued deposit wallet: %v (job %v)", err, job)
	}
	allocation := walletallocation.Allocation{
		WalletID: walletID, Address: walletAddress, ActualAddressType: "solana_base58"}
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE deposit_wallets SET wallet_id = id, address = ?, actual_address_type = ?, status = 'active',
			       next_attempt_at = NULL, lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       completed_at = clock_timestamp()
			 WHERE id = ?`, allocation.Address, allocation.ActualAddressType, walletID).Error; err != nil {
			return err
		}
		return enqueuer.WalletActivated(ctx, tx, *job, allocation, time.Now())
	}); err != nil {
		t.Fatalf("activate the wallet and enqueue its history: %v", err)
	}
	return walletID
}

// SOL and an SPL token keyed by usdcMint, both listed and depositable at revision 1; mint is the one the row stores.
func seedSolanaNetworkWithMint(t *testing.T, db *gorm.DB, mint string) (networkID, tokenID uuid.UUID) {
	t.Helper()
	seed := func(record any) {
		if err := db.Omit(clause.Associations).Create(record).Error; err != nil {
			t.Fatalf("seed %T: %v", record, err)
		}
	}
	now := time.Now().UTC().Add(-time.Second)
	coinID, chainID, nativeID := uuid.New(), uuid.New(), uuid.New()
	networkID, tokenID = uuid.New(), uuid.New()
	seed(&models.Coin{ID: coinID, Code: "sol-token-only-" + uuid.NewString(), Name: "SOL", Symbol: "SOL",
		IsActive: true, CreatedAt: now, UpdatedAt: now})
	seed(&models.Chain{ID: chainID, Code: "solana-token-only-" + uuid.NewString(), Name: "Solana", Symbol: "SOL",
		NativeCoinID: &coinID, IsActive: true, CreatedAt: now, UpdatedAt: now})
	seed(&models.Blockchain{ID: networkID, ChainID: chainID, Name: "Solana Devnet", Symbol: "SOL",
		Network: models.BlockchainNetwork(models.SolanaDevnet), CreatedAt: now, UpdatedAt: now})
	seed(&models.AssetAllowlistRevision{BlockchainID: networkID, Revision: 1,
		Manifest:   datatypes.JSON(`[{"asset_id":"` + nativeID.String() + `"},{"asset_id":"` + tokenID.String() + `"}]`),
		AssetCount: 2, ContentHash: "sha256:solana-token-only-" + networkID.String(), CreatedBy: "token-only-test",
		ActivatedAt: now, CreatedAt: now})
	token, err := assets.NewSolanaFungible(string(assets.SolanaOriginalTokenProgram), usdcMint)
	if err != nil {
		t.Fatal(err)
	}
	nine, six, verified := 9, 6, int64(1)
	for _, asset := range []models.CanonicalAsset{
		{ID: nativeID, AssetKey: "native", Standard: models.AssetStandardNative, Decimals: &nine,
			Identity: datatypes.JSON(`{"kind":"native"}`)},
		{ID: tokenID, AssetKey: token.Key().String(), Standard: models.AssetStandardSolanaSPL, Decimals: &six,
			Identity: datatypes.JSON(`{"token_program_id":"` + string(assets.SolanaOriginalTokenProgram) +
				`","mint":"` + mint + `"}`)},
	} {
		asset.CoinID, asset.BlockchainID, asset.AmountModel = coinID, networkID, ledger.AmountModelAtomicInteger
		asset.RegisteredRevision, asset.CreatedAt, asset.UpdatedAt = 1, now, now
		seed(&asset)
		seed(&models.ChainAssetState{ChainAssetID: asset.ID, BlockchainID: networkID,
			State: models.ChainAssetStateActive, DepositEnabled: true, AllowlistRevision: 1,
			VerifiedPosition: &verified, Verification: datatypes.JSON(`{"test":true}`)})
	}
	policyID, required := uuid.New(), int64(1)
	seed(&models.ConfirmationPolicy{ID: policyID, BlockchainID: networkID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required, CreatedBy: "token-only-test",
		ChangeReason: "token-only fixture", ActivatedAt: now, CreatedAt: now})
	seed(&models.ConfirmationPolicyHead{BlockchainID: networkID, PolicyID: policyID, PolicyVersion: 1,
		ActivatedBy: "token-only-test", ActivationReason: "token-only fixture",
		ActivatedAt: now, CreatedAt: now, UpdatedAt: now})
	return networkID, tokenID
}
