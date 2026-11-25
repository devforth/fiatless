package repositories_test

import (
	"context"
	"errors"
	"testing"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestExternalAPIRuntimeAssetCapabilitiesFailClosedForEveryStandard(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)
	assets := seedRuntimeCapabilityStandards(t, db, fixture)

	store, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(db),
		[]uuid.UUID{fixture.NetworkID},
		map[uuid.UUID]string{fixture.NetworkID: "evm_hex"},
		[]repositories.RuntimeAssetCapability{
			{
				NetworkID: fixture.NetworkID, Standard: models.AssetStandardNative,
				AllowlistRevision: 1, DepositEnabled: true, WithdrawalEnabled: true,
			},
			{
				NetworkID: fixture.NetworkID, Standard: models.AssetStandardEVMERC20,
				AllowlistRevision: 1, DepositEnabled: true, WithdrawalEnabled: true,
			},
		},
	)
	if err != nil {
		t.Fatalf("construct runtime-gated external API store: %v", err)
	}

	listed, err := store.ListAssets(
		context.Background(),
		repositories.AssetListQuery{Limit: 100},
	)
	if err != nil {
		t.Fatalf("list runtime-gated assets: %v", err)
	}
	if len(listed) != len(assets) {
		t.Fatalf("listed assets = %d, want %d", len(listed), len(assets))
	}
	for _, asset := range listed {
		switch asset.Standard {
		case models.AssetStandardNative, models.AssetStandardEVMERC20:
			if !asset.DepositEnabled || !asset.WithdrawEnabled || asset.SweepEnabled {
				t.Fatalf("supported %s capabilities = deposit:%t withdraw:%t sweep:%t",
					asset.Standard, asset.DepositEnabled, asset.WithdrawEnabled, asset.SweepEnabled)
			}
		default:
			if asset.DepositEnabled || asset.WithdrawEnabled || asset.SweepEnabled {
				t.Fatalf("unsupported %s capability leaked = deposit:%t withdraw:%t sweep:%t",
					asset.Standard, asset.DepositEnabled, asset.WithdrawEnabled, asset.SweepEnabled)
			}
		}
	}

	for standard, assetID := range assets {
		if standard == models.AssetStandardNative || standard == models.AssetStandardEVMERC20 {
			continue
		}
		before := commandArtifactCounts(t, db)
		_, err := store.CreateQueuedDepositWallet(
			context.Background(),
			externalClaim("runtime-rejected-wallet-"+string(standard)+"-"+uuid.NewString()),
			repositories.CreateDepositWalletParams{
				NetworkID: fixture.NetworkID, ExternalID: "runtime-rejected-" + string(standard),
				AssetIDs: []uuid.UUID{assetID}, RequestedBy: "runtime-capability-test",
			},
		)
		if !errors.Is(err, repositories.ErrAssetUnavailable) {
			t.Fatalf("%s deposit error = %v, want ErrAssetUnavailable", standard, err)
		}
		assertCommandArtifactCounts(t, db, before)

		before = commandArtifactCounts(t, db)
		_, err = store.CreateQueuedWithdrawal(
			context.Background(),
			externalClaim("runtime-rejected-withdrawal-"+string(standard)+"-"+uuid.NewString()),
			repositories.CreateWithdrawalParams{
				AssetID: assetID, Amount: testutil.MustParseExactAmount("1"),
				DestinationAddress: "0x52908400098527886E0F7030069857D2E4169EE7",
				DestinationType:    "address", FeePolicy: "normal",
				RequestedBy: "runtime-capability-test",
			},
		)
		if !errors.Is(err, repositories.ErrAssetUnavailable) {
			t.Fatalf("%s withdrawal error = %v, want ErrAssetUnavailable", standard, err)
		}
		assertCommandArtifactCounts(t, db, before)
	}

	before := commandArtifactCounts(t, db)
	_, err = store.CreateQueuedDepositWallet(
		context.Background(),
		externalClaim("runtime-empty-assets-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: fixture.NetworkID, ExternalID: "empty-assets",
			RequestedBy: "runtime-capability-test",
		},
	)
	if !errors.Is(err, repositories.ErrExternalAPIInvalid) {
		t.Fatalf("empty deposit asset set error = %v, want ErrExternalAPIInvalid", err)
	}
	assertCommandArtifactCounts(t, db, before)
}

