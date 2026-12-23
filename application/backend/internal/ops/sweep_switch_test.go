package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Values the sweep defaults table owns; here only whether the network writes them.
func testSweepDefaults(_, _ string, standard models.AssetStandard, _ string) (string, string, bool) {
	if standard == models.AssetStandardNative {
		return "10", "0", true
	}
	return "1", "0", true
}

func noTokenDefault(namespace, reference string, standard models.AssetStandard, coin string) (string, string, bool) {
	if standard != models.AssetStandardNative {
		return "", "", false
	}
	return testSweepDefaults(namespace, reference, standard, coin)
}

func reconcile(t *testing.T, db *gorm.DB, networkID uuid.UUID) int {
	t.Helper()
	written, err := ReconcileSweepDefaults(context.Background(), db, []uuid.UUID{networkID},
		testSweepDefaults, sweeps.ValidateEnteredPolicy)
	if err != nil {
		t.Fatalf("reconcile the defaults: %v", err)
	}
	return written
}

func autoSweepAudits(t *testing.T, db *gorm.DB, assetID uuid.UUID) int64 {
	t.Helper()
	var count int64
	if err := db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE target_id = ? AND action = 'chain_asset.sweep_policy'
		   AND actor_type = 'system' AND actor_id = 'system:auto-sweep'`, assetID.String()).
		Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func switchTo(db *gorm.DB, networkID uuid.UUID, enabled bool, reason string) (SweepSwitch, error) {
	return SetSweepSwitch(context.Background(), db, SetSweepSwitchRequest{
		NetworkID: networkID, Enabled: enabled, Operator: "operator:console", Reason: reason,
	}, testSweepDefaults, sweeps.ValidateEnteredPolicy)
}

func TestTheNetworkWritesItsDefaultsOnceNativeFirstAndLeavesAPersonsPolicy(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	nativeID := nativeAssetID(t, db, blockchainID)

	// The token sorts after its native: written in one pass, it finds the native policy it needs.
	if written := reconcile(t, db, blockchainID); written != 2 {
		t.Fatalf("a new install wrote %d defaults, want the native's and the token's", written)
	}
	if native, token := sweepState(t, db, nativeID), sweepState(t, db, tokenID); native != "true 10 0" ||
		token != "true 1 0" {
		t.Fatalf("after the defaults the native is %q and the token %q", native, token)
	}
	if natives, tokens := autoSweepAudits(t, db, nativeID), autoSweepAudits(t, db, tokenID); natives != 1 ||
		tokens != 1 {
		t.Fatalf("audit rows: native %d, token %d, want one each under the system's name", natives, tokens)
	}

	if written := reconcile(t, db, blockchainID); written != 0 {
		t.Fatalf("a second tick wrote %d defaults, want none", written)
	}
	setPolicy(t, db, tokenID, "5")
	if written := reconcile(t, db, blockchainID); written != 0 || sweepState(t, db, tokenID) != "true 5 0" {
		t.Fatalf("a tick wrote %d and left the person's token policy as %q", written, sweepState(t, db, tokenID))
	}
	if tokens := autoSweepAudits(t, db, tokenID); tokens != 1 {
		t.Fatalf("%d default audit rows for the token, want the first one only", tokens)
	}
}

// A person's removal is recorded, so two ticks later the asset still has no policy and no default audit row.
func TestARemovedPolicyIsNeverWrittenBackByTheDefault(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	reconcile(t, db, blockchainID)

	if _, err := removePolicy(db, tokenID); err != nil {
		t.Fatalf("remove the token's policy: %v", err)
	}
	var stopped string
	if err := db.Raw(`SELECT changed_by || ': ' || change_reason FROM chain_sweep_policies WHERE chain_asset_id = ?`,
		tokenID).Scan(&stopped).Error; err != nil || stopped != "treasury@example.com: stop consolidating" {
		t.Fatalf("the stopped row says %q (%v), want who stopped it and why", stopped, err)
	}
	for tick := range 2 {
		if written := reconcile(t, db, blockchainID); written != 0 {
			t.Fatalf("tick %d wrote %d defaults over a person's removal", tick, written)
		}
	}
	if got := sweepState(t, db, tokenID); got != "false 1 0" {
		t.Fatalf("the removed token is %q, want its default row kept and switched off", got)
	}
	if tokens := autoSweepAudits(t, db, tokenID); tokens != 1 {
		t.Fatalf("%d default audit rows for the token, want only the one before the removal", tokens)
	}

	// The person's own minimum turns the row back on; a second removal stops it again.
	setPolicy(t, db, tokenID, "3")
	if got := sweepState(t, db, tokenID); got != "true 3 0" {
		t.Fatalf("after a person's policy the token is %q, want it on at their minimum", got)
	}
	if _, err := removePolicy(db, tokenID); err != nil {
		t.Fatal(err)
	}
	if written := reconcile(t, db, blockchainID); written != 0 || sweepState(t, db, tokenID) != "false 3 0" {
		t.Fatalf("after the second removal a tick wrote %d", written)
	}
}

// The first writer holds the asset uncommitted; the second must wait on its lock, then find the policy and write nothing.
func TestTwoReplicasWritingADefaultLeaveOneRowAndOneAuditRow(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := listedUSDT(t, db)
	nativeID := nativeAssetID(t, db, blockchainID)

	first := db.Begin()
	defer first.Rollback()
	if err := first.Exec(`SELECT 1 FROM chain_assets WHERE id = ? FOR NO KEY UPDATE`, nativeID).
		Error; err != nil {
		t.Fatal(err)
	}
	if err := first.Exec(`
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
		                                  changed_by, change_reason)
		VALUES (?, ?, 7, 0, 'system:auto-sweep', 'the other replica')`, nativeID, blockchainID).Error; err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := ReconcileSweepDefaults(context.Background(), db, []uuid.UUID{blockchainID},
			noTokenDefault, sweeps.ValidateEnteredPolicy)
		result <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock' AND datname = current_database()
			   AND query ILIKE '%FOR NO KEY UPDATE OF asset%'`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("the second replica did not wait for the first: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the second replica never blocked on the asset")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := first.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("the second replica: %v", err)
	}
	if got := sweepState(t, db, nativeID); got != "true 7 0" {
		t.Fatalf("the native is %q, want the first replica's row", got)
	}
	if audits := autoSweepAudits(t, db, nativeID); audits != 0 {
		t.Fatalf("the replica that wrote nothing left %d audit rows", audits)
	}
}

