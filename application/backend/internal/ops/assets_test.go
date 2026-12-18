package ops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func tronNetwork(t *testing.T, db *gorm.DB) (blockchainID uuid.UUID, coinCode string) {
	t.Helper()
	checkpointID, blockchainID := haltedCheckpoint(t, db)
	// haltedCheckpoint seeds a halt; activation needs a running chain.
	testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints SET halted_at = NULL, halt_reason = NULL, last_error = NULL
		WHERE id = ?`, checkpointID)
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
		SELECT count(*) FROM chain_assets
		 WHERE id = ? AND state = 'pending_validation'
		   AND NOT deposit_enabled AND NOT withdraw_enabled
	`, admitted.ChainAssetID).Scan(&inert).Error; err != nil {
		t.Fatal(err)
	}
	if inert != 1 {
		t.Fatal("a newly admitted asset must be inert")
	}

	enabled, err := EnableAsset(ctx, db, EnableAssetRequest{SameCoinConfirmed: true,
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
		SELECT count(*) FROM chain_assets
		 WHERE id = ? AND state = 'active' AND reason_code IS NULL
		   AND deposit_enabled AND withdraw_enabled
		   AND NOT EXISTS (SELECT 1 FROM chain_sweep_policies AS policy
		                    WHERE policy.chain_asset_id = chain_assets.id)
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
	// The asset's state keeps no block hash: the enable's audit is its one stored copy.
	var hash string
	if err := db.Raw(`SELECT COALESCE(after_state->>'verified_block_hash', '') FROM audit_events
		WHERE target_id = ? AND action = 'chain_asset.enable'`, admitted.ChainAssetID.String()).Scan(&hash).Error; err != nil {
		t.Fatal(err)
	}
	if enabled.VerifiedHash == "" || hash != enabled.VerifiedHash {
		t.Fatalf("the enable's audit holds block hash %q, want the verified %q", hash, enabled.VerifiedHash)
	}
}

func TestEnableRefusesAnAssetNobodyAdmitted(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := tronNetwork(t, db)

	_, err := EnableAsset(context.Background(), db, EnableAssetRequest{SameCoinConfirmed: true,
		BlockchainID: blockchainID, ChainAssetID: uuid.New(),
		Deposit: true, Operator: "listing@example.com",
		Reason: "wishful", VerificationSource: "none",
	})
	if !errors.Is(err, ErrAssetNotAdmitted) {
		t.Fatalf("activating an unknown asset must refuse, got %v", err)
	}
}

// No way back for an asset quarantined by hand: admitting it again changes nothing and EnableAsset still refuses it.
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
	testutil.MustExec(t, db, `UPDATE chain_assets SET state = 'quarantined', reason_code = 'operator_hold'
		WHERE id = ?`, admitted.ChainAssetID)
	again, err := AdmitAsset(ctx, db, request)
	if err != nil || !again.AlreadyAdmitted || again.Revision != admitted.Revision {
		t.Fatalf("admitting the quarantined asset again = %+v, %v; want already admitted at revision %d",
			again, err, admitted.Revision)
	}
	var state string
	if err := db.Raw(`SELECT state FROM chain_assets WHERE id = ?`, admitted.ChainAssetID).
		Row().Scan(&state); err != nil || state != "quarantined" {
		t.Fatalf("after admitting it again the asset is %q (%v), want quarantined", state, err)
	}
	_, err = EnableAsset(ctx, db, EnableAssetRequest{SameCoinConfirmed: true,
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID, Deposit: true,
		Operator: "listing@example.com", Reason: "back in service", VerificationSource: "tronscan",
	})
	if !errors.Is(err, ErrAssetNotPending) || !strings.Contains(err.Error(), "is quarantined") ||
		strings.Contains(err.Error(), "re-admit") {
		t.Fatalf("EnableAsset on the quarantined asset: %v, want ErrAssetNotPending naming its state and no "+
			"re-admission", err)
	}
}

