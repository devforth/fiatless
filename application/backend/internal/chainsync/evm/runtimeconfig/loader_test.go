package runtimeconfig_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

type networkFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
}

func newNetworkFixture(t *testing.T) networkFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID := uuid.New()
	chainID := uuid.New()
	blockchainID := uuid.New()
	assetID := uuid.New()
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "runtime-config-" + uuid.NewString(), Name: "Runtime Config", Symbol: "RTC",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "runtime-config-chain-" + uuid.NewString(), Name: "Runtime Config Chain",
		Symbol: "RTC", NativeCoinID: &coinID, IsActive: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "Runtime Config Network", Symbol: "RTC",
		Network: models.BlockchainNetwork("RUNTIME_CONFIG_" + strings.ToUpper(uuid.NewString()[:8])),
	}).Error; err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(
		`[{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`,
		assetID,
	)
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 1, Manifest: datatypes.JSON([]byte(manifest)),
		ContentHash: "runtime-config-" + uuid.NewString(), CreatedBy: "runtime-config-test",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	decimals := 18
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: blockchainID,
		AssetKey: "native", Standard: models.AssetStandardNative,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity: datatypes.JSON([]byte(`{"kind":"native"}`)), RegisteredRevision: 1,
		CreatedAt: now,
		State:     models.ChainAssetStateActive, VerifiedPosition: new(int64), Verification: datatypes.JSON("{}"),
	}).Error; err != nil {
		t.Fatal(err)
	}
	return networkFixture{db: db, blockchainID: blockchainID}
}

func (fixture networkFixture) addPolicy(t *testing.T, required *int64, activation time.Time) {
	t.Helper()
	policyID := uuid.New()
	createdAt := time.Now().UTC().Truncate(time.Microsecond)
	if activation.Before(createdAt) {
		createdAt = activation
	}
	policy := models.ConfirmationPolicy{
		ID: policyID, BlockchainID: fixture.blockchainID, Version: 1,
		RequiredConfirmationCount: required,
		CreatedBy:                 "runtime-config-test", ChangeReason: "runtime preflight fixture",
		ActivatedAt: activation, CreatedAt: createdAt,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatal(err)
	}
	head := models.ConfirmationPolicyHead{
		BlockchainID: fixture.blockchainID, PolicyID: policyID, PolicyVersion: 1,
		CreatedAt: createdAt,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&head).Error; err != nil {
		t.Fatal(err)
	}
}

func TestLoadEVMRuntimeSnapshotRequiresAssetsAndActivePolicy(t *testing.T) {
	fixture := newNetworkFixture(t)
	if _, err := runtimeconfig.LoadEVMRuntimeSnapshot(context.Background(), fixture.db, fixture.blockchainID); err == nil ||
		!strings.Contains(err.Error(), "no currently active confirmation policy") {
		t.Fatalf("missing policy error = %v", err)
	}

	required := int64(19)
	fixture.addPolicy(t, &required, time.Now().UTC())
	snapshot, err := runtimeconfig.LoadEVMRuntimeSnapshot(context.Background(), fixture.db, fixture.blockchainID)
	if err != nil {
		t.Fatalf("load runtime configuration: %v", err)
	}
	if snapshot.Assets.Revision != 1 || snapshot.Policy.RequiredConfirmationCount == nil || *snapshot.Policy.RequiredConfirmationCount != 19 {
		t.Fatalf("runtime snapshot = %+v", snapshot)
	}
}

// The head names a version, not only a policy: an earlier version under the same id is not the network's count.
func TestLoadEVMRuntimeSnapshotReadsTheVersionTheHeadNames(t *testing.T) {
	fixture := newNetworkFixture(t)
	fixture.addPolicy(t, new(int64(19)), time.Now().UTC())
	version := testutil.NextVersionOfThePolicy(t, fixture.db, fixture.blockchainID, 7)
	snapshot, err := runtimeconfig.LoadEVMRuntimeSnapshot(context.Background(), fixture.db, fixture.blockchainID)
	if err != nil || snapshot.Policy.Version != version || *snapshot.Policy.RequiredConfirmationCount != 7 {
		t.Fatalf("policy = %+v (%v), want version %d's count of 7", snapshot.Policy, err, version)
	}
}

func TestLoadEVMRuntimeSnapshotHonorsCancelledContext(t *testing.T) {
	fixture := newNetworkFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runtimeconfig.LoadEVMRuntimeSnapshot(ctx, fixture.db, fixture.blockchainID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled load error = %v", err)
	}
}
