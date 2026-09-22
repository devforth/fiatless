package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// listedUSDT lists USDT on Tron with deposits and withdrawals on, sweeping off.
func listedUSDT(t *testing.T, db *gorm.DB) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	blockchainID, coinCode := tronNetwork(t, db)
	admitted, err := AdmitAsset(ctx, db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if _, err := EnableAsset(ctx, db, EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID,
		Deposit: true, Withdraw: true,
		Operator: "listing@example.com", Reason: "verified against Tronscan",
		VerificationSource: "tronscan+issuer",
	}); err != nil {
		t.Fatalf("enable: %v", err)
	}
	return blockchainID, admitted.ChainAssetID
}

func sweepState(t *testing.T, db *gorm.DB, assetID uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.Raw(`
		SELECT asset_state.sweep_enabled::text || ' ' ||
		       COALESCE(policy.minimum_sweep_amount::text, '-') || ' ' ||
		       COALESCE(policy.retain_amount::text, '-')
		  FROM chain_asset_states AS asset_state
		  LEFT JOIN chain_sweep_policies AS policy
		    ON policy.chain_asset_id = asset_state.chain_asset_id
		 WHERE asset_state.chain_asset_id = ?`, assetID).Scan(&state).Error; err != nil {
		t.Fatalf("read sweep state: %v", err)
	}
	return state
}

// TestSetSweepPolicyGrantsTheCapabilityAndThePolicyTogether: the capability and
// threshold are written together, and nothing the lane would skip is accepted.
func TestSetSweepPolicyGrantsTheCapabilityAndThePolicyTogether(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	blockchainID, assetID := listedUSDT(t, db)

	if got := sweepState(t, db, assetID); got != "false - -" {
		t.Fatalf("a freshly listed token is %q, want no capability and no policy", got)
	}

	// A token needs the native policy first; refused, and nothing written.
	_, err := SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: "1", RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "token before native",
	}, evmsweep.ValidateEnteredPolicy)
	if !errors.Is(err, ErrTokenSweepNeedsNative) {
		t.Fatalf("a token policy with no native policy returned %v, "+
			"want ErrTokenSweepNeedsNative", err)
	}
	if got := sweepState(t, db, assetID); got != "false - -" {
		t.Fatalf("a refused token policy still changed the asset to %q", got)
	}

	// The native asset's policy, which pays for the token's.
	if _, err := SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID:       nativeAssetID(t, db, blockchainID),
		MinimumSweepAmount: "10", RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "consolidate TRX",
	}, evmsweep.ValidateEnteredPolicy); err != nil {
		t.Fatalf("set the native policy: %v", err)
	}

	// A threshold typed with a trailing zero. Stored canonical, because the
	// loader hands evmsweep whatever is stored and evmsweep refuses "1.0".
	written, err := SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: "1.0", RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "consolidate USDT above 1",
	}, evmsweep.ValidateEnteredPolicy)
	if err != nil {
		t.Fatalf("set the policy: %v", err)
	}
	if written.MinimumSweepAmount != "1" || written.RetainAmount != "0" {
		t.Fatalf("written = %+v, want the canonical amounts 1 and 0", written)
	}
	if got := sweepState(t, db, assetID); got != "true 1 0" {
		t.Fatalf("after setting, the asset is %q, want the capability AND the policy", got)
	}

	// Setting again replaces the thresholds; it does not add a second row.
	if _, err := SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: "2.50", RetainAmount: "0.5",
		Operator: "treasury@example.com", Reason: "raise the threshold",
	}, evmsweep.ValidateEnteredPolicy); err != nil {
		t.Fatalf("replace the policy: %v", err)
	}
	if got := sweepState(t, db, assetID); got != "true 2.5 0.5" {
		t.Fatalf("after replacing, the asset is %q, want the new thresholds", got)
	}

	// Finer than the token can hold. The lane would accept this at composition
	// and skip it at every claim; here it is refused and nothing moves.
	_, err = SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: "0.0000001", RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "should not be admitted",
	}, evmsweep.ValidateEnteredPolicy)
	if !errors.Is(err, ErrInvalidSweepPolicy) || !strings.Contains(err.Error(), "precision") {
		t.Fatalf("an over-precise threshold returned %v, want the precision refusal", err)
	}
	if got := sweepState(t, db, assetID); got != "true 2.5 0.5" {
		t.Fatalf("a refused policy still changed the asset to %q", got)
	}

	// Both decisions are on the record, with who and why.
	var audited []struct {
		Actor  string `gorm:"column:actor_id"`
		Action string `gorm:"column:action"`
	}
	if err := db.Raw(`
		SELECT actor_id, action FROM audit_events
		 WHERE target_id = ? AND action = 'chain_asset.sweep_policy'
		 ORDER BY occurred_at`, assetID.String()).Scan(&audited).Error; err != nil {
		t.Fatalf("read the audit trail: %v", err)
	}
	if len(audited) != 2 {
		t.Fatalf("audit trail holds %d sweep policy decisions, want the 2 that landed",
			len(audited))
	}
}

