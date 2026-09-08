package ops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
)

// tronNetwork seeds a provisioned Tron network with an ingested checkpoint, so
// an asset has something real to be verified against.
func tronNetwork(t *testing.T, db *gorm.DB) (blockchainID uuid.UUID, coinCode string) {
	t.Helper()
	checkpointID, blockchainID := haltedCheckpoint(t, db)
	// haltedCheckpoint seeds a halt on purpose; activation must see a running
	// chain, so clear it the way an operator would.
	if _, err := ClearHalt(context.Background(), db, ClearHaltRequest{
		CheckpointID: checkpointID, Operator: "fixture", Reason: "fixture needs a running chain",
	}); err != nil {
		t.Fatalf("clear fixture halt: %v", err)
	}
	var code string
	if err := db.Raw(`
		SELECT c.code FROM coins c
		  JOIN chains ch ON ch.native_coin_id = c.id
		  JOIN blockchains b ON b.chain_id = ch.id
		 WHERE b.id = ?`, blockchainID).Scan(&code).Error; err != nil {
		t.Fatal(err)
	}
	return blockchainID, code
}

func nativeAssetID(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	var found struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Scan(&found).Error; err != nil {
		t.Fatal(err)
	}
	return found.ID
}

const usdtNile = "TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj"

func TestAdmitAndEnableMakesATokenUsable(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)
	ctx := context.Background()

	admitted, err := AdmitAsset(ctx, db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if admitted.Revision != 2 || admitted.AssetCount != 2 {
		t.Fatalf("admission should publish revision 2 carrying native + token, got revision %d with %d assets",
			admitted.Revision, admitted.AssetCount)
	}

	// Admitted means decodable, NOT spendable. This is the property that makes
	// listing a token safe to do without a deploy.
	var inert int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE chain_asset_id = ? AND state = 'pending_validation'
		   AND NOT deposit_enabled AND NOT withdraw_enabled AND NOT sweep_enabled
	`, admitted.ChainAssetID).Scan(&inert).Error; err != nil {
		t.Fatal(err)
	}
	if inert != 1 {
		t.Fatal("a newly admitted asset must be inert")
	}

	enabled, err := EnableAsset(ctx, db, EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID,
		Deposit: true, Withdraw: true,
		Operator: "listing@example.com", Reason: "verified against Tronscan",
		VerificationSource: "tronscan+issuer",
	})
	if err != nil {
		t.Fatalf("enable: %v", err)
	}

	var active int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE chain_asset_id = ? AND state = 'active' AND reason_code IS NULL
		   AND deposit_enabled AND withdraw_enabled AND NOT sweep_enabled
		   AND verified_position = ?
		   AND verification->>'source' = 'tronscan+issuer'
	`, admitted.ChainAssetID, enabled.VerifiedPosition).Scan(&active).Error; err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatal("the asset did not reach active with its capabilities and verification point")
	}

	// Both operator actions must be on the record.
	var audits int64
	if err := db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE target_id = ? AND action IN ('chain_asset.admit', 'chain_asset.enable')
		   AND actor_id = 'listing@example.com'
	`, admitted.ChainAssetID.String()).Scan(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if audits != 2 {
		t.Fatalf("expected an audit row per action, got %d", audits)
	}
}

func TestEnableRefusesAnAssetNobodyAdmitted(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := tronNetwork(t, db)

	_, err := EnableAsset(context.Background(), db, EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: uuid.New(),
		Deposit: true, Operator: "listing@example.com",
		Reason: "wishful", VerificationSource: "none",
	})
	if !errors.Is(err, ErrAssetNotAdmitted) {
		t.Fatalf("activating an unknown asset must refuse, got %v", err)
	}
}

func TestEnableRefusesWithoutAVerifiableChain(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)
	ctx := context.Background()

	admitted, err := AdmitAsset(ctx, db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	// A halted chain cannot answer "verified at which position?".
	if err := db.Exec(`
		UPDATE chain_sync_checkpoints
		   SET halted_at = clock_timestamp(), halt_reason = 'test halt'
		 WHERE blockchain_id = ?`, blockchainID).Error; err != nil {
		t.Fatal(err)
	}

	_, err = EnableAsset(ctx, db, EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID,
		Deposit: true, Operator: "listing@example.com",
		Reason: "in a hurry", VerificationSource: "tronscan",
	})
	if !errors.Is(err, ErrCheckpointUnusable) {
		t.Fatalf("activation against a halted chain must refuse, got %v", err)
	}
}

// TestAdmitRefusesAnUnsupportedStandard.
//
// This test used to stand xrpl_issued up as the unsupported one. It is supported
// now, so the guard moved to a standard that genuinely has no admission arm:
// TRC-10 is a real Tron asset class this deployment cannot decode, and admitting
// one would publish an immutable revision the runtime refuses to load. Naming a
// standard that has since been implemented is how a refusal test quietly stops
// testing a refusal.
func TestAdmitRefusesAnUnsupportedStandard(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)

	_, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC10,
		Contract: usdtNile, Decimals: 6, Coin: coinCode,
		Operator: "listing@example.com", Reason: "TRC-10",
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported asset standard") {
		t.Fatalf("an unsupported standard must be refused by name, got %v", err)
	}
}

// TestUpgradePinnedNativeAssetIsRepaired covers the upgrade-in-place hazard:
// the pre-v1 stream at tag `legacy-migration-baseline-v0` backfilled every
// pre-existing asset as pending_validation, and nothing ever repaired the
// native one — so an upgraded deployment could not take a deposit in the
// chain's own currency, while a fresh install could. No migration in this
// directory backfills, so the state below has to be staged by hand.
func TestUpgradePinnedNativeAssetIsRepaired(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := tronNetwork(t, db)

	nativeID := nativeAssetID(t, db, blockchainID)
	// Reproduce exactly what that pre-v1 backfill leaves behind.
	if err := db.Exec(`
		UPDATE chain_asset_states
		   SET state = 'pending_validation', reason_code = 'awaiting_initial_validation',
		       deposit_enabled = false, withdraw_enabled = false, sweep_enabled = false
		 WHERE chain_asset_id = ?`, nativeID).Error; err != nil {
		t.Fatal(err)
	}

	// A restart re-runs provisioning; that is when the repair must happen.
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x2b6653dc",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "restart after upgrade", VerificationSource: "test",
	}}, "upgrade-repair-test"); err != nil {
		t.Fatalf("re-provision: %v", err)
	}

	var repaired int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE chain_asset_id = ? AND state = 'active' AND reason_code IS NULL
		   AND deposit_enabled AND withdraw_enabled
	`, nativeID).Scan(&repaired).Error; err != nil {
		t.Fatal(err)
	}
	if repaired != 1 {
		t.Fatal("an upgrade-pinned native asset was not repaired: the chain cannot take its own currency")
	}
}

