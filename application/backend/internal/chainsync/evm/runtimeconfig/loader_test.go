package runtimeconfig_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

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
		ID: coinID, Code: "runtime-config-" + uuid.NewString(), Name: "Runtime Config", Symbol: "RTC", IsActive: true,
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
		BlockchainID: blockchainID, Revision: 1, Manifest: datatypes.JSON([]byte(manifest)), AssetCount: 1,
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
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	return networkFixture{db: db, blockchainID: blockchainID}
}

func (fixture networkFixture) addPolicy(
	t *testing.T,
	mode models.ConfirmationPolicyMode,
	required *int64,
	target *models.ConfirmationPhase,
	activation time.Time,
) {
	t.Helper()
	policyID := uuid.New()
	createdAt := time.Now().UTC().Truncate(time.Microsecond)
	if activation.Before(createdAt) {
		createdAt = activation
	}
	policy := models.ConfirmationPolicy{
		ID: policyID, BlockchainID: fixture.blockchainID, Version: 1, Mode: mode,
		RequiredConfirmationCount: required, TargetPhase: target,
		CreatedBy: "runtime-config-test", ChangeReason: "runtime preflight fixture",
		ActivatedAt: activation, CreatedAt: createdAt,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatal(err)
	}
	head := models.ConfirmationPolicyHead{
		BlockchainID: fixture.blockchainID, PolicyID: policyID, PolicyVersion: 1,
		ActivatedBy: "runtime-config-test", ActivationReason: "runtime preflight fixture",
		ActivatedAt: activation, CreatedAt: createdAt, UpdatedAt: createdAt,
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
	fixture.addPolicy(t, models.ConfirmationPolicyModeCount, &required, nil, time.Now().UTC())
	snapshot, err := runtimeconfig.LoadEVMRuntimeSnapshot(context.Background(), fixture.db, fixture.blockchainID)
	if err != nil {
		t.Fatalf("load runtime configuration: %v", err)
	}
	if snapshot.Assets.Revision != 1 || snapshot.Policy.Mode != models.ConfirmationPolicyModeCount ||
		snapshot.Policy.RequiredConfirmationCount == nil || *snapshot.Policy.RequiredConfirmationCount != 19 ||
		snapshot.Policy.RequireSafeTag() || snapshot.Policy.RequireFinalizedTag() {
		t.Fatalf("runtime snapshot = %+v", snapshot)
	}
}

func TestLoadEVMRuntimeSnapshotDerivesRequiredTag(t *testing.T) {
	tests := []struct {
		name             string
		mode             models.ConfirmationPolicyMode
		target           models.ConfirmationPhase
		requireSafe      bool
		requireFinalized bool
	}{
		{name: "safe", mode: models.ConfirmationPolicyModeSafeTag, target: models.ConfirmationPhaseSafe, requireSafe: true},
		{name: "finalized", mode: models.ConfirmationPolicyModeFinalizedTag, target: models.ConfirmationPhaseFinalized, requireFinalized: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newNetworkFixture(t)
			fixture.addPolicy(t, test.mode, nil, &test.target, time.Now().UTC())
			snapshot, err := runtimeconfig.LoadEVMRuntimeSnapshot(context.Background(), fixture.db, fixture.blockchainID)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.Policy.RequireSafeTag() != test.requireSafe ||
				snapshot.Policy.RequireFinalizedTag() != test.requireFinalized {
				t.Fatalf("tag requirements = safe:%v finalized:%v", snapshot.Policy.RequireSafeTag(), snapshot.Policy.RequireFinalizedTag())
			}
		})
	}
}

func TestLoadEVMRuntimeSnapshotRejectsFutureAndNonEVMPolicies(t *testing.T) {
	t.Run("future policy head", func(t *testing.T) {
		fixture := newNetworkFixture(t)
		required := int64(12)
		fixture.addPolicy(t, models.ConfirmationPolicyModeCount, &required, nil, time.Now().UTC().Add(time.Hour))
		_, err := runtimeconfig.LoadEVMRuntimeSnapshot(context.Background(), fixture.db, fixture.blockchainID)
		if err == nil || !strings.Contains(err.Error(), "no currently active confirmation policy") {
			t.Fatalf("future policy error = %v", err)
		}
	})

	t.Run("protocol foreign mode", func(t *testing.T) {
		fixture := newNetworkFixture(t)
		target := models.ConfirmationPhaseValidated
		fixture.addPolicy(t, models.ConfirmationPolicyModeValidated, nil, &target, time.Now().UTC())
		_, err := runtimeconfig.LoadEVMRuntimeSnapshot(context.Background(), fixture.db, fixture.blockchainID)
		if err == nil || !strings.Contains(err.Error(), "does not support confirmation policy mode") {
			t.Fatalf("foreign mode error = %v", err)
		}
	})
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
