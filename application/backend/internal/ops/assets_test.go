package ops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

func tronNetwork(t *testing.T, db *gorm.DB) (blockchainID uuid.UUID, coinCode string) {
	t.Helper()
	checkpointID, blockchainID := haltedCheckpoint(t, db)
	// haltedCheckpoint seeds a halt; activation needs a running chain.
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
		Contract: usdtNile, Decimals: 6, Describer: testutil.TokenContract{Decimals: 6}, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if admitted.Revision != 2 || admitted.AssetCount != 2 {
		t.Fatalf("admission should publish revision 2 carrying native + token, got revision %d with %d assets",
			admitted.Revision, admitted.AssetCount)
	}

	// Admitted means decodable, not spendable.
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

// No way back for an asset quarantined by hand: admitting it again changes nothing and enable-asset still refuses it.
func TestAdmittingAQuarantinedAssetAgainLeavesItQuarantined(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)
	ctx := context.Background()
	request := AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Describer: testutil.TokenContract{Decimals: 6}, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	}
	admitted, err := AdmitAsset(ctx, db, request)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	testutil.MustExec(t, db, `UPDATE chain_asset_states SET state = 'quarantined', reason_code = 'operator_hold'
		WHERE chain_asset_id = ?`, admitted.ChainAssetID)
	again, err := AdmitAsset(ctx, db, request)
	if err != nil || !again.AlreadyAdmitted || again.Revision != admitted.Revision {
		t.Fatalf("admitting the quarantined asset again = %+v, %v; want already admitted at revision %d",
			again, err, admitted.Revision)
	}
	var state string
	if err := db.Raw(`SELECT state FROM chain_asset_states WHERE chain_asset_id = ?`, admitted.ChainAssetID).
		Row().Scan(&state); err != nil || state != "quarantined" {
		t.Fatalf("after admitting it again the asset is %q (%v), want quarantined", state, err)
	}
	_, err = EnableAsset(ctx, db, EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID, Deposit: true,
		Operator: "listing@example.com", Reason: "back in service", VerificationSource: "tronscan",
	})
	if !errors.Is(err, ErrAssetNotPending) || !strings.Contains(err.Error(), "is quarantined") ||
		strings.Contains(err.Error(), "re-admit") {
		t.Fatalf("enable-asset on the quarantined asset: %v, want ErrAssetNotPending naming its state and no "+
			"re-admission", err)
	}
}

// The deposit door turns on deposits only, and only of an active asset: enable-asset activates a pending one.
func TestTheDepositDoorTurnsOnOnlyAnActiveAssetsDeposits(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)
	ctx := context.Background()
	admitted, err := AdmitAsset(ctx, db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Describer: testutil.TokenContract{Decimals: 6}, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	door := func(id uuid.UUID) (result EnableCapabilityResult, err error) {
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			result, err = EnableAssetDeposit(ctx, runtime, EnableCapabilityRequest{
				ChainAssetID: id, Operator: "ops@example.com", Reason: "the merchant takes USDT",
			})
		})
		return result, err
	}
	if _, err := door(admitted.ChainAssetID); !errors.Is(err, ErrAssetNotActive) ||
		!strings.Contains(err.Error(), "is pending_validation") {
		t.Fatalf("the door on a pending asset: %v, want ErrAssetNotActive naming its state", err)
	}
	if _, err := door(uuid.New()); !errors.Is(err, ErrAssetNotAdmitted) {
		t.Fatalf("the door on an unknown asset: %v, want ErrAssetNotAdmitted", err)
	}

	// Payouts alone, as enable-asset -withdraw leaves a token.
	if _, err := EnableAsset(ctx, db, EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID, Withdraw: true,
		Operator: "listing@example.com", Reason: "payouts first", VerificationSource: "tronscan",
	}); err != nil {
		t.Fatalf("enable for payouts: %v", err)
	}
	result, err := door(admitted.ChainAssetID)
	if err != nil || !result.Enabled || result.BlockchainID != blockchainID || result.AuditEventID == uuid.Nil {
		t.Fatalf("the door on an active asset with deposits off = %+v, %v", result, err)
	}
	var state string
	if err := db.Raw(`SELECT state || ' deposit=' || deposit_enabled || ' withdraw=' || withdraw_enabled ||
	                         ' sweep=' || sweep_enabled
	                    FROM chain_asset_states WHERE chain_asset_id = ?`, admitted.ChainAssetID).
		Row().Scan(&state); err != nil || state != "active deposit=true withdraw=true sweep=false" {
		t.Fatalf("after the door the asset is %q (%v), want deposits on and nothing else changed", state, err)
	}
}

