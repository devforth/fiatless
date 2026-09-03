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
		defaultExternalProjectID,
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
			defaultExternalProjectID,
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
			defaultExternalProjectID,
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
		defaultExternalProjectID,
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
		context.Background(), defaultExternalProjectID, walletClaim, walletParams,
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
		context.Background(), defaultExternalProjectID, withdrawalClaim, withdrawalParams,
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
		context.Background(), defaultExternalProjectID, walletClaim, walletParams,
	)
	if err != nil || !walletReplay.Replayed || walletReplay.ResourceID != wallet.ResourceID {
		t.Fatalf("wallet replay after runtime disable = %#v, %v", walletReplay, err)
	}
	withdrawalReplay, err := disabled.CreateQueuedWithdrawal(
		context.Background(), defaultExternalProjectID, withdrawalClaim, withdrawalParams,
	)
	if err != nil || !withdrawalReplay.Replayed || withdrawalReplay.ResourceID != withdrawal.ResourceID {
		t.Fatalf("withdrawal replay after runtime disable = %#v, %v", withdrawalReplay, err)
	}
	assertCommandArtifactCounts(t, db, before)
}

// TestExternalAPIRefusesAnAssetPastThePinnedAllowlistRevision is the store half
// of R0's revision-exactness rule.
//
// Admitting an asset publishes a superseding allowlist revision and adopts it
// onto every chain_asset_states row on the network in the same transaction. A
// process that started before it has all four of its loaders — live, history,
// withdrawal, consolidation — pinned to the old one, and every downstream
// selector requires an item's revision to equal the newest activated one. So a
// deposit wallet handed out here is an address nothing in this process decodes,
// and a withdrawal created here is one no worker of this process can ever claim:
// it sits queued holding a reservation forever. Both are silent.
//
// The capability therefore carries the pinned revision and the store compares
// it, per asset, on both money commands.
func TestExternalAPIRefusesAnAssetPastThePinnedAllowlistRevision(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)

	// A second revision is published and adopted, exactly as admitting an asset
	// does: the revision row first (chain_asset_states carries a foreign key
	// into it), then every asset state on the network moves onto it.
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
		context.Background(), defaultExternalProjectID,
		externalClaim("stale-revision-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: fixture.NetworkID, ExternalID: "stale-revision",
			AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "revision-gate-test",
		})
	if !errors.Is(err, repositories.ErrAssetUnavailable) {
		t.Fatalf("deposit at a superseded revision = %v, want ErrAssetUnavailable", err)
	}
	_, err = store.CreateQueuedWithdrawal(
		context.Background(), defaultExternalProjectID,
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

	// The same store, pinned to the revision the asset is actually at, admits
	// both. Without this half the gate would be indistinguishable from a
	// capability that can never open.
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
		context.Background(), defaultExternalProjectID,
		externalClaim("current-revision-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: fixture.NetworkID, ExternalID: "current-revision",
			AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "revision-gate-test",
		}); err != nil {
		t.Fatalf("a store pinned to the asset's own revision refused it: %v", err)
	}

	// And a capability that names no revision is refused where it is built,
	// rather than silently closing the network at request time.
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
		models.AssetStandardLegacyContract,
	} {
		assetID := uuid.New()
		decimals := durablePtr(6)
		amountModel := ledger.AmountModelAtomicInteger
		identity := datatypes.JSON([]byte(`{"fixture":"runtime-capability"}`))
		assetKey := "runtime-test:" + string(standard)
		if standard == models.AssetStandardXRPLIssued {
			decimals = nil
			amountModel = ledger.AmountModelXRPLDecimal
			// An issued currency is the PAIR: migration 92 refuses a row that
			// names only a code, because two issuers' USD are different assets.
			identity = datatypes.JSON([]byte(
				`{"currency":"USD","issuer":"` + xrplRuntimeCapabilityIssuer + `"}`))
			approveXRPLIssuerForFixture(t, db, fixture.NetworkID, xrplRuntimeCapabilityIssuer)
			// The key spells the pair too: migration 92 refuses a key that does
			// not, so an asset cannot be found under a name that hides its
			// issuer.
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

// xrplRuntimeCapabilityIssuer is one fixed issuer for this fixture. Migration 92
// refuses an issued currency whose issuer this deployment has not approved, so
// the approval is part of seeding one rather than an extra step.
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

// TestThePublishedSweepCapabilityIsAssetExactNotStandardExact closes the window
// between `fiatless enable-asset -sweep` and the restart that refuses it.
//
// # The window
//
// Composition refuses a sweep gate no policy covers, on every family
// (refuseUnpolicedSweepAssets). That makes the disagreement unable to SURVIVE a
// restart. It does nothing about the time before one.
//
// AllowlistRevision already covers the other way in: admitting an asset moves
// every row on the network to a new revision, so a process pinned to the old one
// publishes nothing for any of them until it restarts. But `enable-asset -sweep`
// on an ALREADY admitted asset never touches the revision — only admission
// publishes one — so that fence does not fire, and a capability computed per
// STANDARD would advertise consolidation for a token this deployment's policy
// does not name.
//
// # Why it is worth a test rather than a comment
//
// The lane cannot perform what would be advertised. A sweep claim resolves its
// policy by {namespace, reference, asset_key} and skips an asset with no entry,
// silently, on every tick. So deposits for that asset sit in per-wallet addresses
// and never reach the treasury — and the treasury is what withdrawals spend.
//
// Both assets below are active, both carry sweep_enabled in the database, and
// both are on the pinned revision. The ONLY difference is whether the composed
// policy names them, which is exactly the difference that must decide it.
func TestThePublishedSweepCapabilityIsAssetExactNotStandardExact(t *testing.T) {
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
			SweepEnabled: true,
			// The composed policy names ONE of the two.
			SweepAssetKeys: []string{policedKey},
		}},
	)
	if err != nil {
		t.Fatalf("construct runtime-gated external API store: %v", err)
	}

	listed, err := store.ListAssets(
		context.Background(), defaultExternalProjectID,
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
			// The rest of the row must be untouched: this narrows SWEEP only, and a
			// change that also dropped deposits would take a working money path
			// offline to fix an advertising bug.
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

// seedSweepEnabledERC20 seeds one active ERC-20 with its sweep gate open on the
// pinned revision — the state `fiatless enable-asset -sweep` leaves behind.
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
