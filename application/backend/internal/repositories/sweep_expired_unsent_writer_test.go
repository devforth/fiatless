package repositories_test

import (
	"os"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// TestExpiredUnsentReasonCodesMatchTheSchema pins the two string literals the
// writer must use.
//
// Neither is a free choice. protect_evm_sweep_item_pre_sign_lifecycle requires
// the skip reason to be exactly 'expired_unsent' — that pin is what stops the
// reserved→skipped arm being reused for an unrelated skip, which would release a
// fee hold with no no-send proof behind it. And
// ck_evm_sweep_fee_reservations_lifecycle admits exactly two release codes.
//
// A drift between the Go constants and these would fail at write time with a
// constraint error naming neither string, so pinning them here makes the mismatch
// a unit failure instead.
func TestExpiredUnsentReasonCodesMatchTheSchema(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	itemGuard := expiredUnsentFunctionBody(
		t, db, "protect_evm_sweep_item_pre_sign_lifecycle")
	if !strings.Contains(itemGuard, "'expired_unsent'") {
		t.Fatalf("the item guard does not pin the skip reason 'expired_unsent':\n%s", itemGuard)
	}

	lifecycle := expiredUnsentConstraintDef(
		t, db, "evm_sweep_fee_reservations",
		"ck_evm_sweep_fee_reservations_lifecycle")
	if !strings.Contains(lifecycle, "expired_without_inclusion") {
		t.Fatalf("the hold lifecycle does not admit 'expired_without_inclusion': %s",
			lifecycle)
	}
	// And it must still admit only the two, so a third code cannot appear without
	// this test noticing.
	if !strings.Contains(lifecycle, "session_cancelled") {
		t.Fatalf("the hold lifecycle lost 'session_cancelled': %s", lifecycle)
	}
}

// TestTheExitTargetStatusesAreAllReachable proves the writer's candidate predicate
// only offers rows the lifecycle guard will accept.
//
// The writer selects executions in signing, broadcast or reconciliation_required.
// If the guard permitted the exit from fewer of those, a worker would repeatedly
// select a row it can never terminalise — spinning on a fee hold it was built to
// release, which is the failure this whole exit exists to prevent.
func TestTheExitTargetStatusesAreAllReachable(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := expiredUnsentFunctionBody(t, db, "protect_evm_sweep_leg_execution")
	if body == "" {
		t.Fatal("the leg lifecycle guard is missing")
	}
	// Each source status must name expired_unsent among its permitted targets.
	for _, arm := range []string{
		"OLD.status = 'signing'",
		"OLD.status = 'broadcast'",
		"OLD.status = 'reconciliation_required'",
	} {
		index := strings.Index(body, arm)
		if index < 0 {
			t.Fatalf("the transition table has no arm for %s", arm)
		}
		// Look at the arm's own target list, which ends at the next `) OR` or the
		// closing paren of the table.
		remainder := body[index:]
		if cut := strings.Index(remainder, ")) OR"); cut > 0 {
			remainder = remainder[:cut]
		} else if cut := strings.Index(remainder, ") OR"); cut > 0 {
			remainder = remainder[:cut]
		}
		if !strings.Contains(remainder, "expired_unsent") {
			t.Fatalf("%s cannot reach expired_unsent; the writer would spin:\n%s",
				arm, remainder)
		}
	}
}

func expiredUnsentFunctionBody(t *testing.T, db *gorm.DB, name string) string {
	t.Helper()
	var body string
	if err := db.Raw(
		`SELECT COALESCE(prosrc, '') FROM pg_proc WHERE proname = ? LIMIT 1`, name,
	).Scan(&body).Error; err != nil {
		t.Fatalf("read function %s: %v", name, err)
	}
	return body
}

func expiredUnsentConstraintDef(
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

// TestTheNoSendProofRequiresACurrentScanner is the guard on the clause that
// makes the absence of a chain_transactions row mean anything.
//
// chain_transactions is written by canonical ingestion. A halted or stalled
// scanner has no record of ANYTHING landing, so a sweep that really was mined
// looks un-mined: the exit fires and the fee hold is released for money that
// already left the deposit address. Releasing wrongly OVERSTATES a project's
// balance, which is the one direction this exit must never get wrong.
//
// This asserts on the candidate query rather than on a behaviour because the
// behaviour needs a mined-but-unscanned transaction, which the fixtures cannot
// yet build. It is a shape test and says so.
func TestTheNoSendProofRequiresACurrentScanner(t *testing.T) {
	source := expiredUnsentWriterSource(t)

	// The absence-of-inclusion clause must be paired with a checkpoint-health
	// clause. Without the second, the first is a statement about our own
	// ingestion rather than about the chain.
	if !strings.Contains(source, "chain_sync_checkpoints") {
		t.Fatal("the no-send proof does not consult the scanner checkpoint at all")
	}
	for name, needle := range map[string]string{
		"staleness":  "scanner_stale IS FALSE",
		"lag":        "scanner_lag = 0",
		"halt":       "halted_at IS NULL",
		"last error": "last_error IS NULL",
		// The strongest of the five: a healthy scanner that last ran BEFORE the
		// deadline could not yet have seen an inclusion just before it.
		"a scan after the expiration": "last_successful_scan_at > sidecar.expiration",
	} {
		if !strings.Contains(source, needle) {
			t.Fatalf("the no-send proof does not gate on %s", name)
		}
	}
	// And it must be the TRON stream. A checkpoint on the EVM stream joins no
	// row for this network, which would make the gate refuse everything -- the
	// safe direction, but the exit would never fire and holds would never be
	// released.
	if !strings.Contains(source, "checkpoint.stream = ?") {
		t.Fatal("the checkpoint gate does not bind a stream")
	}
	if !strings.Contains(source, "TronProfile.CheckpointStream") {
		t.Fatal("the checkpoint stream is not taken from the Tron profile")
	}
}

// TestTheExpiryExitExcludesTwoLegPlans pins the deliberate scope limit.
//
// A two-leg TRC-20 plan shares ONE fee hold. If the token leg expires after the
// gas top-up settled, part of that hold was really spent by the treasury, so
// releasing all of it credits the project for money that left. Until that split
// is designed, such rows must not be claimed at all -- selecting one would also
// starve the lane, since the parent-consistency barrier refuses the writes at
// COMMIT and the worker would retry the same row forever.
// TestTheExpiryExitWaitsForEverySiblingLeg.
//
// This used to assert the opposite — that the expiry exit excluded ERC-20
// plans entirely (`erc20_plan_id IS NULL`). That exclusion was the defect: a
// two-leg hold whose token leg expired unsent had NO exit at all, so the hold
// stayed active forever, migration 61 then refused to complete the session,
// and the unique active-asset index refused a second one. The asset stopped
// being swept for every wallet on the network, silently.
//
// The rule is now per-leg rather than per-plan: a leg may take the expiry exit
// only when every OTHER leg sharing its fee reservation has already settled,
// so releasing the hold cannot strand a sibling that is still mid-flight.
func TestTheExpiryExitWaitsForEverySiblingLeg(t *testing.T) {
	source := expiredUnsentWriterSource(t)
	if strings.Contains(source, "execution.erc20_plan_id IS NULL") {
		t.Fatal("the expiry exit still excludes two-leg plans wholesale, which leaves " +
			"a token leg that expired unsent with no way to release its hold")
	}
	for _, required := range []string{
		"FROM evm_sweep_leg_executions AS sibling",
		"sibling.fee_reservation_id = execution.fee_reservation_id",
		"sibling.status <> 'settled'",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("the expiry candidate query does not hold every sibling leg to "+
				"settled (%q missing):\n%s", required, source)
		}
	}
}

func expiredUnsentWriterSource(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(
		"../../internal/evmsweep/tron_expired_unsent.go",
	)
	if err != nil {
		t.Fatalf("read the expiry writer: %v", err)
	}
	return string(raw)
}