// The audit record keeps the reason for good, so the capability doors obey the sweep doors' rule.
func TestThePayoutDoorRefusesAReasonTheAuditCannotKeep(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)
	ctx := context.Background()
	admitted, err := AdmitAsset(ctx, db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Describer: testutil.TokenContract{Decimals: 6}, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if _, err := EnableAsset(ctx, db, EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID, Deposit: true,
		Operator: "listing@example.com", Reason: "deposits first", VerificationSource: "tronscan",
	}); err != nil {
		t.Fatalf("enable for deposits: %v", err)
	}
	door := func(reason string) error {
		return Run(ctx, db, Dependencies{}, &strings.Builder{}, []string{"enable-asset-withdraw",
			"-asset", admitted.ChainAssetID.String(), "-operator", "ops", "-reason", reason})
	}
	for name, reason := range map[string]string{
		"201 letters of two bytes": strings.Repeat("я", 201), "a line break": "pay\nout",
		"a zero-width space": "pay​out", "a bidi override": "pay ‮tuo‬", "invalid UTF-8": "pay \xff out",
	} {
		want := "-reason must be 1 to 200 printable characters; nothing changed"
		if name == "invalid UTF-8" {
			want = "-reason is not UTF-8 text; check the terminal's encoding; nothing changed"
		}
		if err := door(reason); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("enable-asset-withdraw took %s as its reason: %v", name, err)
		}
	}
	payouts := func() string {
		var state string
		if err := db.Raw(`SELECT withdraw_enabled || ' ' || (SELECT count(*) FROM audit_events
		                    WHERE action = 'chain_asset.enable_withdraw' AND target_id = ?)
		                    FROM chain_asset_states WHERE chain_asset_id = ?`,
			admitted.ChainAssetID.String(), admitted.ChainAssetID).Row().Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	if got := payouts(); got != "false 0" {
		t.Fatalf("after the refused reasons payouts and their audit rows are %q, want %q", got, "false 0")
	}
	if err := door(strings.Repeat("я", 200)); err != nil {
		t.Fatalf("a reason of 200 two-byte letters was refused: %v", err)
	}
	if got := payouts(); got != "true 1" {
		t.Fatalf("after the door payouts and their audit rows are %q, want %q", got, "true 1")
	}
}

func TestEnableRefusesWithoutAVerifiableChain(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)
	ctx := context.Background()

	admitted, err := AdmitAsset(ctx, db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Describer: testutil.TokenContract{Decimals: 6}, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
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

// TRC-10 has no admission arm; if it gains one, pick another standard or this stops testing a refusal.
func TestAdmitRefusesAnUnsupportedStandard(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)

	_, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC10,
		Contract: usdtNile, Decimals: 6, Describer: testutil.TokenContract{Decimals: 6}, Coin: coinCode,
		Operator: "listing@example.com", Reason: "TRC-10",
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported asset standard") {
		t.Fatalf("an unsupported standard must be refused by name, got %v", err)
	}
}

func TestARestartLeavesADeliberatelyClosedAssetAlone(t *testing.T) {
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

// chain_assets is the only record of a listed token: admitting it, or admitting it again, writes no tokens row.
func TestAdmissionWritesNoTokensRow(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)
	tokens := func() int64 {
		t.Helper()
		var n int64
		if err := db.Raw(`SELECT count(*) FROM tokens WHERE blockchain_id = ?`, blockchainID).Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := tokens()
	request := AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Describer: testutil.TokenContract{Decimals: 6}, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	}
	if _, err := AdmitAsset(context.Background(), db, request); err != nil {
		t.Fatalf("admit: %v", err)
	}
	again, err := AdmitAsset(context.Background(), db, request)
	if err != nil || !again.AlreadyAdmitted {
		t.Fatalf("admit again = %+v, %v; want already admitted", again, err)
	}
	if after := tokens(); after != before {
		t.Fatalf("the network's tokens rows went from %d to %d: admission writes chain_assets alone", before, after)
	}
}
