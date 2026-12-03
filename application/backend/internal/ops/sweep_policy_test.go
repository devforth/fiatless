package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/models"
	"fiatless/internal/sweeps"
	"fiatless/internal/testutil"
)

func listedUSDT(t *testing.T, db *gorm.DB) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	blockchainID, coinCode := tronNetwork(t, db)
	admitted, err := AdmitAsset(ctx, db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Describer: testutil.TokenContract{Decimals: 6}, Coin: coinCode,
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
		SELECT COALESCE(policy.enabled, false)::text || ' ' ||
		       COALESCE(policy.minimum_sweep_amount::text, '-') || ' ' ||
		       COALESCE(policy.retain_amount::text, '-')
		  FROM chain_assets AS asset
		  LEFT JOIN chain_sweep_policies AS policy
		    ON policy.chain_asset_id = asset.id
		 WHERE asset.id = ?`, assetID).Scan(&state).Error; err != nil {
		t.Fatalf("read sweep state: %v", err)
	}
	return state
}

func TestSetSweepPolicyGrantsTheCapabilityAndThePolicyTogether(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	blockchainID, assetID := listedUSDT(t, db)

	if got := sweepState(t, db, assetID); got != "false - -" {
		t.Fatalf("a freshly listed token is %q, want no capability and no policy", got)
	}

	_, err := SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: "1", RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "token before native",
	}, sweeps.ValidateEnteredPolicy)
	if !errors.Is(err, ErrTokenSweepNeedsNative) {
		t.Fatalf("a token policy with no native policy returned %v, "+
			"want ErrTokenSweepNeedsNative", err)
	}
	if got := sweepState(t, db, assetID); got != "false - -" {
		t.Fatalf("a refused token policy still changed the asset to %q", got)
	}

	if _, err := SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID:       nativeAssetID(t, db, blockchainID),
		MinimumSweepAmount: "10", RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "consolidate TRX",
	}, sweeps.ValidateEnteredPolicy); err != nil {
		t.Fatalf("set the native policy: %v", err)
	}

	// Stored canonical: the loader hands the planner what is stored, and its policy set refuses "1.0".
	written, err := SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: "1.0", RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "consolidate USDT above 1",
	}, sweeps.ValidateEnteredPolicy)
	if err != nil {
		t.Fatalf("set the policy: %v", err)
	}
	if written.MinimumSweepAmount != "1" || written.RetainAmount != "0" {
		t.Fatalf("written = %+v, want the canonical amounts 1 and 0", written)
	}
	if got := sweepState(t, db, assetID); got != "true 1 0" {
		t.Fatalf("after setting, the asset is %q, want the capability AND the policy", got)
	}

	if _, err := SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: "2.50", RetainAmount: "0.5",
		Operator: "treasury@example.com", Reason: "raise the threshold",
	}, sweeps.ValidateEnteredPolicy); err != nil {
		t.Fatalf("replace the policy: %v", err)
	}
	if got := sweepState(t, db, assetID); got != "true 2.5 0.5" {
		t.Fatalf("after replacing, the asset is %q, want the new thresholds", got)
	}

	// Finer than the token can hold: the lane would accept it at composition and skip it at every claim.
	_, err = SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: "0.0000001", RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "should not be admitted",
	}, sweeps.ValidateEnteredPolicy)
	if !errors.Is(err, ErrInvalidSweepPolicy) || !strings.Contains(err.Error(), "precision") {
		t.Fatalf("an over-precise threshold returned %v, want the precision refusal", err)
	}
	if got := sweepState(t, db, assetID); got != "true 2.5 0.5" {
		t.Fatalf("a refused policy still changed the asset to %q", got)
	}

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
		Contract: usdtNile, Decimals: 6, Describer: testutil.TokenContract{Decimals: 6}, Coin: coinCode,
		Operator: "listing@example.com", Reason: "admitted, not yet verified",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}

	_, err = SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: admitted.ChainAssetID, MinimumSweepAmount: "1", RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "too early",
	}, sweeps.ValidateEnteredPolicy)
	if !errors.Is(err, ErrAssetNotActive) {
		t.Fatalf("a pending asset returned %v, want ErrAssetNotActive", err)
	}

	_, err = SetSweepPolicy(ctx, db, SetSweepPolicyRequest{
		ChainAssetID: admitted.ChainAssetID, MinimumSweepAmount: "1", RetainAmount: "0",
		Operator: "  ", Reason: "no name given",
	}, sweeps.ValidateEnteredPolicy)
	if err == nil || !strings.Contains(err.Error(), "operator and a reason") {
		t.Fatalf("an anonymous policy returned %v, want a refusal", err)
	}
}

func setPolicy(t *testing.T, db *gorm.DB, assetID uuid.UUID, minimum string) {
	t.Helper()
	if _, err := SetSweepPolicy(context.Background(), db, SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: minimum, RetainAmount: "0",
		Operator: "treasury@example.com", Reason: "consolidate",
	}, sweeps.ValidateEnteredPolicy); err != nil {
		t.Fatalf("set policy: %v", err)
	}
}

func removePolicy(db *gorm.DB, assetID uuid.UUID) (uuid.UUID, error) {
	return RemoveSweepPolicy(context.Background(), db, RemoveSweepPolicyRequest{
		ChainAssetID: assetID, Operator: "treasury@example.com", Reason: "stop consolidating",
	})
}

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
	// MONEY-1: off keeps the row and its amounts.
	if got := sweepState(t, db, tokenID); got != "false 1 0" {
		t.Fatalf("after removal the token is %q, want its row kept and switched off", got)
	}
	if _, err := removePolicy(db, tokenID); !errors.Is(err, ErrNoSweepPolicy) {
		t.Fatalf("switching off a row already off returned %v, want ErrNoSweepPolicy", err)
	}
	if _, err := removePolicy(db, nativeID); err != nil {
		t.Fatalf("remove the native policy once no token needs it: %v", err)
	}
	if got := sweepState(t, db, nativeID); got != "false 10 0" {
		t.Fatalf("after removal the native asset is %q, want its row kept and switched off", got)
	}
	// A person's set turns a row that was off back on.
	setPolicy(t, db, nativeID, "12")
	if got := sweepState(t, db, nativeID); got != "true 12 0" {
		t.Fatalf("after a new set the native asset is %q, want its row on with the new minimum", got)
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

// Every row that names an asset key-shares it until its writer commits, as each payment the scanner records does: no
// door on the asset waits for one.
func TestNoAssetDoorWaitsForTheRowsThatNameTheAsset(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	nativeID := nativeAssetID(t, db, blockchainID)
	testutil.MustExec(t, db, `UPDATE chain_assets SET withdraw_enabled = false WHERE id = ?`, nativeID)
	testutil.MustExec(t, db, `UPDATE chain_assets SET state = 'pending_validation', reason_code = 'test',
		deposit_enabled = false, withdraw_enabled = false WHERE id = ?`, tokenID)
	scanner := db.Begin()
	defer scanner.Rollback()
	testutil.MustExec(t, scanner, `SELECT 1 FROM chain_assets WHERE id IN (?, ?) FOR KEY SHARE`, nativeID, tokenID)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const operator, reason = "treasury@example.com", "beside the scanner"
	if _, err := EnableAsset(ctx, db, EnableAssetRequest{BlockchainID: blockchainID, ChainAssetID: tokenID, Deposit: true,
		Operator: operator, Reason: reason, VerificationSource: "test"}); err != nil {
		t.Errorf("enable the asset: %v", err)
	}
	if _, err := EnableAssetWithdraw(ctx, db, EnableCapabilityRequest{ChainAssetID: nativeID, Operator: operator,
		Reason: reason}); err != nil {
		t.Errorf("turn payouts on: %v", err)
	}
	if _, err := SetSweepPolicy(ctx, db, SetSweepPolicyRequest{ChainAssetID: nativeID, MinimumSweepAmount: "1",
		RetainAmount: "0", Operator: operator, Reason: reason}, sweeps.ValidateEnteredPolicy); err != nil {
		t.Errorf("set the sweep policy: %v", err)
	}
	if _, err := RemoveSweepPolicy(ctx, db, RemoveSweepPolicyRequest{ChainAssetID: nativeID, Operator: operator,
		Reason: reason}); err != nil {
		t.Errorf("remove the sweep policy: %v", err)
	}
}

// The native's off holds its row switched off, uncommitted: a plain UPDATE, which KEY SHARE would not wait for. The
// token check must wait, then see it off.
func TestATokenPolicyCannotLandWhileItsNativePolicyIsRemoved(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	nativeID := nativeAssetID(t, db, blockchainID)
	setPolicy(t, db, nativeID, "10")

	removal := db.Begin()
	defer removal.Rollback()
	if err := removal.Exec(`UPDATE chain_sweep_policies SET enabled = false WHERE chain_asset_id = ?`,
		nativeID).Error; err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := SetSweepPolicy(context.Background(), db, SetSweepPolicyRequest{
			ChainAssetID: tokenID, MinimumSweepAmount: "1", RetainAmount: "0",
			Operator: "treasury@example.com", Reason: "racing the removal",
		}, sweeps.ValidateEnteredPolicy)
		result <- err
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock' AND datname = current_database()
			   AND query ILIKE '%FOR SHARE OF policy%'`).Scan(&waiting).Error; err != nil {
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

// The other order: a token's set holds its native's row FOR SHARE, its own row written and uncommitted. The native's
// off locks that row before it reads the tokens, so it waits, then sees the token and refuses.
func TestANativePolicyCannotBeSwitchedOffWhileATokenPolicyLands(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	nativeID := nativeAssetID(t, db, blockchainID)
	setPolicy(t, db, nativeID, "10")

	landing := db.Begin()
	defer landing.Rollback()
	testutil.MustExec(t, landing, `
		SELECT 1 FROM chain_sweep_policies WHERE chain_asset_id = ? AND enabled FOR SHARE`, nativeID)
	testutil.MustExec(t, landing, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, created_by, change_reason)
		VALUES (?, ?, 1, 'treasury@example.com', 'racing the off')`, tokenID, blockchainID)

	result := make(chan error, 1)
	go func() {
		_, err := removePolicy(db, nativeID)
		result <- err
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock' AND datname = current_database()`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("the native's off did not wait for the token's set: err=%v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the native's off never blocked on the token's set")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := landing.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, ErrNativeSweepHasTokens) {
		t.Fatalf("after the token's set committed, the native's off returned %v, want ErrNativeSweepHasTokens", err)
	}
	if got := sweepState(t, db, nativeID); got != "true 10 0" {
		t.Fatalf("the native asset is %q, want its row still on", got)
	}
}