func TestSetSweepPolicyRefusesAnAssetNobodyHasActivated(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	blockchainID, coinCode := tronNetwork(t, db)
	admitted, err := AdmitAsset(ctx, db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Coin: coinCode,
		Operator: "listing@example.com", Reason: "admitted, not yet verified",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}

	_, err = SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: admitted.ChainAssetID, MinimumSweepAmount: "1", RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "too early",
	}, evmsweep.ValidateEnteredPolicy)
	if !errors.Is(err, ErrAssetNotActive) {
		t.Fatalf("a pending asset returned %v, want ErrAssetNotActive", err)
	}

	// And nobody may do it anonymously.
	_, err = SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: admitted.ChainAssetID, MinimumSweepAmount: "1", RetainAmount: "0",
		Operator: "  ", Reason: "no name given",
	}, evmsweep.ValidateEnteredPolicy)
	if err == nil || !strings.Contains(err.Error(), "operator and a reason") {
		t.Fatalf("an anonymous policy returned %v, want a refusal", err)
	}
}

func setPolicy(t *testing.T, db *gorm.DB, assetID uuid.UUID, minimum string) {
	t.Helper()
	if _, err := SetSweepPolicy(context.Background(), db, SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: minimum, RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "consolidate",
	}, evmsweep.ValidateEnteredPolicy); err != nil {
		t.Fatalf("set policy: %v", err)
	}
}

func removePolicy(db *gorm.DB, assetID uuid.UUID) (uuid.UUID, error) {
	return RemoveSweepPolicy(context.Background(), db, RemoveSweepPolicyRequest{
		ChainAssetID: assetID, Operator: "treasury@example.com", Reason: "stop consolidating",
	})
}