func TestExternalAPIRuntimeDisablePreservesCompletedIdempotencyReplay(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)
	runtime := []repositories.RuntimeAssetCapability{{
		NetworkID: fixture.NetworkID, Standard: models.AssetStandardNative,
		AllowlistRevision: 1, DepositEnabled: true, WithdrawalEnabled: true,
	}}
	enabled, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(db),
		[]uuid.UUID{fixture.NetworkID},
		map[uuid.UUID]string{fixture.NetworkID: "evm_hex"},
		runtime,
	)
	if err != nil {
		t.Fatal(err)
	}

	walletClaim := externalClaim("runtime-disable-wallet-" + uuid.NewString())
	walletParams := repositories.CreateDepositWalletParams{
		NetworkID: fixture.NetworkID, ExternalID: "runtime-disable-replay",
		AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "runtime-capability-test",
	}
	wallet, err := enabled.CreateQueuedDepositWallet(
		context.Background(), walletClaim, walletParams,
	)
	if err != nil {
		t.Fatalf("create wallet before runtime disable: %v", err)
	}

	withdrawalClaim := externalClaim("runtime-disable-withdrawal-" + uuid.NewString())
	withdrawalParams := repositories.CreateWithdrawalParams{
		AssetID: fixture.AssetID, Amount: testutil.MustParseExactAmount("1"),
		DestinationAddress: "0x52908400098527886E0F7030069857D2E4169EE7",
		DestinationType:    "address", FeePolicy: "normal",
		RequestedBy: "runtime-capability-test",
	}
	withdrawal, err := enabled.CreateQueuedWithdrawal(
		context.Background(), withdrawalClaim, withdrawalParams,
	)
	if err != nil {
		t.Fatalf("create withdrawal before runtime disable: %v", err)
	}
	before := commandArtifactCounts(t, db)

	disabled, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(db),
		[]uuid.UUID{fixture.NetworkID},
		map[uuid.UUID]string{fixture.NetworkID: "evm_hex"},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	walletReplay, err := disabled.CreateQueuedDepositWallet(
		context.Background(), walletClaim, walletParams,
	)
	if err != nil || !walletReplay.Replayed || walletReplay.ResourceID != wallet.ResourceID {
		t.Fatalf("wallet replay after runtime disable = %#v, %v", walletReplay, err)
	}
	withdrawalReplay, err := disabled.CreateQueuedWithdrawal(
		context.Background(), withdrawalClaim, withdrawalParams,
	)
	if err != nil || !withdrawalReplay.Replayed || withdrawalReplay.ResourceID != withdrawal.ResourceID {
		t.Fatalf("withdrawal replay after runtime disable = %#v, %v", withdrawalReplay, err)
	}
	assertCommandArtifactCounts(t, db, before)
}

func TestExternalAPIRefusesAnAssetPastThePinnedAllowlistRevision(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)

	if err := db.Exec(`
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash,
			created_by, activated_at, created_at
		) VALUES (?, 2, '[]'::jsonb, 0, 'sha256:revision-gate', 'revision-gate-test',
			clock_timestamp(), clock_timestamp())
	`, fixture.NetworkID).Error; err != nil {
		t.Fatalf("publish the superseding revision: %v", err)
	}
	if err := db.Exec(`
		UPDATE chain_asset_states SET allowlist_revision = 2, updated_at = clock_timestamp()
		 WHERE chain_asset_id = ?`, fixture.AssetID).Error; err != nil {
		t.Fatalf("adopt the superseding revision: %v", err)
	}
	store, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(db),
		[]uuid.UUID{fixture.NetworkID},
		map[uuid.UUID]string{fixture.NetworkID: "evm_hex"},
		[]repositories.RuntimeAssetCapability{{
			NetworkID: fixture.NetworkID, Standard: models.AssetStandardNative,
			AllowlistRevision: 1, DepositEnabled: true, WithdrawalEnabled: true,
		}},
	)
	if err != nil {
		t.Fatalf("construct the pinned external API store: %v", err)
	}

	before := commandArtifactCounts(t, db)
	_, err = store.CreateQueuedDepositWallet(
		context.Background(),
		externalClaim("stale-revision-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: fixture.NetworkID, ExternalID: "stale-revision",
			AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "revision-gate-test",
		})
	if !errors.Is(err, repositories.ErrAssetUnavailable) {
		t.Fatalf("deposit at a superseded revision = %v, want ErrAssetUnavailable", err)
	}
	_, err = store.CreateQueuedWithdrawal(
		context.Background(),
		externalClaim("stale-revision-withdrawal-"+uuid.NewString()),
		repositories.CreateWithdrawalParams{
			AssetID: fixture.AssetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: "0x52908400098527886E0F7030069857D2E4169EE7",
			DestinationType:    "address", FeePolicy: "normal",
			RequestedBy: "revision-gate-test",
		})
	if !errors.Is(err, repositories.ErrAssetUnavailable) {
		t.Fatalf("withdrawal at a superseded revision = %v, want ErrAssetUnavailable", err)
	}
	assertCommandArtifactCounts(t, db, before)

	pinned, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(db),
		[]uuid.UUID{fixture.NetworkID},
		map[uuid.UUID]string{fixture.NetworkID: "evm_hex"},
		[]repositories.RuntimeAssetCapability{{
			NetworkID: fixture.NetworkID, Standard: models.AssetStandardNative,
			AllowlistRevision: 2, DepositEnabled: true, WithdrawalEnabled: true,
		}},
	)
	if err != nil {
		t.Fatalf("construct the restarted external API store: %v", err)
	}
	if _, err := pinned.CreateQueuedDepositWallet(
		context.Background(),
		externalClaim("current-revision-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: fixture.NetworkID, ExternalID: "current-revision",
			AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "revision-gate-test",
		}); err != nil {
		t.Fatalf("a store pinned to the asset's own revision refused it: %v", err)
	}

	if _, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(db),
		[]uuid.UUID{fixture.NetworkID},
		map[uuid.UUID]string{fixture.NetworkID: "evm_hex"},
		[]repositories.RuntimeAssetCapability{{
			NetworkID: fixture.NetworkID, Standard: models.AssetStandardNative,
			DepositEnabled: true,
		}},
	); err == nil {
		t.Fatal("a runtime capability with no pinned allowlist revision was accepted")
	}
}

