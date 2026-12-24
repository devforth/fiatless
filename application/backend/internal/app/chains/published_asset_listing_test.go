package chains

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Asserts the published listing, not the chain module: three layers in between can lose a false.
func listPublishedAssetCapabilities(
	t *testing.T, store *repositories.SQLExternalAPIStore,
) map[models.AssetStandard]repositories.ExternalAssetRecord {
	t.Helper()
	records, err := store.ListAssets(
		context.Background(), repositories.AssetListQuery{Limit: 100})
	if err != nil {
		t.Fatalf("list the published assets: %v", err)
	}
	published := make(map[models.AssetStandard]repositories.ExternalAssetRecord, len(records))
	for _, record := range records {
		if incumbent, duplicate := published[record.Standard]; duplicate {
			t.Fatalf("two %s assets are listed (%s and %s); this fixture assumes one "+
				"per standard", record.Standard, incumbent.ID, record.ID)
		}
		published[record.Standard] = record
	}
	return published
}

// Proves the database says true, so a published false is an override, not agreement.
func requireStoredAssetCapabilities(
	t *testing.T, db *gorm.DB, assetID uuid.UUID, deposit, withdraw bool,
) {
	t.Helper()
	var stored struct {
		DepositEnabled  bool `gorm:"column:deposit_enabled"`
		WithdrawEnabled bool `gorm:"column:withdraw_enabled"`
	}
	if err := db.Raw(`
		SELECT deposit_enabled, withdraw_enabled
		  FROM chain_assets WHERE id = ?
	`, assetID).Scan(&stored).Error; err != nil {
		t.Fatalf("read the persisted asset capabilities: %v", err)
	}
	if stored.DepositEnabled != deposit || stored.WithdrawEnabled != withdraw {
		t.Fatalf("persisted capabilities = deposit:%t withdraw:%t, want deposit:%t "+
			"withdraw:%t — the fixture no longer sets up the override this test exists for",
			stored.DepositEnabled, stored.WithdrawEnabled, deposit, withdraw)
	}
}

const splListingMint = "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"

// Scope: the chain module is a struct literal (no Solana RPC fake here); only the published value is proved.
func TestThePublishedListingAdvertisesASolanaSPLDeposit(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	var solana admissionChain
	for _, candidate := range adversarialAdmissionMatrix() {
		if candidate.name == "solana" {
			solana = candidate
		}
	}
	if solana.networkID == uuid.Nil {
		t.Fatal("adversarialAdmissionMatrix no longer describes Solana")
	}
	seedAdmissionNetwork(t, db, solana)
	splAssetID := seedSolanaSPLAsset(t, db, solana.networkID)
	requireStoredAssetCapabilities(t, db, splAssetID, true, true)

	published := listPublishedAssetCapabilities(
		t, literalAPIStore(t, db, solana.addressType, solana.composed))

	native, listed := published[models.AssetStandardNative]
	if !listed || !native.DepositEnabled {
		t.Fatalf("the published listing offers no SOL deposit (listed=%t); the SPL "+
			"assertions below would pass against a listing that publishes nothing", listed)
	}

	spl, listed := published[models.AssetStandardSolanaSPL]
	if !listed {
		t.Fatal("the enabled SPL asset is missing from the public listing")
	}
	if !spl.DepositEnabled || !spl.WithdrawEnabled {
		t.Fatalf("GET /api/v1/assets publishes the enabled SPL asset with deposit=%t payout=%t, want both: the "+
			"payer's wallet opens the address's token account", spl.DepositEnabled, spl.WithdrawEnabled)
	}
	if _, advertised := published[models.AssetStandardSolanaToken2022]; advertised {
		t.Fatal("Token-2022 appears in the public listing before its profile was complete")
	}
}

// Every persisted capability granted, so only the runtime capability can close the deposit.
func seedSolanaSPLAsset(t *testing.T, db *gorm.DB, networkID uuid.UUID) uuid.UUID {
	t.Helper()

	asset, err := assets.NewSolanaFungible(
		string(assets.SolanaOriginalTokenProgram), splListingMint)
	if err != nil {
		t.Fatalf("build the SPL asset identity: %v", err)
	}
	var coinID uuid.UUID
	if err := db.Raw(`
		SELECT chain.native_coin_id FROM chains AS chain
		  JOIN blockchains AS blockchain ON blockchain.chain_id = chain.id
		 WHERE blockchain.id = ?`, networkID).Row().Scan(&coinID); err != nil {
		t.Fatalf("load the Solana native coin: %v", err)
	}
	assetID := uuid.New()
	decimals := 6
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: networkID,
		AssetKey: string(asset.Key()), Standard: models.AssetStandard(asset.Standard()),
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity: datatypes.JSON(asset.IdentityJSON()), RegisteredRevision: admissionRevision,
		State: models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
		VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed the SPL asset: %v", err)
	}
	return assetID
}
