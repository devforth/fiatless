package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// TestSweepReachabilityMigration38RoundTrip proves the surface applies and
// removes cleanly.
func TestSweepReachabilityMigration38RoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 38)
	if migration38ItemGuardAllowsExpiredSkip(t, db) {
		t.Fatal("the reserved->skipped arm survived the migration 38 downgrade")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 38)
	if !migration38ItemGuardAllowsExpiredSkip(t, db) {
		t.Fatal("the reserved->skipped arm is missing after migration 38")
	}
}

// TestTheExpiredUnsentExitIsReachableAtAll is the regression for a defect
// migration 36 shipped: a terminal that could not commit by any ordering.
//
// The exit needs the item on `skipped` — assert_evm_sweep_execution_parent_consistency
// requires it. But protect_evm_sweep_item_pre_sign_lifecycle permitted only
// queued->{reserved,skipped,cancelled} and reserved->cancelled, and migration 36
// rewrote six lifecycle functions without touching that one. At exit time the item
// is `reserved`, so the UPDATE raised 23514; and leaving it `reserved` tripped
// migration 36's own parent barrier. Neither ordering committed.
//
// Nothing caught it because nothing exercises the exit yet: it depends on a Tron
// sidecar row no writer produces. So this test asserts the transition table
// directly, which is the only thing that can fail today.
func TestTheExpiredUnsentExitIsReachableAtAll(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration38FunctionBody(t, db, "protect_evm_sweep_item_pre_sign_lifecycle")
	if body == "" {
		t.Fatal("the item lifecycle guard is missing")
	}
	// The transition must exist...
	if !strings.Contains(body, "OLD.status = 'reserved' AND NEW.status = 'skipped'") {
		t.Fatalf("reserved->skipped is still forbidden, so the exit cannot commit:\n%s", body)
	}
	// ...and every guard the function had before must have survived the restatement.
	for name, required := range map[string]string{
		"identity immutability": "EVM sweep item identity is immutable",
		"terminal immutability": "terminal EVM sweep items are immutable",
		"delete refusal":        "EVM sweep items cannot be deleted",
		"the transition table":  "invalid EVM sweep item status transition",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("the item guard lost %s (%q)", name, required)
		}
	}
}

// TestTheSkipArmIsNotAnEscapeHatch is the other half, and the more important one.
//
// assert_evm_sweep_reservation_consistency pairs a skipped item with a RELEASED
// fee hold. So a bare `reserved -> skipped` would be a way to release a hold with
// no no-send proof behind it — money handed back to a project on the say-so of one
// UPDATE. The arm therefore requires an execution already terminalised as
// expired_unsent (which forces the proof-carrying write to happen first) and a
// skip reason naming this exit exactly.
func TestTheSkipArmIsNotAnEscapeHatch(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration38FunctionBody(t, db, "protect_evm_sweep_item_pre_sign_lifecycle")
	for name, required := range map[string]string{
		"the execution proof":    "execution.status = 'expired_unsent'",
		"the refusal without it": "only be skipped once its execution expired unsent",
		"the reason-code pin":    "requires the expired_unsent reason code",
		"the gate in the table":  "has_expired_unsent_execution",
		"the item scoping":       "execution.evm_sweep_item_id = NEW.id",
		"the blockchain scoping": "execution.blockchain_id = NEW.blockchain_id",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("the skip arm lost %s (%q)", name, required)
		}
	}
	// The gate must be evaluated BEFORE the transition table consults it, or the
	// variable is false and the arm never fires — which would reintroduce the
	// original defect while looking fixed.
	gateIndex := strings.Index(body, "INTO has_expired_unsent_execution")
	tableIndex := strings.Index(body, "invalid EVM sweep item status transition")
	if gateIndex < 0 || tableIndex < 0 || gateIndex > tableIndex {
		t.Fatal("the expired_unsent gate is computed after the transition table reads it")
	}
}

