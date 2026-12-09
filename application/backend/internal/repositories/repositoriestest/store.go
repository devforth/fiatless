package repositoriestest

import (
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func NewExternalStore(t *testing.T, db *gorm.DB, enabledNetworkIDs ...uuid.UUID) *repositories.SQLExternalAPIStore {
	t.Helper()
	capabilities := make(map[uuid.UUID]string, len(enabledNetworkIDs))
	for _, networkID := range enabledNetworkIDs {
		var chainCode string
		if err := db.Table("blockchains AS blockchain").
			Select("chain.code").
			Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
			Where("blockchain.id = ?", networkID).
			Scan(&chainCode).Error; err != nil {
			t.Fatalf("resolve test wallet capability: %v", err)
		}
		switch chainCode {
		case "bitcoin":
			capabilities[networkID] = "p2tr"
		case "ethereum", "bsc":
			capabilities[networkID] = "evm_hex"
		case "tron":
			capabilities[networkID] = "tron_base58check"
		case "solana":
			capabilities[networkID] = "solana_base58"
		case "xrpl":
			capabilities[networkID] = "xrpl_classic"
		default:
			if strings.HasPrefix(chainCode, "evm-") {
				capabilities[networkID] = "evm_hex"
			} else {
				t.Fatalf("no test wallet capability for chain %q", chainCode)
			}
		}
	}
	return NewExternalStoreWithCapabilities(t, db, capabilities, enabledNetworkIDs...)
}

// Each network in addressTypes issues addresses of its type through testutil.DepositAddresses.
func AddressSources(addressTypes map[uuid.UUID]string) map[uuid.UUID]repositories.DepositAddressSource {
	sources := make(map[uuid.UUID]repositories.DepositAddressSource, len(addressTypes))
	for networkID, addressType := range addressTypes {
		sources[networkID] = repositories.DepositAddressSource{
			AddressType: addressType, Create: testutil.DepositAddresses(networkID, "test-"+addressType+"-"+networkID.String()[:8]+"-"),
		}
	}
	return sources
}

func NewExternalStoreWithCapabilities(t *testing.T, db *gorm.DB, addressTypes map[uuid.UUID]string, enabledNetworkIDs ...uuid.UUID) *repositories.SQLExternalAPIStore {
	t.Helper()
	store, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(db), enabledNetworkIDs, AddressSources(addressTypes),
		RuntimeAssetCapabilities(t, db, enabledNetworkIDs),
	)
	if err != nil {
		t.Fatalf("construct external API store with capabilities: %v", err)
	}
	return store
}

func RuntimeAssetCapabilities(t *testing.T, db *gorm.DB, networkIDs []uuid.UUID) []repositories.RuntimeAssetCapability {
	t.Helper()
	if len(networkIDs) == 0 {
		return nil
	}
	var assets []struct {
		NetworkID uuid.UUID
		Standard  models.AssetStandard
		AssetKeys string
	}
	if err := db.Table("chain_assets").
		Select("blockchain_id AS network_id, standard, string_agg(asset_key, ',') AS asset_keys").
		Where("blockchain_id IN ?", networkIDs).
		Group("blockchain_id, standard").
		Scan(&assets).Error; err != nil {
		t.Fatalf("resolve test runtime asset capabilities: %v", err)
	}
	capabilities := make([]repositories.RuntimeAssetCapability, 0, len(assets))
	for _, asset := range assets {
		capabilities = append(capabilities, repositories.RuntimeAssetCapability{
			NetworkID:         asset.NetworkID,
			Standard:          asset.Standard,
			DepositEnabled:    true,
			WithdrawalEnabled: true,
			SweepEnabled:      true,
			SweepAssetKeys:    func() []string { return strings.Split(asset.AssetKeys, ",") },
		})
	}
	return capabilities
}

func ExternalClaim(label string) repositories.IdempotencyClaim {
	hash := sha256.Sum256([]byte(label))
	return repositories.IdempotencyClaim{
		Key: label, Operation: "POST /api/v1/test", RequestHash: hash,
		ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}
}

func CreationParams(network, asset uuid.UUID, externalID string) repositories.CreateDepositWalletParams {
	return repositories.CreateDepositWalletParams{
		NetworkID: network, ExternalID: externalID, AssetIDs: []uuid.UUID{asset}, RequestedBy: "creation-test",
	}
}