// TestRepairLeavesADeliberatelyClosedAssetAlone is the other half: the repair
// must not become a way for a restart to undo an operator's decision.
func TestRepairLeavesADeliberatelyClosedAssetAlone(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := tronNetwork(t, db)

	nativeID := nativeAssetID(t, db, blockchainID)
	if err := db.Exec(`
		UPDATE chain_asset_states
		   SET state = 'quarantined', reason_code = 'operator_closed',
		       deposit_enabled = false, withdraw_enabled = false, sweep_enabled = false
		 WHERE chain_asset_id = ?`, nativeID).Error; err != nil {
		t.Fatal(err)
	}

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x2b6653dc",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "restart", VerificationSource: "test",
	}}, "quarantine-respect-test"); err != nil {
		t.Fatalf("re-provision: %v", err)
	}

	var stillClosed int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE chain_asset_id = ? AND state = 'quarantined'
	`, nativeID).Scan(&stillClosed).Error; err != nil {
		t.Fatal(err)
	}
	if stillClosed != 1 {
		t.Fatal("a restart un-quarantined an asset an operator had closed")
	}
}

// listedCoin creates the coin a console-listed token settles as: not the
// network's native coin, so the copied name, symbol and logo are visibly the
// token's and not the chain's.
func listedCoin(t *testing.T, db *gorm.DB) models.Coin {
	t.Helper()
	coin := models.Coin{
		ID: uuid.New(), Name: "Tether USD", Symbol: "USDT", LogoURL: "/static/usdt.svg", IsActive: true,
	}
	coin.Code = "usdt-" + coin.ID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, logo_url, is_active)
		VALUES (?, ?, ?, ?, ?, true)`, coin.ID, coin.Code, coin.Name, coin.Symbol, coin.LogoURL)
	return coin
}