func seedRuntimeCapabilityStandards(
	t *testing.T,
	db *gorm.DB,
	fixture externalAssetFixture,
) map[models.AssetStandard]uuid.UUID {
	t.Helper()
	assets := map[models.AssetStandard]uuid.UUID{
		models.AssetStandardNative: fixture.AssetID,
	}
	for _, standard := range []models.AssetStandard{
		models.AssetStandardEVMERC20,
		models.AssetStandardTronTRC10,
		models.AssetStandardTronTRC20,
		models.AssetStandardSolanaSPL,
		models.AssetStandardSolanaToken2022,
		models.AssetStandardXRPLIssued,
	} {
		assetID := uuid.New()
		decimals := durablePtr(6)
		amountModel := ledger.AmountModelAtomicInteger
		identity := datatypes.JSON([]byte(`{"fixture":"runtime-capability"}`))
		assetKey := "runtime-test:" + string(standard)
		if standard == models.AssetStandardXRPLIssued {
			decimals = nil
			amountModel = ledger.AmountModelXRPLDecimal
			identity = datatypes.JSON([]byte(
				`{"currency":"USD","issuer":"` + xrplRuntimeCapabilityIssuer + `"}`))
			approveXRPLIssuerForFixture(t, db, fixture.NetworkID, xrplRuntimeCapabilityIssuer)
			assetKey = "xrpl:USD:" + xrplRuntimeCapabilityIssuer
		}
		if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
			ID: assetID, CoinID: fixture.CoinID, BlockchainID: fixture.NetworkID,
			AssetKey: assetKey, Standard: standard,
			AmountModel: amountModel, Decimals: decimals,
			Identity:           identity,
			RegisteredRevision: 1,
		}).Error; err != nil {
			t.Fatalf("seed %s runtime-capability asset: %v", standard, err)
		}
		verifiedPosition := int64(1)
		if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
			ChainAssetID: assetID, BlockchainID: fixture.NetworkID,
			State: models.ChainAssetStateActive, DepositEnabled: true,
			WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
			VerifiedPosition: &verifiedPosition,
			Verification:     datatypes.JSON([]byte(`{"fixture":true}`)),
		}).Error; err != nil {
			t.Fatalf("seed %s runtime-capability state: %v", standard, err)
		}
		assets[standard] = assetID
	}
	return assets
}

type externalCommandArtifactCounts map[string]int64