func TestTheSweepSwitchKeepsEveryPolicyAndTurningItOnWritesTheDefaults(t *testing.T) {
	db := testutilDB(t)
	ctx := context.Background()
	blockchainID, tokenID := listedUSDT(t, db)
	nativeID := nativeAssetID(t, db, blockchainID)
	setPolicy(t, db, nativeID, "10")

	for round := range 2 {
		off, err := switchTo(db, blockchainID, false, "fee spike")
		if err != nil || off.Enabled || off.AuditEventID == uuid.Nil || len(off.NeedsMinimum) != 0 {
			t.Fatalf("turn off (round %d): %+v %v", round, off, err)
		}
	}
	var switches []bool
	if err := db.Raw(`SELECT enabled FROM chain_sweep_switches WHERE blockchain_id = ?`, blockchainID).
		Scan(&switches).Error; err != nil || len(switches) != 1 || switches[0] {
		t.Fatalf("the switch rows are %v (%v), want one, off", switches, err)
	}
	if got := sweepState(t, db, nativeID); got != "true 10 0" {
		t.Fatalf("off took the native's policy: %q", got)
	}
	if written := reconcile(t, db, blockchainID); written != 0 || sweepState(t, db, tokenID) != "false - -" {
		t.Fatalf("a tick wrote %d defaults on a network turned off", written)
	}

	on, err := SetSweepSwitch(ctx, db, SetSweepSwitchRequest{
		NetworkID: blockchainID, Enabled: true, Operator: "operator:console", Reason: "fees are back",
	}, noTokenDefault, sweeps.ValidateEnteredPolicy)
	if err != nil || !on.Enabled || len(on.NeedsMinimum) != 1 || on.NeedsMinimum[0] != tokenID {
		t.Fatalf("turn on with no token default: %+v %v, want the token named as needing a minimum", on, err)
	}
	if on, err = switchTo(db, blockchainID, true, "and its default"); err != nil || len(on.NeedsMinimum) != 0 {
		t.Fatalf("turn on with a token default: %+v %v", on, err)
	}
	if native, token := sweepState(t, db, nativeID), sweepState(t, db, tokenID); native != "true 10 0" ||
		token != "true 1 0" {
		t.Fatalf("on: native %q, token %q, want the person's native policy and the token's default", native, token)
	}

	var trail []struct {
		Before string `gorm:"column:before"`
		After  string `gorm:"column:after"`
		Reason string `gorm:"column:reason"`
	}
	if err := db.Raw(`
		SELECT before_state->>'auto_sweep' AS before, after_state->>'auto_sweep' AS after,
		       metadata->>'reason' AS reason
		  FROM audit_events WHERE action = 'blockchain.sweep_switch' AND target_id = ?
		 ORDER BY occurred_at`, blockchainID.String()).Scan(&trail).Error; err != nil {
		t.Fatal(err)
	}
	if len(trail) != 4 || trail[0].Before != "true" || trail[0].After != "false" || trail[1].Before != "false" ||
		trail[2].After != "true" || trail[3].Before != "true" || trail[0].Reason != "fee spike" {
		t.Fatalf("the switch's audit trail = %+v, want one row per write", trail)
	}
}