// TestAdmitWritesTheLegacyTokenRow: the console's Coin and Tokens pages and
// GET /api/v1/coins/{id}/tokens read the legacy tokens table, so an admission
// that wrote only chain_assets listed the token nowhere an operator looks.
func TestAdmitWritesTheLegacyTokenRow(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := tronNetwork(t, db)
	coin := listedCoin(t, db)
	ctx := context.Background()
	request := AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Coin: coin.Code,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	}
	if _, err := AdmitAsset(ctx, db, request); err != nil {
		t.Fatalf("admit: %v", err)
	}

	wantID := constants.DeriveTokenID(blockchainID, usdtNile)
	count := func(query string, args ...any) int64 {
		t.Helper()
		var n int64
		if err := db.Raw(query, args...).Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	rows := func() int64 {
		return count(`SELECT count(*) FROM tokens WHERE blockchain_id = ? AND contract_address = ?`,
			blockchainID, usdtNile)
	}
	shaped := func() int64 {
		return count(`
			SELECT count(*) FROM tokens
			 WHERE id = ? AND blockchain_id = ? AND contract_address = ? AND coin_id = ?
			   AND type = 'TRC-20' AND decimals = 6
			   AND name = 'Tether USD' AND symbol = 'USDT' AND logo_url = '/static/usdt.svg'
		`, wantID, blockchainID, usdtNile, coin.ID)
	}
	if rows() != 1 || shaped() != 1 {
		t.Fatalf("expected exactly one legacy token row shaped like the seeder's, got %d rows, %d shaped",
			rows(), shaped())
	}

	// Admitting again is a no-op on the manifest and must be one on tokens too.
	again, err := AdmitAsset(ctx, db, request)
	if err != nil {
		t.Fatalf("admit again: %v", err)
	}
	if !again.AlreadyAdmitted {
		t.Fatal("the second admission should report already admitted")
	}
	if rows() != 1 {
		t.Fatalf("a second admission must not add a second legacy row, got %d", rows())
	}

	// A missing row is repaired by a re-run, through the AlreadyAdmitted path.
	testutil.MustExec(t, db, `DELETE FROM tokens WHERE id = ?`, wantID)
	if _, err := AdmitAsset(ctx, db, request); err != nil {
		t.Fatalf("admit after losing the row: %v", err)
	}
	if shaped() != 1 {
		t.Fatal("a re-run did not restore the missing legacy token row")
	}

	// What GET /api/v1/coins/{id}/tokens reads: the coin's active tokens.
	listed, err := repositories.NewSQLTokenRepository(db).GetActiveTokens(ctx, &models.Token{CoinID: coin.ID})
	if err != nil {
		t.Fatalf("list the coin's tokens: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != wantID {
		t.Fatalf("the coin's token list should hold exactly the admitted token, got %+v", listed)
	}
}

// TestAdmitSurvivesALegacyTokenRowFailure: the legacy row is a projection
// written after the admission transaction, like the audit; a failure there
// must name itself and leave the admission standing for a re-run to repair.
// The failure is forced past the (blockchain, contract) guard by parking a
// row on the id the projection derives, under a different contract.
func TestAdmitSurvivesALegacyTokenRowFailure(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := tronNetwork(t, db)
	coin := listedCoin(t, db)
	testutil.MustExec(t, db, `
		INSERT INTO tokens (id, coin_id, contract_address, type, name, symbol, decimals, blockchain_id)
		VALUES (?, ?, 'TSquatterOnTheDerivedId', 'TRC-20', 'squatter', 'SQT', 6, ?)`,
		constants.DeriveTokenID(blockchainID, usdtNile), coin.ID, blockchainID)

	result, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Coin: coin.Code,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	})
	if err == nil || !strings.Contains(err.Error(), "asset admitted as revision 2 but the legacy token row failed") {
		t.Fatalf("the failure must name the legacy row and the revision that stood, got %v", err)
	}
	// Two unique fences cover the id (tokens_pkey and uq_tokens_id_blockchain)
	// and which one reports is declaration order, a pg_dump artefact; the
	// violation class and the table are what is pinned.
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.TableName != "tokens" {
		t.Fatalf("expected a unique violation on tokens to be what refused the row, got %v", err)
	}

	// The admission itself stood, and so did its audit row.
	var admitted, audited int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE chain_asset_id = ? AND blockchain_id = ? AND state = 'pending_validation'
	`, result.ChainAssetID, blockchainID).Scan(&admitted).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Raw(`
		SELECT count(*) FROM audit_events WHERE target_id = ? AND action = 'chain_asset.admit'
	`, result.ChainAssetID.String()).Scan(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if admitted != 1 || audited != 1 {
		t.Fatalf("a legacy token row failure must not undo the admission: %d state rows, %d audit rows",
			admitted, audited)
	}
}