func commandArtifactCounts(t *testing.T, db *gorm.DB) externalCommandArtifactCounts {
	t.Helper()
	counts := make(externalCommandArtifactCounts)
	for _, table := range []string{
		"deposit_wallets",
		"deposit_wallet_requested_assets",
		"withdrawals",
		"withdrawal_reservations",
		"project_asset_postings",
		"evm_nonce_allocations",
		"signed_transaction_intents",
		"outbound_broadcast_attempts",
		"outbound_reconciliation_cases",
		"outbound_canonical_reorg_cases",
		"audit_events",
		"history_backfill_jobs",
		"history_backfill_job_assets",
		"idempotency_keys",
		"outbox_events",
	} {
		var count int64
		if err := db.Table(table).Count(&count).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		counts[table] = count
	}
	return counts
}

func assertCommandArtifactCounts(t *testing.T, db *gorm.DB, want externalCommandArtifactCounts) {
	t.Helper()
	got := commandArtifactCounts(t, db)
	for table, count := range want {
		if got[table] != count {
			t.Fatalf("%s artifacts changed from %d to %d", table, count, got[table])
		}
	}
}

const xrplRuntimeCapabilityIssuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

func approveXRPLIssuerForFixture(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, issuer string,
) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO xrpl_supported_issuers (
			blockchain_id, issuer_address, requires_authorization,
			approved_by, reason, created_at
		) VALUES (?, ?, false, 'runtime-capability-fixture', 'fixture', now())
		ON CONFLICT DO NOTHING
	`, networkID, issuer).Error; err != nil {
		t.Fatalf("approve the fixture's XRPL issuer: %v", err)
	}
}

// Both assets are active, sweep-enabled and on the pinned revision; only the composed policy differs.
func TestThePublishedSweepCapabilityIsAssetExactNotStandardExact(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)

	const policedKey = "runtime-test:policed-erc20"
	const unpolicedKey = "runtime-test:unpoliced-erc20"
	for _, assetKey := range []string{policedKey, unpolicedKey} {
		seedSweepEnabledERC20(t, db, fixture, assetKey)
	}

	store, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(db),
		[]uuid.UUID{fixture.NetworkID},
		map[uuid.UUID]string{fixture.NetworkID: "evm_hex"},
		[]repositories.RuntimeAssetCapability{{
			NetworkID: fixture.NetworkID, Standard: models.AssetStandardEVMERC20,
			AllowlistRevision: 1, DepositEnabled: true, WithdrawalEnabled: true,
			SweepEnabled:   true,
			SweepAssetKeys: func() []string { return []string{policedKey} },
		}},
	)
	if err != nil {
		t.Fatalf("construct runtime-gated external API store: %v", err)
	}

	listed, err := store.ListAssets(
		context.Background(),
		repositories.AssetListQuery{Limit: 100},
	)
	if err != nil {
		t.Fatalf("list runtime-gated assets: %v", err)
	}

	seen := map[string]bool{}
	for _, asset := range listed {
		switch asset.AssetKey {
		case policedKey:
			seen[policedKey] = true
			if !asset.SweepEnabled {
				t.Error("the asset the policy names does not advertise consolidation; " +
					"the capability is refusing what this deployment can actually do")
			}
		case unpolicedKey:
			seen[unpolicedKey] = true
			if asset.SweepEnabled {
				t.Error("an asset no composed policy names advertises consolidation. " +
					"The planner resolves no policy for it and skips it in silence, so " +
					"its deposits would never reach the treasury withdrawals spend.")
			}
			if !asset.DepositEnabled || !asset.WithdrawEnabled {
				t.Errorf("narrowing the sweep capability also withdrew deposit/withdrawal "+
					"on %s: deposit=%t withdraw=%t",
					asset.AssetKey, asset.DepositEnabled, asset.WithdrawEnabled)
			}
		}
	}
	if !seen[policedKey] || !seen[unpolicedKey] {
		t.Fatalf("the listing did not return both assets: %+v", seen)
	}
}

func seedSweepEnabledERC20(
	t *testing.T, db *gorm.DB, fixture externalAssetFixture, assetKey string,
) {
	t.Helper()
	assetID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: fixture.CoinID, BlockchainID: fixture.NetworkID,
		AssetKey: assetKey, Standard: models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: durablePtr(6),
		Identity:           datatypes.JSON([]byte(`{"fixture":"asset-exact"}`)),
		RegisteredRevision: 1,
	}).Error; err != nil {
		t.Fatalf("seed %s: %v", assetKey, err)
	}
	verifiedPosition := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: fixture.NetworkID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
		VerifiedPosition: &verifiedPosition,
		Verification:     datatypes.JSON([]byte(`{"fixture":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed %s state: %v", assetKey, err)
	}
}
