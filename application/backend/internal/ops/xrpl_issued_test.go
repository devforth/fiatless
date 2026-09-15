package ops

import (
	"context"
	"fiatless/internal/testutil"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	xrplassets "fiatless/internal/chainsync/xrpl/runtimeassets"
	"fiatless/internal/models"
)

// Two real, checksum-valid XRPL classic addresses. They are DIFFERENT companies
// as far as this deployment is concerned, and every test below turns on that.
const (
	issuerAlpha = "r9cZA1mLK5R5Am25ArfXFmqgNwjZgnfk59"
	issuerBeta  = "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn"
)

// xrplNetwork provisions a canonical XRPL network with an ingested, unhalted
// checkpoint, through the real seeder rather than hand-written rows.
func xrplNetwork(t *testing.T, db *gorm.DB) (blockchainID uuid.UUID, coinCode string) {
	t.Helper()
	coinID, chainID := uuid.New(), uuid.New()
	blockchainID = uuid.New()
	suffix := blockchainID.String()[:8]
	coinCode = "xrp-" + suffix
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'XRP', 'XRP', true)`, coinID, coinCode)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'XRPL', 'XRP', ?, true)`, chainID, "xrpl-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'XRPL issued currency test', 'XRP', 'testnet')`, blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "xrpl", Reference: "1",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "xrpl issued currency test", VerificationSource: "test",
	}}, "xrpl-issued-test"); err != nil {
		t.Fatalf("provision the canonical XRPL configuration: %v", err)
	}

	hash := "0x" + strings.Repeat("ab", 32)
	blockID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, ?, NULL, now(), 'canonical', 'finalized', now(), now())`,
		blockID, blockchainID, hash)
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:xrpl:canonical:v1', 1, 1, 2, ?, ?, 1, ?, now(), now(),
			false, 0, now(), now())`,
		uuid.New(), blockchainID, blockID, hash, hash)
	return blockchainID, coinCode
}

func approveIssuer(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, issuer string) {
	t.Helper()
	if err := ApproveXRPLIssuer(context.Background(), db, ApproveXRPLIssuerRequest{
		BlockchainID: blockchainID, Issuer: issuer,
		Operator: "listing@example.com", Reason: "audited issuer",
	}); err != nil {
		t.Fatalf("approve issuer %s: %v", issuer, err)
	}
}

