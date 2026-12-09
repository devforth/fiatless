package ops

import (
	"context"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	xrplassets "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

// Two checksum-valid classic addresses: different issuers, which every test below turns on.
const (
	issuerAlpha = "r9cZA1mLK5R5Am25ArfXFmqgNwjZgnfk59"
	issuerBeta  = "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn"
)

func xrplNetwork(t *testing.T, db *gorm.DB) (blockchainID uuid.UUID, coinCode string) {
	t.Helper()
	coinID, chainID := uuid.New(), uuid.New()
	blockchainID = uuid.New()
	suffix := blockchainID.String()[:8]
	coinCode = "xrp-" + suffix
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'XRP', 'XRP')`, coinID, coinCode)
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
			status, created_at, updated_at
		) VALUES (?, ?, 1, ?, repeat('0', 64), now(), 'canonical', now(), now())`,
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

// The last assertion matters: it loads through the runtime's own loader, not the caller's binding.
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

	// The row must carry no scale: every consumer would scale an amount that has its own exponent.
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

func TestApproveRefusesToChangeAnIssuersAuthorizationSilently(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := xrplNetwork(t, db)
	approveIssuer(t, db, blockchainID, issuerAlpha)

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

// The binary connects as fiatless_runtime; the other tests here run as the schema owner and hide grant gaps.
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

	// DELETE is held off by privilege, not by protect_xrpl_supported_issuer, which permits it without dependent assets.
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