func TestTheSweepSwitchRefusesWhatItCannotRecord(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := listedUSDT(t, db)
	if _, err := switchTo(db, uuid.New(), false, "nobody"); !errors.Is(err, ErrSweepNetworkNotFound) {
		t.Fatalf("an unknown network returned %v", err)
	}
	for _, reason := range []string{"", "  ", "pay \u202eout", "a\u0007b", string([]byte{0xff})} {
		if _, err := switchTo(db, blockchainID, false, reason); !errors.Is(err, ErrInvalidSweepPolicy) {
			t.Fatalf("reason %q returned %v, want the shared reason refusal", reason, err)
		}
	}
	if _, err := SetSweepSwitch(context.Background(), db, SetSweepSwitchRequest{
		NetworkID: blockchainID, Operator: " ", Reason: "anonymous",
	}, testSweepDefaults, sweeps.ValidateEnteredPolicy); !errors.Is(err, ErrInvalidSweepPolicy) {
		t.Fatalf("an anonymous switch returned %v", err)
	}
	var rows, audits int64
	if err := db.Raw(`SELECT (SELECT count(*) FROM chain_sweep_switches),
	                         (SELECT count(*) FROM audit_events WHERE action = 'blockchain.sweep_switch')`).
		Row().Scan(&rows, &audits); err != nil || rows != 0 || audits != 0 {
		t.Fatalf("refusals left %d switch rows and %d audit rows (%v)", rows, audits, err)
	}
}

// The door writes the pace as the runtime role, audited, keeps the switch as it was (no row reads as
// on), clears with 0 and refuses what it cannot record.
func TestTheSweepIntervalDoorSetsClearsAndRefuses(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := listedUSDT(t, db)
	set := func(conn *gorm.DB, minutes int64, reason string) (SweepSwitch, error) {
		return SetSweepInterval(context.Background(), conn, SetSweepIntervalRequest{
			NetworkID: blockchainID, Minutes: minutes, Operator: "operator:test", Reason: reason,
		})
	}
	for _, minutes := range []int64{-1, MaximumSweepIntervalMinutes + 1} {
		if _, err := set(db, minutes, "out of range"); !errors.Is(err, ErrInvalidSweepPolicy) {
			t.Fatalf("an interval of %d returned %v, want a refusal", minutes, err)
		}
	}
	if _, err := set(db, 30, " "); !errors.Is(err, ErrInvalidSweepPolicy) {
		t.Fatalf("a blank reason returned %v", err)
	}
	if _, err := SetSweepInterval(context.Background(), db, SetSweepIntervalRequest{
		NetworkID: uuid.New(), Minutes: 30, Operator: "operator:test", Reason: "pace the fees",
	}); !errors.Is(err, ErrSweepNetworkNotFound) {
		t.Fatalf("an unknown network returned %v", err)
	}
	stored := func() (bool, *int64) {
		t.Helper()
		var row struct {
			Enabled         bool   `gorm:"column:enabled"`
			IntervalMinutes *int64 `gorm:"column:interval_minutes"`
		}
		if err := db.Raw(`SELECT enabled, interval_minutes FROM chain_sweep_switches WHERE blockchain_id = ?`,
			blockchainID).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row.Enabled, row.IntervalMinutes
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		answer, err := set(runtime, 90, "pace the fees")
		if err != nil || !answer.Enabled || answer.IntervalMinutes == nil || *answer.IntervalMinutes != 90 ||
			answer.AuditEventID == uuid.Nil {
			t.Fatalf("set 90 minutes as %s = %+v, %v", testutil.PostgresRuntimeRole, answer, err)
		}
	})
	if enabled, minutes := stored(); !enabled || minutes == nil || *minutes != 90 {
		t.Fatalf("stored on=%t interval=%v, want on and 90", enabled, minutes)
	}
	if _, err := switchTo(db, blockchainID, false, "off for a while"); err != nil {
		t.Fatal(err)
	}
	if answer, err := set(db, 0, "every tick"); err != nil || answer.Enabled || answer.IntervalMinutes != nil {
		t.Fatalf("clear = %+v, %v; want the interval gone and the switch left off", answer, err)
	}
	if enabled, minutes := stored(); enabled || minutes != nil {
		t.Fatalf("stored on=%t interval=%v after clearing, want off and none", enabled, minutes)
	}
	var audits int64
	if err := db.Raw(`SELECT count(*) FROM audit_events WHERE action = 'blockchain.sweep_interval'`).
		Scan(&audits).Error; err != nil || audits != 2 {
		t.Fatalf("interval audit rows = %d (%v), want 2", audits, err)
	}
	if err := db.Exec(`UPDATE chain_sweep_switches SET interval_minutes = 0 WHERE blockchain_id = ?`, blockchainID).
		Error; err == nil || !strings.Contains(err.Error(), "ck_chain_sweep_switches_interval") {
		t.Fatalf("a zero interval in the table = %v, want ck_chain_sweep_switches_interval", err)
	}
}