// TestAdmitAnXRPLIssuedCurrencyReachesTheDecoder.
//
// The whole point of the lane: an operator approves an issuer, admits its
// currency, and the runtime that the live scanner AND the history adapter both
// build from can key the resulting asset. The last assertion is the one that
// matters — AdmitCanonicalAsset proves the manifest loads with the binding its
// caller passed, and this proves that binding is the one the runtime uses, by
// loading through the runtime's own loader afterwards.
func TestAdmitAnXRPLIssuedCurrencyReachesTheDecoder(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := xrplNetwork(t, db)
	approveIssuer(t, db, blockchainID, issuerAlpha)

	admitted, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardXRPLIssued,
		Contract: "USD", Issuer: issuerAlpha, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant settles in this IOU",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}

	// The row must carry NO scale. A decimals here would make every consumer
	// scale an amount that has its own exponent.
	var row struct {
		AssetKey    string `gorm:"column:asset_key"`
		AmountModel string `gorm:"column:amount_model"`
		Decimals    *int   `gorm:"column:decimals"`
		Currency    string `gorm:"column:currency"`
		Issuer      string `gorm:"column:issuer"`
		Standard    string `gorm:"column:standard"`
	}
	if err := db.Raw(`
		SELECT asset_key, amount_model, decimals, standard,
		       identity ->> 'currency' AS currency, identity ->> 'issuer' AS issuer
		  FROM chain_assets WHERE id = ?`, admitted.ChainAssetID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Standard != "xrpl_issued" || row.AmountModel != "xrpl_decimal" || row.Decimals != nil {
		t.Fatalf("an issued currency must be xrpl_decimal with no scale, got %s/%s/%v",
			row.Standard, row.AmountModel, row.Decimals)
	}
	if want := "xrpl:USD:" + issuerAlpha; row.AssetKey != want {
		t.Fatalf("asset key = %q, want %q — the key IS the pair", row.AssetKey, want)
	}
	if row.Currency != "USD" || row.Issuer != issuerAlpha {
		t.Fatalf("identity = %s/%s, want USD/%s", row.Currency, row.Issuer, issuerAlpha)
	}

	snapshot, err := xrplassets.Load(context.Background(), db, blockchainID)
	if err != nil {
		t.Fatalf("the runtime cannot load the revision admission published: %v", err)
	}
	if len(snapshot.Issued) != 1 || snapshot.Issued[0].ChainAssetID != admitted.ChainAssetID ||
		snapshot.Issued[0].Currency != "USD" || snapshot.Issued[0].Issuer != issuerAlpha {
		t.Fatalf("the runtime bound %+v, want the admitted (USD, %s)", snapshot.Issued, issuerAlpha)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		t.Fatalf("build the decoder the scanner and the history adapter share: %v", err)
	}
	if got := decoder.IssuedAssetIDs()["xrpl:USD:"+issuerAlpha]; got != admitted.ChainAssetID {
		t.Fatalf("decoder keys %v for (USD, %s), want %v",
			got, issuerAlpha, admitted.ChainAssetID)
	}
}

// TestTwoIssuersOfOneCodeAreTwoAssets.
//
// Alpha's USD and Beta's USD are different companies' promises. If anything in
// admission keyed on the code alone, the second admission would be reported as
// already-admitted and Beta's holders would be credited out of Alpha's book.
func TestTwoIssuersOfOneCodeAreTwoAssets(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := xrplNetwork(t, db)
	approveIssuer(t, db, blockchainID, issuerAlpha)
	approveIssuer(t, db, blockchainID, issuerBeta)

	admit := func(issuer string) provisioning.AdmissionResult {
		t.Helper()
		result, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
			BlockchainID: blockchainID, Standard: models.AssetStandardXRPLIssued,
			Contract: "USD", Issuer: issuer, Coin: coinCode,
			Operator: "listing@example.com", Reason: "IOU",
		})
		if err != nil {
			t.Fatalf("admit %s: %v", issuer, err)
		}
		return result
	}
	alpha, beta := admit(issuerAlpha), admit(issuerBeta)
	if alpha.ChainAssetID == beta.ChainAssetID {
		t.Fatal("two issuers' USD collapsed onto one chain asset")
	}
	if beta.AlreadyAdmitted {
		t.Fatal("the second issuer's USD was treated as the first one, already admitted")
	}
	if beta.AssetCount != 3 {
		t.Fatalf("revision carries %d assets, want native + two USDs", beta.AssetCount)
	}

	snapshot, err := xrplassets.Load(context.Background(), db, blockchainID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	keys := map[uuid.UUID]string{}
	for _, issued := range snapshot.Issued {
		keys[issued.ChainAssetID] = issued.Issuer
	}
	if keys[alpha.ChainAssetID] != issuerAlpha || keys[beta.ChainAssetID] != issuerBeta {
		t.Fatalf("runtime bound %v, want each asset to its own issuer", keys)
	}
}