// TestTheNoSendProofReadsTheNewestAllocation is the second defect migration 38
// fixes.
//
// uq_evm_sweep_nonce_allocations_execution_generation permits one allocation per
// generation, so a reclaimed leg carries several. The proof selected one with no
// ORDER BY, so it could test nonce-is-NULL and intent-exists against a
// terminalised earlier row while the live allocation said otherwise — and both of
// those facts are what make the exit safe.
// assert_evm_sweep_broadcast_state_consistency already ordered its equivalent
// lookup; the leg guard did not.
func TestTheNoSendProofReadsTheNewestAllocation(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration38FunctionBody(t, db, "protect_evm_sweep_leg_execution")
	if body == "" {
		t.Fatal("the leg lifecycle guard is missing")
	}
	if !strings.Contains(body, "ORDER BY allocation.generation DESC") {
		t.Fatalf("the no-send proof still reads an arbitrary allocation:\n%s", body)
	}
	// And the four proof clauses must all have survived the restatement.
	for name, required := range map[string]string{
		"the nonce test":         "allocated_nonce IS NOT NULL",
		"the expiration test":    "intent_expiration > clock_timestamp()",
		"the in-flight test":     "attempt.status = 'started'",
		"the on-chain test":      "chain_transaction.tx_hash = expired_intent_hash",
		"the reverted exclusion": "chain_transaction.state <> 'reverted'",
		"the sidecar lookup":     "tron_sweep_transaction_intents",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("restating the leg guard lost %s (%q)", name, required)
		}
	}
	// And the guards that have nothing to do with this exit.
	for name, required := range map[string]string{
		"the commitment rule":     "(has_nonce_allocation OR has_signed_intent)",
		"the reclaim arm":         "NOT has_nonce_allocation AND NOT has_signed_intent",
		"the lease renewal fence": "invalid EVM sweep signing lease renewal or reclaim",
		"the reorg arm":           "reorg_pending",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("restating the leg guard lost %s (%q)", name, required)
		}
	}
}

// TestTheLeaseMustBeNulledOnTheExit records a requirement the exit's writer has
// to satisfy, which migration 36's design note omitted.
//
// ck_evm_sweep_leg_executions_lease requires lease_owner, lease_acquired_at and
// lease_expires_at to be ALL NULL for any status other than 'signing', and
// migration 36 did not restate that constraint. So the UPDATE that terminalises an
// execution as expired_unsent must null all three in the same statement — while
// NOT touching lease_fencing_token, attempt_count or last_attempt_at, which the
// lifecycle guard's status-change branch forbids changing.
//
// This test pins the constraint so the writer, when it is built, is written
// against a requirement that is recorded rather than rediscovered.
func TestTheLeaseMustBeNulledOnTheExit(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	definition := migration38ConstraintDef(
		t, db, "evm_sweep_leg_executions", "ck_evm_sweep_leg_executions_lease")
	if definition == "" {
		t.Fatal("the leg execution lease constraint is missing")
	}
	// The non-signing arm must demand all three NULL.
	for _, required := range []string{
		"lease_owner IS NULL",
		"lease_acquired_at IS NULL",
		"lease_expires_at IS NULL",
	} {
		if !strings.Contains(definition, required) {
			t.Fatalf("the lease constraint no longer requires %q when not signing: %s",
				required, definition)
		}
	}
	// And the lifecycle guard must still forbid moving the fence in the same
	// statement, which is what makes "null the three, touch nothing else" the only
	// legal shape.
	body := migration38FunctionBody(t, db, "protect_evm_sweep_leg_execution")
	if !strings.Contains(body, "ownership can change only through a fenced claim") {
		t.Fatal("the leg guard no longer fences lease ownership changes")
	}
}

func migration38ItemGuardAllowsExpiredSkip(t *testing.T, db *gorm.DB) bool {
	t.Helper()
	return strings.Contains(
		migration38FunctionBody(t, db, "protect_evm_sweep_item_pre_sign_lifecycle"),
		"expired_unsent",
	)
}

func migration38FunctionBody(t *testing.T, db *gorm.DB, name string) string {
	t.Helper()
	var body string
	if err := db.Raw(
		`SELECT COALESCE(prosrc, '') FROM pg_proc WHERE proname = ? LIMIT 1`, name,
	).Scan(&body).Error; err != nil {
		t.Fatalf("read function %s: %v", name, err)
	}
	return body
}

func migration38ConstraintDef(
	t *testing.T, db *gorm.DB, table, constraint string,
) string {
	t.Helper()
	var definition string
	if err := db.Raw(`
		SELECT COALESCE(pg_get_constraintdef(constraint_row.oid), '')
		  FROM pg_constraint AS constraint_row
		  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
		 WHERE relation.relname = ? AND constraint_row.conname = ?
	`, table, constraint).Scan(&definition).Error; err != nil {
		t.Fatalf("inspect %s.%s: %v", table, constraint, err)
	}
	return definition
}