// Everything else here runs as the schema owner; the console door writes as fiatless_runtime.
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
	if got := sweepState(t, db, tokenID); got != "false 2 0" {
		t.Fatalf("the token is %q, want its row kept and switched off", got)
	}
}

// The terminal sets and removes a policy as the console's door does.
func TestSweepPoliciesAreSetAndRemovedFromATerminal(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	nativeID := nativeAssetID(t, db, blockchainID)
	var out strings.Builder
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		terminal := func(args ...string) error {
			out.Reset()
			return Run(context.Background(), runtime, Dependencies{SweepPolicyRules: sweeps.ValidateEnteredPolicy}, &out,
				append(args, "-operator", "treasury@example.com", "-reason", "pilot consolidation"))
		}
		if err := terminal("set-sweep-policy", "-asset", tokenID.String(), "-minimum", "1"); !errors.Is(
			err, ErrTokenSweepNeedsNative) {
			t.Fatalf("a token before its native asset returned %v, want ErrTokenSweepNeedsNative", err)
		}
		if err := terminal("set-sweep-policy", "-asset", nativeID.String(), "-minimum", "10"); err != nil {
			t.Fatalf("set the native policy: %v", err)
		}
		// The policy is read live: the operator is told it needs no restart.
		if !strings.Contains(out.String(), "applies at the planner's next pass, with no restart") {
			t.Fatalf("the operator is not told the policy applies at the next pass:\n%s", out.String())
		}
		if err := terminal("set-sweep-policy", "-asset", tokenID.String(),
			"-minimum", "1", "-retain", "0.5"); err != nil {
			t.Fatalf("set the token policy: %v", err)
		}
		if got := sweepState(t, db, tokenID); got != "true 1 0.5" {
			t.Fatalf("the token is %q, want its capability and the amounts typed", got)
		}
		if err := terminal("remove-sweep-policy", "-asset", nativeID.String()); !errors.Is(
			err, ErrNativeSweepHasTokens) {
			t.Fatalf("removing the native policy under a token returned %v, want ErrNativeSweepHasTokens", err)
		}
		if err := terminal("remove-sweep-policy", "-asset", tokenID.String()); err != nil {
			t.Fatalf("remove the token policy: %v", err)
		}
	})
	if got := sweepState(t, db, nativeID); got != "true 10 0" {
		t.Fatalf("the native asset is %q, want its policy", got)
	}
	if got := sweepState(t, db, tokenID); got != "false 1 0.5" {
		t.Fatalf("the token is %q, want its row kept and switched off", got)
	}
	var audited int64
	if err := db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE actor_id = 'cli:treasury@example.com'
		   AND action IN ('chain_asset.sweep_policy', 'chain_asset.sweep_policy_removed')
	`).Scan(&audited).Error; err != nil || audited != 3 {
		t.Fatalf("the terminal's operator is named on %d sweep policy decisions (%v), want the 3 that landed", audited, err)
	}
	if got := sweepPolicyAuthor(t, db, nativeID); got != "cli:treasury@example.com" {
		t.Fatalf("the native policy was written by %q, want the terminal's operator apart from any console key", got)
	}
}

func sweepPolicyAuthor(t *testing.T, db *gorm.DB, assetID uuid.UUID) string {
	t.Helper()
	var author string
	if err := db.Raw(`SELECT created_by FROM chain_sweep_policies WHERE chain_asset_id = ?`, assetID).
		Scan(&author).Error; err != nil {
		t.Fatal(err)
	}
	return author
}

// The console's reason rule, in ops so the terminal's doors check it too: what either refuses writes nothing.
func TestBothSweepPolicyDoorsRefuseTheReasonsTheConsoleRefuses(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	nativeID := nativeAssetID(t, db, blockchainID)
	setPolicy(t, db, nativeID, "10")
	audits := func() int64 {
		var count int64
		if err := db.Raw(`SELECT count(*) FROM audit_events WHERE action LIKE 'chain_asset.sweep_policy%'`).
			Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := audits()
	terminal := func(args ...string) error {
		return Run(context.Background(), db, Dependencies{SweepPolicyRules: sweeps.ValidateEnteredPolicy},
			&strings.Builder{}, args)
	}
	// Characters, not bytes: 201 Cyrillic letters are too long, 200 are not. Invalid UTF-8 is named.
	for name, reason := range map[string]string{
		"blank": "   ", "too long": strings.Repeat("r", 201), "a line break": "consolidate\nnow", "a bell": "ring\a",
		"201 letters of two bytes": strings.Repeat("я", 201), "a bidi override": "consolidate \u202etsuj\u202c now",
		"zero-width spaces": "\u200bok\u200b", "invalid UTF-8": "consolidate \xff now",
	} {
		want := ErrInvalidSweepReason
		if name == "invalid UTF-8" {
			want = ErrSweepReasonNotUTF8
		}
		set := []string{"set-sweep-policy", "-asset", tokenID.String(), "-minimum", "1", "-operator", "ops", "-reason", reason}
		if err := terminal(set...); !errors.Is(err, want) {
			t.Errorf("the terminal set a policy with %s as its reason: %v", name, err)
		}
		remove := []string{"remove-sweep-policy", "-asset", nativeID.String(), "-operator", "ops", "-reason", reason}
		if err := terminal(remove...); !errors.Is(err, want) {
			t.Errorf("the terminal removed a policy with %s as its reason: %v", name, err)
		}
	}
	for operator, refusal := range map[string]string{
		" ": "-operator must be 1 to 200 printable characters", "ops\nroot": "-operator must be 1 to 200 printable characters",
		"o\u200bps": "-operator must be 1 to 200 printable characters", "ops\xff": "-operator is not UTF-8 text",
	} {
		err := terminal("remove-sweep-policy", "-asset", nativeID.String(), "-operator", operator, "-reason", "stop")
		if err == nil || !strings.Contains(err.Error(), refusal) {
			t.Errorf("the terminal took %q as its operator: %v", operator, err)
		}
	}
	if err := terminal("set-sweep-policy", "-asset", tokenID.String(), "-minimum", "1", "-operator", "ops",
		"-reason", strings.Repeat("я", 200)); err != nil {
		t.Fatalf("a reason of 200 two-byte letters was refused: %v", err)
	}
	if got := sweepState(t, db, nativeID); got != "true 10 0" {
		t.Fatalf("the native policy is %q, want it untouched by the refused removals", got)
	}
	if got := audits(); got != before+1 {
		t.Fatalf("%d audit rows for %d decisions that landed", got-before, 1)
	}
}
