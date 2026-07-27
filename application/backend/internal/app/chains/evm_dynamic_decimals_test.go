package chains

import (
	"context"
	"strings"
	"testing"

	"fiatless/internal/chainsync/evm/provisioning"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestValidateDynamicNativeDecimals(t *testing.T) {
	tests := []struct {
		name              string
		runtimeDecimals   int
		tokenDecimals     *int
		canonicalDecimals int
		wantError         string
	}{
		{name: "all representations agree", runtimeDecimals: 18, tokenDecimals: intPtr(18), canonicalDecimals: 18},
		{name: "metadata is not v1", runtimeDecimals: 6, tokenDecimals: intPtr(6), canonicalDecimals: 6, wantError: "v1 requires 18"},
		{name: "legacy token disagrees", runtimeDecimals: 18, tokenDecimals: intPtr(6), canonicalDecimals: 18, wantError: "metadata=18 legacy_token=6"},
		{name: "canonical asset disagrees", runtimeDecimals: 18, tokenDecimals: intPtr(18), canonicalDecimals: 6, wantError: "canonical_asset=6"},
		{name: "legacy token is missing", runtimeDecimals: 18, canonicalDecimals: 18, wantError: "has 0 legacy native tokens"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			chain := dynamicDecimalsFixture(t, test.runtimeDecimals, test.tokenDecimals, test.canonicalDecimals)

			err := chain.validateDynamicNativeDecimals(context.Background())
			if test.wantError == "" {
				if err != nil {
					t.Fatalf("validate native decimals: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("validation error = %v, want substring %q", err, test.wantError)
			}
		})
	}
}

func dynamicDecimalsFixture(t *testing.T, runtimeDecimals int, tokenDecimals *int, canonicalDecimals int) *evmChain {
	t.Helper()
	const chainID int64 = 137

	db := testutil.NewPostgresDB(t)
	blockchainID := seedDynamicBindingNetwork(t, db, chainID)
	if tokenDecimals != nil {
		nativeCoinID := dynamicNativeCoinID(t, db, blockchainID)
		if err := db.Omit(clause.Associations).Create(&models.Token{
			ID: constants.DeriveTokenID(blockchainID, ""), CoinID: nativeCoinID,
			Type: models.TokenTypeNative, Name: "Polygon", Symbol: "POL",
			Decimals: *tokenDecimals, BlockchainID: blockchainID,
		}).Error; err != nil {
			t.Fatalf("create legacy native token: %v", err)
		}
	}
	if err := provisioning.SeedEVMCanonical(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, ChainID: chainID,
		NativeDecimals: canonicalDecimals, RequiredConfirmations: 12,
	}}, "dynamic-decimals-test"); err != nil {
		t.Fatalf("seed canonical EVM config: %v", err)
	}

	return &evmChain{
		deps: Deps{DB: db},
		dynamicRuntime: map[int64]dynamicEVMRuntime{
			chainID: {blockchainID: blockchainID, chainID: chainID, nativeDecimals: runtimeDecimals},
		},
	}
}

func dynamicNativeCoinID(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	var blockchain models.Blockchain
	if err := db.First(&blockchain, "id = ?", blockchainID).Error; err != nil {
		t.Fatalf("load dynamic blockchain: %v", err)
	}
	var logicalChain models.Chain
	if err := db.First(&logicalChain, "id = ?", blockchain.ChainID).Error; err != nil {
		t.Fatalf("load dynamic logical chain: %v", err)
	}
	if logicalChain.NativeCoinID == nil {
		t.Fatal("dynamic logical chain has no native coin")
	}
	return *logicalChain.NativeCoinID
}

func intPtr(value int) *int { return &value }
