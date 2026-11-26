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

// No runtime offers an SPL deposit yet (no token account is created for one); this seeds one as POST would write it.
func enqueueSolanaTokenHistory(t *testing.T, db *gorm.DB, networkID, tokenID uuid.UUID) uuid.UUID {
	t.Helper()
	walletID := seedDepositWallet(t, db, networkID, tokenID)
	seedLiveCheckpoint(t, db, networkID)
	enqueuer, err := historybackfill.NewActivationEnqueuer(ActivationPlan(networkID, time.Minute, 5, false))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	testutil.SetCreationFloor(t, db, walletID)
	if enrolled, err := enqueuer.EnqueueExistingWallets(context.Background(), db, []uuid.UUID{networkID}, 1); err != nil ||
		enrolled.Processed != 1 {
		t.Fatalf("enroll the deposit wallet's history: %+v, %v", enrolled, err)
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
