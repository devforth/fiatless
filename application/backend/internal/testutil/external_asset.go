package testutil

import (
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ExternalAssetFixture struct {
	NetworkID uuid.UUID
	AssetID   uuid.UUID
	CoinID    uuid.UUID
}

func SeedExternalAssetFixture(t *testing.T, db *gorm.DB, chainCode string, decimals *int, amountModel ledger.AmountModel) ExternalAssetFixture {
	t.Helper()

	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "external-" + uuid.NewString(), Name: "External asset", Symbol: "EXT",
	}).Error; err != nil {
		t.Fatalf("seed external coin: %v", err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: chainCode, Name: chainCode, Symbol: "EXT", NativeCoinID: &coinID, IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed external chain: %v", err)
	}
	networkID := uuid.New()
	network := models.BlockchainNetwork("EXTERNAL_TEST")
	switch chainCode {
	case "bitcoin":
		network = models.BlockchainNetwork(models.BitcoinSignet)
	case "ethereum":
		network = models.BlockchainNetwork(models.EthereumTestnetSepolia)
	case "bsc":
		network = models.BlockchainNetwork(models.BSCTestnet)
	case "tron":
		network = models.BlockchainNetwork(models.TronTestnetNile)
	case "solana":
		network = models.BlockchainNetwork(models.SolanaDevnet)
	case "xrpl":
		network = models.BlockchainNetwork(models.XRPLTestnet)
	}
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: networkID, ChainID: chainID, Name: chainCode + " test", Symbol: "EXT", Network: network,
	}).Error; err != nil {
		t.Fatalf("seed external network: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: networkID,
		Revision:     1,
		Manifest:     datatypes.JSON([]byte(`[]`)),
		ContentHash:  "sha256:external-" + networkID.String(),
		CreatedBy:    "external-api-test",
		ActivatedAt:  time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("seed external allowlist: %v", err)
	}
	assetID := uuid.New()
	assetKey := "native"
	standard := models.AssetStandardNative
	identity := datatypes.JSON([]byte(`{"kind":"native"}`))
	if amountModel == ledger.AmountModelXRPLDecimal {
		assetKey = "xrpl:USD:rExternalIssuer"
		standard = models.AssetStandardXRPLIssued
		identity = datatypes.JSON([]byte(`{"currency":"USD","issuer":"rExternalIssuer"}`))
	}
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: networkID, AssetKey: assetKey,
		Standard: standard, AmountModel: amountModel, Decimals: decimals,
		Identity: identity, RegisteredRevision: 1,
		State: models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
		VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed external canonical asset: %v", err)
	}
	return ExternalAssetFixture{NetworkID: networkID, AssetID: assetID, CoinID: coinID}
}
