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

// # Why these tests read the LISTING and not the chain struct
//
// R0's first item is a promise the API makes to a merchant, and
// `GET /api/v1/assets` is the only place it makes one: every other capability
// surface is a refusal, visible only to a caller who already tried. The public
// handler serialises SQLExternalAPIStore.ListAssets into `capabilities.deposit`
// unchanged (internal/routes/publicapi/types.go, toAssetResponse), so that
// record IS the published answer.
//
// Asserting `chain.PublicAssetCapabilities()` instead proves only that the chain
// module holds the right opinion. Between that opinion and the merchant sit
// CollectPublicAssetCapabilities, NewSQLExternalAPIStore's keying by
// (network, standard), and the intersection with the persisted
// chain_asset_states flags — three places where a `false` can be lost, and one
// of them (the intersection) reads a column an operator can set to true with one
// audited command. These tests seed exactly that: the database says the deposit
// is enabled, and the published listing must still say it is not.

// listPublishedAssetCapabilities returns what a merchant polling
// `GET /api/v1/assets` would be told, keyed by standard, built through the same
// two calls NewRouter makes.
func listPublishedAssetCapabilities(
	t *testing.T, store *repositories.SQLExternalAPIStore,
) map[models.AssetStandard]repositories.ExternalAssetRecord {
	t.Helper()
	records, err := store.ListAssets(
		context.Background(), admissionProjectID, repositories.AssetListQuery{Limit: 100})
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

// requireStoredAssetCapabilities asserts the DURABLE half of the intersection,
// so a listing that publishes `false` is known to be overriding a database that
// says `true` rather than agreeing with one that also says no.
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

// TestThePublishedListingNeverAdvertisesAnXRPLIssuedDeposit is R0 item 1 for
// XRPL, proved where the promise is actually made and through a real startup.
//
// An XRPL account cannot receive an IOU until it holds a trust line to that
// (currency, issuer), and nothing in this process creates one for a deposit
// wallet: allocation derives an address and stops. So the listing must not offer
// the deposit however the operator configured the asset — and the operator here
// configures it as hard as the audited command allows, enabling the asset with
// `deposit_enabled = true`.
//
// The withdrawal assertion is what keeps this non-vacuous. The same record has
// to publish `withdraw: true`, so a store that simply returned zero capabilities
// would fail — which is the shape the original bug took in reverse.
func TestThePublishedListingNeverAdvertisesAnXRPLIssuedDeposit(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	nodeURL := xrplSweepTestNode(t)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)

	// A real envconfig -> Init -> Provision, which seeds allowlist revision 1.
	running := provisionedXRPLChain(t, db, nodeURL, nil)

	// ── The operator admits an issued currency and enables its deposit ───────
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

	// ── The RUNNING process publishes nothing for the network ───────────────
	//
	// Admission adopts the superseding revision onto every chain_asset_states
	// row in the same transaction, so this process — pinned to revision 1 — can
	// decode none of them. Both money commands already refuse on exactly that
	// comparison; a listing that kept advertising deposits here would promise
	// addresses every subsequent request rejects.
	pinned := capabilityFor(t, running, models.AssetStandardNative).AllowlistRevision
	for standard, record := range listPublishedAssetCapabilities(t, storeFor(t, db, running)) {
		if record.DepositEnabled || record.WithdrawEnabled || record.SweepEnabled {
			t.Fatalf("a process pinned to allowlist revision %d still advertised %s at "+
				"revision %d as deposit:%t withdraw:%t sweep:%t",
				pinned, standard, record.AllowlistRevision,
				record.DepositEnabled, record.WithdrawEnabled, record.SweepEnabled)
		}
	}

	// ── One controlled restart pins the new revision ────────────────────────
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

// splListingMint is a valid 32-byte base58 Solana mint. The asset key, standard
// and identity are derived from it by the production identity builder rather
// than spelled out, so this fixture cannot drift from what admission writes.
const splListingMint = "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"

// TestThePublishedListingNeverAdvertisesASolanaSPLDeposit is the same proof for
// Solana, whose SPL balances live in associated token accounts that must exist
// and be rent-funded before a transfer can land. Nothing in this process creates
// one for a deposit wallet, so the advertised address would reject every payment.
//
// SCOPE: the chain module here is a struct literal, because this package has no
// fake for the Solana RPC surface canonical provisioning reads — the same gap
// public_asset_admission_test.go records against R0 item 5. What is proved is
// the PUBLISHED value: the database enables the SPL deposit and the listing a
// merchant reads still refuses it. What is not proved is that a real Solana
// startup produces this chain module; TestSolanaAdvertisesSPLExactlyAsFarAsThe-
// LaneReaches covers the mapping and no test yet covers the startup.
func TestThePublishedListingNeverAdvertisesASolanaSPLDeposit(t *testing.T) {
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

// seedSolanaSPLAsset admits one SPL asset with every persisted capability an
// operator can grant, at the same allowlist revision seedAdmissionNetwork wrote,
// so the only thing that can close its deposit is the runtime capability.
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