// TestAdmitRefusesAnUnapprovedXRPLIssuer proves the policy is enforced where the
// row is BORN. chain_assets rows are immutable and undeletable, so an asset
// admitted against an issuer nobody approved would be permanent.
func TestAdmitRefusesAnUnapprovedXRPLIssuer(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := xrplNetwork(t, db)

	_, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardXRPLIssued,
		Contract: "USD", Issuer: issuerAlpha, Coin: coinCode,
		Operator: "listing@example.com", Reason: "nobody approved this issuer",
	})
	if err == nil || !strings.Contains(err.Error(), "is not approved on this network") {
		t.Fatalf("an unapproved issuer must be refused by name, got %v", err)
	}

	// And the refusal must have left nothing behind: a published revision cannot
	// be edited, so a half-applied admission would be permanent.
	var assets int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_assets
		 WHERE blockchain_id = ? AND standard = 'xrpl_issued'`,
		blockchainID).Scan(&assets).Error; err != nil {
		t.Fatal(err)
	}
	if assets != 0 {
		t.Fatalf("%d issued asset(s) survived a refused admission", assets)
	}
}

// TestApproveRefusesToChangeAnIssuersAuthorizationSilently.
//
// RequireAuth decides whether an UNSET authorization flag on a trust line is
// normal or is a refusal. migration 92 makes the approval immutable, so quietly
// keeping the old answer would leave the operator believing a policy that is not
// in force.
func TestApproveRefusesToChangeAnIssuersAuthorizationSilently(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := xrplNetwork(t, db)
	approveIssuer(t, db, blockchainID, issuerAlpha)

	// Re-approving identically is a no-op, not an error: operators re-run scripts.
	approveIssuer(t, db, blockchainID, issuerAlpha)

	err := ApproveXRPLIssuer(context.Background(), db, ApproveXRPLIssuerRequest{
		BlockchainID: blockchainID, Issuer: issuerAlpha, RequiresAuthorization: true,
		Operator: "listing@example.com", Reason: "they turned RequireAuth on",
	})
	if err == nil || !strings.Contains(err.Error(), "the approval is immutable") {
		t.Fatalf("changing RequireAuth must be refused by name, got %v", err)
	}
}

func TestAdmitRefusesAnIssuedCurrencyWithoutItsIssuer(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := xrplNetwork(t, db)

	_, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardXRPLIssued,
		Contract: "USD", Coin: coinCode,
		Operator: "listing@example.com", Reason: "IOU",
	})
	if err == nil || !strings.Contains(err.Error(), "requires its issuer") {
		t.Fatalf("a currency code alone names no asset, got %v", err)
	}
}

// TestAdmitRefusesDecimalsOnAnIssuedCurrency. Passing -decimals is not a
// harmless extra: the operator who passed it believes the asset has a scale, and
// every amount they reason about afterwards is wrong by that many places.
func TestAdmitRefusesDecimalsOnAnIssuedCurrency(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := xrplNetwork(t, db)
	approveIssuer(t, db, blockchainID, issuerAlpha)

	_, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardXRPLIssued,
		Contract: "USD", Issuer: issuerAlpha, Decimals: 6, Coin: coinCode,
		Operator: "listing@example.com", Reason: "IOU",
	})
	if err == nil || !strings.Contains(err.Error(), "has no decimals") {
		t.Fatalf("an issued currency has no scale, got %v", err)
	}
}

// TestAdmitRefusesXRPItself. XRP is the native asset and has no issuer; an
// "issued XRP" row would give the network two natives, and migration 93 would
// then hold a trust line for an asset that needs none.
func TestAdmitRefusesXRPItself(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := xrplNetwork(t, db)
	approveIssuer(t, db, blockchainID, issuerAlpha)

	_, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardXRPLIssued,
		Contract: "XRP", Issuer: issuerAlpha, Coin: coinCode,
		Operator: "listing@example.com", Reason: "should be impossible",
	})
	if err == nil {
		t.Fatal("XRP is not an issued currency")
	}
}

// TestTheIssuerApprovalCommandRunsAsTheRoleItActuallyHas.
//
// Every other test in this file calls ApproveXRPLIssuer over a connection
// testutil opened as fiatless_schema_owner, which owns the table and may write
// anything. The real command cannot: cmd/fiatless connects with the configured
// DSN, and internal/config refuses any DSN whose user is not fiatless_runtime.
//
// Version 8 granted that role `GRANT SELECT` on xrpl_supported_issuers and
// nothing more, so from the day the command was written until version 22 it
// failed with "permission denied for table xrpl_supported_issuers" on every
// deployment -- and with it, every XRPL issued-currency admission (the
// chain_assets trigger raises 'XRPL issuer % is not approved') and every issued
// payout (xrpl_trust_line_refusal returns 'issuer_is_not_approved'). A whole
// lane was unreachable behind a green suite, because no test ever held the
// privileges the binary holds.
//
// So this one runs the approval as fiatless_runtime. It is the assertion whose
// absence hid the defect, and it fails again the day the grant is dropped.
func TestTheIssuerApprovalCommandRunsAsTheRoleItActuallyHas(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID, _ := xrplNetwork(t, db)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := ApproveXRPLIssuer(context.Background(), runtime, ApproveXRPLIssuerRequest{
			BlockchainID: blockchainID, Issuer: issuerAlpha,
			Operator: "listing@example.com", Reason: "audited issuer",
		}); err != nil {
			t.Fatalf("approve as %s: %v -- the binary runs as this role and nothing else, "+
				"so a privilege error here means the command is dead on every deployment",
				testutil.PostgresRuntimeRole, err)
		}
	})

	// It really landed, and the gate the admission trigger reads can see it.
	var approved int64
	if err := db.Raw(`
		SELECT count(*) FROM xrpl_supported_issuers
		 WHERE blockchain_id = ? AND issuer_address = ?`,
		blockchainID, issuerAlpha).Scan(&approved).Error; err != nil {
		t.Fatalf("count approvals: %v", err)
	}
	if approved != 1 {
		t.Fatalf("approved rows = %d, want 1", approved)
	}

	// And the grant is INSERT only: the role must not be able to rewrite or
	// withdraw an approval, which stays a deliberate schema-owner action.
	// (protect_xrpl_supported_issuer refuses UPDATE outright, but permits a
	// DELETE with no dependent assets -- so DELETE is held off by privilege,
	// not by the trigger.)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err := runtime.Session(&gorm.Session{NewDB: true}).Exec(`
			DELETE FROM xrpl_supported_issuers WHERE blockchain_id = ? AND issuer_address = ?`,
			blockchainID, issuerAlpha).Error
		if err == nil {
			t.Fatal("the runtime role deleted an issuer approval; the grant is wider than INSERT")
		}
		if !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("delete refused for the wrong reason: %v -- want permission denied", err)
		}
	})
}
