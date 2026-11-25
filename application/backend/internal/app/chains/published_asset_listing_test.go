package chains

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"fiatless/internal/assets"
	"fiatless/internal/constants"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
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
		  FROM chain_asset_states WHERE chain_asset_id = ?
	`, assetID).Scan(&stored).Error; err != nil {
		t.Fatalf("read the persisted asset capabilities: %v", err)
	}
	if stored.DepositEnabled != deposit || stored.WithdrawEnabled != withdraw {
		t.Fatalf("persisted capabilities = deposit:%t withdraw:%t, want deposit:%t "+
			"withdraw:%t — the fixture no longer sets up the override this test exists for",
			stored.DepositEnabled, stored.WithdrawEnabled, deposit, withdraw)
	}
}

// The withdraw: true assertion keeps this non-vacuous: a store publishing nothing fails it.
func TestThePublishedListingNeverAdvertisesAnXRPLIssuedDeposit(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	nodeURL := xrplSweepTestNode(t)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)

	running := provisionedXRPLChain(t, db, nodeURL, nil)

	admitted := admitIssuedCurrency(t, db, networkID, "USD")
	if _, err := ops.EnableAsset(context.Background(), db, ops.EnableAssetRequest{
		BlockchainID: networkID, ChainAssetID: admitted.ChainAssetID,
		Deposit: true, Withdraw: true,
		Operator: "published-listing-test", Reason: "fixture",
		VerificationSource: "test",
	}); err != nil {
		t.Fatalf("enable the admitted issued currency: %v", err)
	}
	requireStoredAssetCapabilities(t, db, admitted.ChainAssetID, true, true)

	// Admission moves every asset to a new revision this process's scanner has not adopted yet.
	pinned := capabilityFor(t, running, models.AssetStandardNative).AllowlistRevision
	for standard, record := range listPublishedAssetCapabilities(t, storeFor(t, db, running)) {
		if record.DepositEnabled || record.WithdrawEnabled || record.SweepEnabled {
			t.Fatalf("a process pinned to allowlist revision %d still advertised %s at "+
				"revision %d as deposit:%t withdraw:%t sweep:%t",
				pinned, standard, record.AllowlistRevision,
				record.DepositEnabled, record.WithdrawEnabled, record.SweepEnabled)
		}
	}

	restarted := provisionedXRPLChain(t, db, nodeURL, nil)
	published := listPublishedAssetCapabilities(t, storeFor(t, db, restarted))

	native, listed := published[models.AssetStandardNative]
	if !listed {
		t.Fatal("the public listing published no native XRP asset at all")
	}
	if !native.DepositEnabled {
		t.Fatal("the restarted deployment advertises no XRP deposit; the issued " +
			"assertions below would then pass against a listing that publishes nothing")
	}

	issued, listed := published[models.AssetStandardXRPLIssued]
	if !listed {
		t.Fatal("the enabled issued currency is missing from the public listing")
	}
	if issued.DepositEnabled {
		t.Fatal("GET /api/v1/assets advertised an XRPL issued deposit; the merchant " +
			"would be handed an address every payment to it is rejected at, because " +
			"no trust line exists and nothing in this process creates one")
	}
	if !issued.WithdrawEnabled {
		t.Fatal("the published issued capability offers no withdrawal either, so the " +
			"deposit assertion above proves nothing about the trust line")
	}
}

const splListingMint = "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"

// Scope: the chain module is a struct literal (no Solana RPC fake here); only the published value is proved.
func TestThePublishedListingNeverAdvertisesASolanaSPLDeposit(t *testing.T) {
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
	if spl.DepositEnabled {
		t.Fatal("GET /api/v1/assets advertised an SPL deposit; the merchant would be " +
			"handed an owner address with no associated token account for the mint, " +
			"and the cluster rejects every transfer to it")
	}
	if !spl.WithdrawEnabled {
		t.Fatal("the published SPL capability offers no withdrawal either, so the " +
			"deposit assertion above proves nothing about the token account")
	}
	if _, advertised := published[models.AssetStandardSolanaToken2022]; advertised {
		t.Fatal("Token-2022 appears in the public listing before R6 completed its profile")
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
	}).Error; err != nil {
		t.Fatalf("seed the SPL asset: %v", err)
	}
	verifiedPosition := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: networkID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: admissionRevision,
		VerifiedPosition: &verifiedPosition,
		Verification:     datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed the SPL asset state: %v", err)
	}
	return assetID
}