// Each refusal names its own constraint: a misspelled column would be refused too, by a different name.
func TestTheSwitchAndPolicyTablesRefuseByConstraintName(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	switchRow := `INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason, created_at, updated_at)
		VALUES (?, false, ?, ?, ?, ?)`
	stoppedRow := `INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, changed_by,
		       change_reason, enabled)
		VALUES (?, ?, 1, ?, ?, false)`
	now := time.Now()
	for _, c := range []struct {
		constraint, query string
		args              []any
	}{
		{"ck_chain_sweep_switches_changed_by", switchRow, []any{blockchainID, " ", "why", now, now}},
		{"ck_chain_sweep_switches_reason", switchRow, []any{blockchainID, "operator:x", " ", now, now}},
		{"ck_chain_sweep_switches_times", switchRow, []any{blockchainID, "operator:x", "why", now, now.Add(-time.Second)}},
		{"fk_chain_sweep_switches_blockchain", switchRow, []any{uuid.New(), "operator:x", "why", now, now}},
		{"ck_chain_sweep_policies_changed_by", stoppedRow, []any{tokenID, blockchainID, "  ", "why"}},
		{"ck_chain_sweep_policies_reason", stoppedRow, []any{tokenID, blockchainID, "operator:x", ""}},
		{"fk_chain_sweep_policies_asset", stoppedRow, []any{tokenID, uuid.New(), "operator:x", "why"}},
	} {
		if err := db.Exec(c.query, c.args...).Error; err == nil || !strings.Contains(err.Error(), c.constraint) {
			t.Errorf("want a refusal by %s, got %v", c.constraint, err)
		}
	}
	if err := db.Exec(switchRow, blockchainID, "operator:x", "why", now, now).Error; err != nil {
		t.Fatalf("the well-formed switch row the refusals differ from was refused: %v", err)
	}
	if err := db.Exec(stoppedRow, tokenID, blockchainID, "operator:x", "why").Error; err != nil {
		t.Fatalf("the well-formed stopped row the refusals differ from was refused: %v", err)
	}
}

// The backend writes all three as fiatless_runtime; a missing grant fails only here.
func TestTheSwitchTheDefaultsAndTheDeclineRunAsTheRoleTheyActuallyHave(t *testing.T) {
	db := testutilDB(t)
	blockchainID, tokenID := listedUSDT(t, db)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if written := reconcile(t, runtime, blockchainID); written != 2 {
			t.Fatalf("wrote %d defaults as %s", written, testutil.PostgresRuntimeRole)
		}
		if _, err := removePolicy(runtime, tokenID); err != nil {
			t.Fatalf("decline as %s: %v", testutil.PostgresRuntimeRole, err)
		}
		setPolicy(t, runtime, tokenID, "2")
		for _, enabled := range []bool{false, true} {
			if _, err := switchTo(runtime, blockchainID, enabled, "role check"); err != nil {
				t.Fatalf("switch to %t as %s: %v", enabled, testutil.PostgresRuntimeRole, err)
			}
		}
	})
}
