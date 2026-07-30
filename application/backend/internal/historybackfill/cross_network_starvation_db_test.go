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

// TestAPoisonedWalletCannotStarveTheOtherNetworksOfTheSamePass is the last
// unreached corner of R1's starvation clause: "across all five families".
//
// Every starvation test in this package passes ONE network —
// []uuid.UUID{fixture.blockchainID} — so all of them prove only that a poisoned
// wallet cannot starve its own network's later wallets. But the parameter is a
// LIST, and it is a list because a single pass genuinely spans several networks:
// EVM enrols Ethereum, BSC and every dynamically configured network through one
// recurring task, with one budget between them.
//
// So the reachable failure is a poisoned wallet on ONE network holding up wallets
// on the OTHERS. It is worse than the single-network case in exactly the way that
// matters: the operator investigating the poisoned wallet is looking at Ethereum,
// while the wallets going unenrolled are on BSC, and nothing connects the two.
// Every consolidation query requires history_sync_status = 'completed', so those
// BSC wallets are unsweepable, and there is no error on their network to find.
//
// The pass must therefore report the poison AND enrol the other network's wallet
// in the same pass. A pass that returned at the first error would do neither.
func TestAPoisonedWalletCannotStarveTheOtherNetworksOfTheSamePass(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	second := fixture.secondNetwork(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)

	// Oldest, so a created_at-ordered scan reaches it FIRST and the healthy wallet
	// on the other network is genuinely behind it. Poisoned exactly as the
	// single-network test poisons: it requests an asset admitted at allowlist
	// revision 2 while its live checkpoint is still at 1 — a per-wallet, retryable
	// reason that persists pass after pass.
	poisoned := fixture.seedWallet(t, "poisoned-network-a", base, 0)
	requestRevisionTwoAsset(t, fixture, poisoned)

	// A healthy wallet on the OTHER network, created after the poison.
	healthy := fixture.seedWalletOn(t, second, "healthy-network-b", base.Add(time.Second), 1)

	// One enqueuer holding a plan for BOTH networks, which is what a multi-network
	// family composes. NewActivationEnqueuer is variadic and keyed by blockchain
	// id precisely so one pass can serve several networks.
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

	// And the poison really is the persistent kind, on its own network. A wallet
	// that left the pending set would not be testing starvation at all.
	if state := fixture.state(t, poisoned); state.SyncStatus != "pending" || state.Attempts != 1 {
		t.Fatalf("poisoned wallet after one pass = %#v, want pending with 1 attempt", state)
	}
}

// enrollmentNetwork is the per-network half of enrollmentFixture: what a second
// network needs before a wallet on it can be enrolled.
type enrollmentNetwork struct {
	blockchainID uuid.UUID
	assetID      uuid.UUID
	metaID       uuid.UUID
}

// secondNetwork seeds ANOTHER healthy network into the same database, so a single
// enrollment pass can span two of them.
//
// It mirrors newEnrollmentFixture's network exactly — active native asset,
// activated allowlist revision 1, a fresh live checkpoint — because the point of
// the test is that this network is healthy and its wallets are still not enrolled.
// A second network that failed for its own reasons would prove nothing.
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

// seedWalletOn is seedWallet against a network the caller names rather than the
// fixture's first one.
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
		ID: walletID, ProjectID: enrollmentProjectID, BlockchainID: network.blockchainID,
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