// The asset door's request for one switch, with the console's row for it.
func capabilityDoor(t *testing.T, db *gorm.DB, asset uuid.UUID, capability string, enabled bool, reason string) SetAssetCapabilityRequest {
	t.Helper()
	return SetAssetCapabilityRequest{ChainAssetID: asset, Capability: capability, Enabled: enabled,
		ConsoleDoor: consoleDoor(t, db, capabilityConsoleAction, "chain_asset", asset.String(),
			map[string]any{"capability": capability, "enabled": enabled, "reason": reason})}
}

func setCapability(t *testing.T, db *gorm.DB, request SetAssetCapabilityRequest) (result AssetCapabilities, err error) {
	t.Helper()
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		result, err = SetAssetCapability(context.Background(), runtime, request)
	})
	return result, err
}

func capabilities(t *testing.T, db *gorm.DB, asset uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.Raw(`SELECT state || ' deposit=' || deposit_enabled || ' payout=' || withdraw_enabled ||
	                         ' audits=' || (SELECT count(*) FROM audit_events
	                                         WHERE action = 'chain_asset.capability' AND target_id = asset.id::text)
	                    FROM chain_assets AS asset WHERE asset.id = ?`, asset).Row().Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// A token's deposits and payouts turn on and off one at a time, only once it is active; each change is the person's.
func TestTheAssetDoorSwitchesAnActiveTokensCapabilities(t *testing.T) {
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
	token := admitted.ChainAssetID
	_, err = setCapability(t, db, capabilityDoor(t, db, token, CapabilityDeposit, true, "the merchant takes USDT"))
	requireDoorRefusal(t, err, CapabilityAssetNotActive)
	if _, err := setCapability(t, db, capabilityDoor(t, db, uuid.New(), CapabilityDeposit, true, "no such asset")); !errors.Is(err, ErrConsoleDoorNotFound) {
		t.Fatalf("the door on an unknown asset: %v, want ErrConsoleDoorNotFound", err)
	}

	// Payouts alone, as Enable leaves a token whose deposits were not asked for.
	if _, err := EnableAsset(ctx, db, EnableAssetRequest{SameCoinConfirmed: true,
		BlockchainID: blockchainID, ChainAssetID: token, Withdraw: true,
		Operator: "listing@example.com", Reason: "payouts first", VerificationSource: "tronscan",
	}); err != nil {
		t.Fatalf("enable for payouts: %v", err)
	}
	request := capabilityDoor(t, db, token, CapabilityDeposit, true, "the merchant takes USDT")
	result, err := setCapability(t, db, request)
	if err != nil || !result.Deposit || !result.Payout || result.NetworkID != blockchainID ||
		result.AuditEventID == uuid.Nil || result.By != "owner@example.test" {
		t.Fatalf("deposits on = %+v, %v", result, err)
	}
	if got := capabilities(t, db, token); got != "active deposit=true payout=true audits=1" {
		t.Fatalf("after deposits on the asset is %q", got)
	}
	_, err = setCapability(t, db, capabilityDoor(t, db, token, CapabilityDeposit, true, "again"))
	requireDoorRefusal(t, err, CapabilityUnchanged)

	for _, step := range []struct {
		capability string
		enabled    bool
		want       string
	}{
		{CapabilityPayout, false, "active deposit=true payout=false audits=2"},
		{CapabilityDeposit, false, "active deposit=false payout=false audits=3"},
		{CapabilityPayout, true, "active deposit=false payout=true audits=4"},
	} {
		if _, err := setCapability(t, db, capabilityDoor(t, db, token, step.capability, step.enabled, "the merchant asked")); err != nil {
			t.Fatalf("%s %t: %v", step.capability, step.enabled, err)
		}
		if got := capabilities(t, db, token); got != step.want {
			t.Fatalf("after %s %t the asset is %q, want %q", step.capability, step.enabled, got, step.want)
		}
	}
	var audit string
	if err := db.Raw(`SELECT actor_id || ' ' || (before_state ->> 'withdraw_enabled') || '>' ||
	                         (after_state ->> 'withdraw_enabled') || ' ' || (metadata ->> 'api_key')
	                    FROM audit_events WHERE action = 'chain_asset.capability' AND target_id = ?
	                   ORDER BY occurred_at DESC LIMIT 1`, token.String()).Row().Scan(&audit); err != nil ||
		audit != "owner@example.test false>true operator:console" {
		t.Fatalf("the last change's audit row reads %q (%v)", audit, err)
	}

	// The network's own coin pays every fee there: the door never switches it.
	native := nativeAssetID(t, db, blockchainID)
	_, err = setCapability(t, db, capabilityDoor(t, db, native, CapabilityPayout, false, "stop TRX"))
	requireDoorRefusal(t, err, CapabilityNativeAsset)
}

// A payout claimed reads the flag again until it is sent, so payouts turn off only while none of it is being signed.
func TestPayoutsTurnOffOnlyWhileNoneOfItIsBeingSigned(t *testing.T) {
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
	if _, err := EnableAsset(ctx, db, EnableAssetRequest{SameCoinConfirmed: true,
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID, Withdraw: true,
		Operator: "listing@example.com", Reason: "payouts", VerificationSource: "tronscan",
	}); err != nil {
		t.Fatalf("enable for payouts: %v", err)
	}
	payout := seedQueuedPayout(t, db, blockchainID, admitted.ChainAssetID, 0)
	testutil.MustExec(t, db, `
		UPDATE withdrawals
		   SET status = 'signing', next_attempt_at = NULL, lease_owner = 'tron-lane',
		       lease_acquired_at = clock_timestamp(), lease_expires_at = clock_timestamp() + interval '30 minutes',
		       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1,
		       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'queued'`, payout)

	_, err = setCapability(t, db, capabilityDoor(t, db, admitted.ChainAssetID, CapabilityPayout, false, "delisted"))
	requireDoorRefusal(t, err, CapabilityPayoutSigning)
	if got := capabilities(t, db, admitted.ChainAssetID); got != "active deposit=false payout=true audits=0" {
		t.Fatalf("after the refusal the asset is %q", got)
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

	_, err = EnableAsset(ctx, db, EnableAssetRequest{SameCoinConfirmed: true,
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
		UPDATE chain_assets
		   SET state = 'quarantined', reason_code = 'operator_closed',
		       deposit_enabled = false, withdraw_enabled = false
		 WHERE id = ?`, nativeID).Error; err != nil {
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
		SELECT count(*) FROM chain_assets
		 WHERE id = ? AND state = 'quarantined'
	`, nativeID).Scan(&stillClosed).Error; err != nil {
		t.Fatal(err)
	}
	if stillClosed != 1 {
		t.Fatal("a restart un-quarantined an asset an operator had closed")
	}
}

// Payouts off: a queued payout of the token waits for an operator, as the merchant reads it, until they are on again.
func TestAPayoutOfATokenWhosePayoutsAreOffWaitsForAnOperator(t *testing.T) {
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
	if _, err := EnableAsset(ctx, db, EnableAssetRequest{SameCoinConfirmed: true,
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID, Withdraw: true,
		Operator: "listing@example.com", Reason: "payouts", VerificationSource: "tronscan",
	}); err != nil {
		t.Fatalf("enable for payouts: %v", err)
	}
	payout := seedQueuedPayout(t, db, blockchainID, admitted.ChainAssetID, 0)
	store, err := repositories.NewSQLExternalAPIStore(db, []uuid.UUID{blockchainID}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	waiting := func() string {
		t.Helper()
		record, err := store.GetWithdrawal(ctx, payout)
		if err != nil {
			t.Fatal(err)
		}
		if record.WaitingReason == nil {
			return ""
		}
		return string(*record.WaitingReason)
	}
	if got := waiting(); got == "needs_operator" {
		t.Fatalf("with payouts on the payout waits as %q", got)
	}
	for _, on := range []bool{false, true} {
		if _, err := setCapability(t, db, capabilityDoor(t, db, admitted.ChainAssetID, CapabilityPayout, on, "delisting")); err != nil {
			t.Fatalf("payouts %t: %v", on, err)
		}
		if got := waiting(); (got == "needs_operator") == on {
			t.Fatalf("with payouts %t the payout waits as %q", on, got)
		}
	}
}