// TestRemoveSweepPolicyTakesTheCapabilityWithIt: removal stops sweeping, and the
// native policy outlives every token policy it pays for.
func TestRemoveSweepPolicyTakesTheCapabilityWithIt(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	nativeID := nativeAssetID(t, db, blockchainID)

	if _, err := removePolicy(db, tokenID); !errors.Is(err, ErrNoSweepPolicy) {
		t.Fatalf("removing an absent policy returned %v, want ErrNoSweepPolicy", err)
	}
	setPolicy(t, db, nativeID, "10")
	setPolicy(t, db, tokenID, "1")

	var tokenKey string
	if err := db.Raw(`SELECT asset_key FROM chain_assets WHERE id = ?`, tokenID).
		Scan(&tokenKey).Error; err != nil {
		t.Fatal(err)
	}
	_, err := removePolicy(db, nativeID)
	if !errors.Is(err, ErrNativeSweepHasTokens) || !strings.Contains(err.Error(), tokenKey) {
		t.Fatalf("removing the native policy under a token returned %v, "+
			"want ErrNativeSweepHasTokens naming %s", err, tokenKey)
	}
	if got := sweepState(t, db, nativeID); got != "true 10 0" {
		t.Fatalf("a refused removal still changed the native asset to %q", got)
	}

	auditID, err := removePolicy(db, tokenID)
	if err != nil || auditID == uuid.Nil {
		t.Fatalf("remove the token policy: audit=%s err=%v", auditID, err)
	}
	if got := sweepState(t, db, tokenID); got != "false - -" {
		t.Fatalf("after removal the token is %q, want no capability and no policy", got)
	}
	if _, err := removePolicy(db, nativeID); err != nil {
		t.Fatalf("remove the native policy once no token needs it: %v", err)
	}
	if got := sweepState(t, db, nativeID); got != "false - -" {
		t.Fatalf("after removal the native asset is %q, want nothing left", got)
	}

	var removed int64
	if err := db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE action = 'chain_asset.sweep_policy_removed'
		   AND before_state->>'minimum_sweep_amount' IS NOT NULL
		   AND after_state->>'sweep_enabled' = 'false'`).Scan(&removed).Error; err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Fatalf("audit trail holds %d removals with their thresholds, want 2", removed)
	}
}

// TestATokenPolicyCannotLandWhileItsNativePolicyIsRemoved: the write skew
// between the two checks. The removal holds the native policy uncommitted; the
// token's check must wait for it and then see it gone.
func TestATokenPolicyCannotLandWhileItsNativePolicyIsRemoved(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	nativeID := nativeAssetID(t, db, blockchainID)
	setPolicy(t, db, nativeID, "10")

	removal := db.Begin()
	defer removal.Rollback()
	if err := removal.Exec(`DELETE FROM chain_sweep_policies WHERE chain_asset_id = ?`,
		nativeID).Error; err != nil {
		t.Fatal(err)
	}
	if err := removal.Exec(`UPDATE chain_asset_states SET sweep_enabled = false
		WHERE chain_asset_id = ?`, nativeID).Error; err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := SetSweepPolicy(context.Background(), db, SetSweepPolicyRequest{
			ChainAssetID: tokenID, MinimumSweepAmount: "1", RetainAmount: "0",
			Operator: "treasury@example.com", Reason: "racing the removal",
		}, evmsweep.ValidateEnteredPolicy)
		result <- err
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock' AND datname = current_database()
			   AND query ILIKE '%FOR KEY SHARE OF policy%'`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("the token policy did not wait for the native removal: err=%v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the token policy never blocked on the native policy")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := removal.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, ErrTokenSweepNeedsNative) {
		t.Fatalf("after the native removal committed, the token policy returned %v, "+
			"want ErrTokenSweepNeedsNative", err)
	}
	if got := sweepState(t, db, tokenID); got != "false - -" {
		t.Fatalf("the token is %q, want no policy without a native one", got)
	}
}

// TestTheSweepPolicyDoorRunsAsTheRoleItActuallyHas: the console door writes as
// fiatless_runtime, and everything else here runs as the schema owner.
func TestTheSweepPolicyDoorRunsAsTheRoleItActuallyHas(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	nativeID := nativeAssetID(t, db, blockchainID)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		setPolicy(t, runtime, nativeID, "10")
		setPolicy(t, runtime, tokenID, "1")
		setPolicy(t, runtime, tokenID, "2")
		if _, err := removePolicy(runtime, tokenID); err != nil {
			t.Fatalf("remove as %s: %v", testutil.PostgresRuntimeRole, err)
		}
	})
	if got := sweepState(t, db, nativeID); got != "true 10 0" {
		t.Fatalf("the native asset is %q, want its policy", got)
	}
	if got := sweepState(t, db, tokenID); got != "false - -" {
		t.Fatalf("the token is %q, want its policy removed", got)
	}
}
