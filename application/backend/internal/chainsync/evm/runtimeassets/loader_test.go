package runtimeassets_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeassets"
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

type runtimeAssetNetwork struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	coinID       uuid.UUID
	nativeID     uuid.UUID
}

func newRuntimeAssetNetwork(t *testing.T) runtimeAssetNetwork {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID := uuid.New()
	chainID := uuid.New()
	blockchainID := uuid.New()
	nativeID := uuid.New()
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "runtime-assets-" + uuid.NewString(), Name: "Runtime Assets", Symbol: "RTA",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "runtime-chain-" + uuid.NewString(), Name: "Runtime Chain",
		Symbol: "RTA", NativeCoinID: &coinID, IsActive: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "Runtime Network", Symbol: "RTA",
		Network: models.BlockchainNetwork("RUNTIME_" + strings.ToUpper(uuid.NewString())),
	}).Error; err != nil {
		t.Fatal(err)
	}
	manifest := nativeManifest(nativeID, 18)
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 1, Manifest: datatypes.JSON([]byte(manifest)),
		ContentHash: "runtime-assets-1-" + uuid.NewString(), CreatedBy: "runtime-assets-test",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	decimals := 18
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: nativeID, CoinID: coinID, BlockchainID: blockchainID,
		AssetKey: "native", Standard: models.AssetStandardNative,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity: datatypes.JSON([]byte(`{"kind":"native"}`)), RegisteredRevision: 1,
		CreatedAt: now,
		State:     models.ChainAssetStateActive, VerifiedPosition: new(int64), Verification: datatypes.JSON("{}"),
	}).Error; err != nil {
		t.Fatal(err)
	}
	return runtimeAssetNetwork{db: db, blockchainID: blockchainID, coinID: coinID, nativeID: nativeID}
}

func nativeManifest(assetID uuid.UUID, decimals int) string {
	return fmt.Sprintf(
		`[{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":%d,"identity":{"kind":"native"}}]`,
		assetID, decimals,
	)
}

func (network runtimeAssetNetwork) addTokenRevision(t *testing.T, revision int64, manifestDecimals int) (uuid.UUID, string) {
	t.Helper()
	tokenID := uuid.New()
	contract := "0x" + strings.Repeat("12", 20)
	now := time.Now().UTC().Truncate(time.Microsecond)
	manifest := fmt.Sprintf(
		`[
			{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}},
			{"asset_id":"%s","asset_key":"evm:erc20:%s","standard":"evm_erc20","amount_model":"atomic_integer","decimals":%d,"identity":{"contract_address":"%s"}}
		]`,
		network.nativeID, tokenID, contract, manifestDecimals, contract,
	)
	if err := network.db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: network.blockchainID, Revision: revision,
		Manifest:    datatypes.JSON([]byte(manifest)),
		ContentHash: fmt.Sprintf("runtime-assets-%d-%s", revision, uuid.NewString()),
		CreatedBy:   "runtime-assets-test", ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	decimals := 6
	if err := network.db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: tokenID, CoinID: network.coinID, BlockchainID: network.blockchainID,
		AssetKey: "evm:erc20:" + contract, Standard: models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity:           datatypes.JSON([]byte(`{"contract_address":"` + contract + `"}`)),
		RegisteredRevision: revision, CreatedAt: now,
		State: models.ChainAssetStateActive, VerifiedPosition: new(int64), Verification: datatypes.JSON("{}"),
	}).Error; err != nil {
		t.Fatal(err)
	}
	return tokenID, contract
}

func TestLoadNewestImmutableEVMRuntimeSnapshot(t *testing.T) {
	network := newRuntimeAssetNetwork(t)
	tokenID, contract := network.addTokenRevision(t, 2, 6)

	snapshot, err := runtimeassets.Load(context.Background(), network.db, network.blockchainID)
	if err != nil {
		t.Fatalf("load runtime snapshot: %v", err)
	}
	if snapshot.Revision != 2 || snapshot.Native.ChainAssetID != network.nativeID || snapshot.Native.Decimals != 18 {
		t.Fatalf("native snapshot = %+v", snapshot)
	}
	if len(snapshot.Tokens) != 1 || snapshot.Tokens[contract].ChainAssetID != tokenID || snapshot.Tokens[contract].Decimals != 6 {
		t.Fatalf("token snapshot = %+v", snapshot.Tokens)
	}
	if _, err := snapshot.Decoder(); err != nil {
		t.Fatalf("build runtime decoder: %v", err)
	}
}

func TestLoadRejectsManifestAssetDrift(t *testing.T) {
	network := newRuntimeAssetNetwork(t)
	network.addTokenRevision(t, 2, 7) // persisted token decimals are 6

	_, err := runtimeassets.Load(context.Background(), network.db, network.blockchainID)
	if err == nil || !strings.Contains(err.Error(), "manifest differs") {
		t.Fatalf("manifest drift error = %v", err)
	}
}

func TestLoadRejectsEVMRevisionWithoutNativeAsset(t *testing.T) {
	network := newRuntimeAssetNetwork(t)
	tokenID := uuid.New()
	contract := "0x" + strings.Repeat("34", 20)
	now := time.Now().UTC().Truncate(time.Microsecond)
	manifest := fmt.Sprintf(
		`[{"asset_id":"%s","asset_key":"evm:erc20:%s","standard":"evm_erc20","amount_model":"atomic_integer","decimals":6,"identity":{"contract_address":"%s"}}]`,
		tokenID, contract, contract,
	)
	if err := network.db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: network.blockchainID, Revision: 2, Manifest: datatypes.JSON([]byte(manifest)),
		ContentHash: "runtime-assets-no-native-" + uuid.NewString(), CreatedBy: "runtime-assets-test",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	decimals := 6
	if err := network.db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: tokenID, CoinID: network.coinID, BlockchainID: network.blockchainID,
		AssetKey: "evm:erc20:" + contract, Standard: models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity:           datatypes.JSON([]byte(`{"contract_address":"` + contract + `"}`)),
		RegisteredRevision: 2, CreatedAt: now,
		State: models.ChainAssetStateActive, VerifiedPosition: new(int64), Verification: datatypes.JSON("{}"),
	}).Error; err != nil {
		t.Fatal(err)
	}
	_, err := runtimeassets.Load(context.Background(), network.db, network.blockchainID)
	if err == nil || !strings.Contains(err.Error(), "no native asset") {
		t.Fatalf("missing native error = %v", err)
	}
}
