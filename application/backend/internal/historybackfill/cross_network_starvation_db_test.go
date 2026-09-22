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

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

func TestAPoisonedWalletCannotStarveTheOtherNetworksOfTheSamePass(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	second := fixture.secondNetwork(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)

	// Oldest, so the scan reaches it first; its revision-2 asset is a retryable failure that persists.
	poisoned := fixture.seedWallet(t, "poisoned-network-a", base, 0)
	requestRevisionTwoAsset(t, fixture, poisoned)

	healthy := fixture.seedWalletOn(t, second, "healthy-network-b", base.Add(time.Second), 1)

	enqueuer, err := historybackfill.NewActivationEnqueuer(
		historybackfill.EVMActivationPlan(fixture.blockchainID, time.Minute, 4),
		historybackfill.EVMActivationPlan(second.blockchainID, time.Minute, 4),
	)
	if err != nil {
		t.Fatalf("construct a two-network activation enqueuer: %v", err)
	}

	result, err := enqueuer.EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID, second.blockchainID}, 5)
	if err == nil || !strings.Contains(err.Error(), "history_allowlist_not_scanner_ready") {
		t.Fatalf("pass error = %v, want the poisoned wallet's retryable reason "+
			"reported rather than swallowed", err)
	}
	if result.Processed != 1 {
		t.Fatalf("the pass processed %d wallets, want 1: a poisoned wallet on one "+
			"network starved the other network's wallet in the same pass, and the "+
			"only symptom is on the network that is NOT stuck", result.Processed)
	}
	if state := fixture.state(t, healthy); state.Jobs == 0 {
		t.Fatalf("the second network's healthy wallet was never enrolled: %#v; every "+
			"consolidation query requires 'completed', so its balance is unsweepable "+
			"with no error on its own network to find", state)
	}

	if state := fixture.state(t, poisoned); state.SyncStatus != "pending" || state.Attempts != 1 {
		t.Fatalf("poisoned wallet after one pass = %#v, want pending with 1 attempt", state)
	}
}

type enrollmentNetwork struct {
	blockchainID uuid.UUID
	assetID      uuid.UUID
	metaID       uuid.UUID
}

// secondNetwork must stay healthy: a network failing for its own reasons would prove nothing.
func (f *enrollmentFixture) secondNetwork(t *testing.T) enrollmentNetwork {
	t.Helper()
	now := time.Now().UTC()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	mustCreate(t, f.db, &models.Coin{
		ID: coinID, Code: "enroll2-" + uuid.NewString(), Name: "Second network asset",
		Symbol: "EN2", IsActive: true,
	})
	mustCreate(t, f.db, &models.Chain{
		ID: chainID, Code: "bsc", Name: "bsc", Symbol: "EN2",
		NativeCoinID: &coinID, IsActive: true,
	})
	mustCreate(t, f.db, &models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "bsc enrollment", Symbol: "EN2",
		Network: models.BlockchainNetwork(models.BSCTestnet),
	})
	mustCreate(t, f.db, &models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 1,
		Manifest: datatypes.JSON([]byte(`[]`)), AssetCount: 0,
		ContentHash: fmt.Sprintf("sha256:enroll2-%s-1", blockchainID),
		CreatedBy:   "enrollment-test", ActivatedAt: now,
	})
	decimals := 18
	assetID := uuid.New()
	mustCreate(t, f.db, &models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: blockchainID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1,
	})
	verifiedPosition := int64(1)
	mustCreate(t, f.db, &models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: blockchainID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
		VerifiedPosition: &verifiedPosition,
		Verification:     datatypes.JSON([]byte(`{"test":true}`)),
	})
	hash := "0x" + strings.Repeat("cd", 32)
	position := int64(100)
	lag := int64(0)
	mustCreate(t, f.db, &models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: blockchainID, Stream: "live:evm:canonical:v1",
		NextPosition: 101, LastBlockHash: &hash, AllowlistRevision: 1,
		ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag,
	})
	metaID := uuid.New()
	mustCreate(t, f.db, &models.WalletMeta{
		ID: metaID, MainWallet: "0x" + strings.Repeat("44", 20), BlockchainID: blockchainID,
	})
	return enrollmentNetwork{blockchainID: blockchainID, assetID: assetID, metaID: metaID}
}

func (f *enrollmentFixture) seedWalletOn(
	t *testing.T, network enrollmentNetwork,
	label string, createdAt time.Time, assetRevision int64,
) uuid.UUID {
	t.Helper()
	f.index++
	walletID := uuid.New()
	address := fmt.Sprintf("0x%040x", f.index)
	mustCreate(t, f.db, &models.Wallet{
		ID: walletID, Address: address, MetaID: network.metaID, Index: f.index,
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", f.index),
	})
	addressCopy, typeCopy := address, "evm_hex"
	mustCreate(t, f.db, &models.DepositWallet{
		ID: walletID, BlockchainID: network.blockchainID,
		WalletID: &walletID, ExternalID: label + "-" + walletID.String(),
		RequestedAddressType: "evm_hex", ActualAddressType: &typeCopy, Address: &addressCopy,
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts:       5, RequestedBy: "enrollment-test",
		CompletedAt: &createdAt, CreatedAt: createdAt, UpdatedAt: createdAt,
	})
	if assetRevision > 0 {
		mustCreate(t, f.db, &models.DepositWalletRequestedAsset{
			DepositWalletID: walletID, BlockchainID: network.blockchainID,
			ChainAssetID: network.assetID, AllowlistRevision: assetRevision,
			CreatedAt: createdAt,
		})
	}
	return walletID
}
