package ops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

func testutilDB(t *testing.T) *gorm.DB { return testutil.NewPostgresDB(t) }

func haltedCheckpoint(t *testing.T, db *gorm.DB) (uuid.UUID, uuid.UUID) {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Tronix', 'TRX')`, coinID, "trx-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'halt recovery test', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x2b6653dc",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "halt recovery test", VerificationSource: "test",
	}}, "halt-recovery-test"); err != nil {
		t.Fatalf("provision canonical configuration: %v", err)
	}

	blockHash := "0x" + strings.Repeat("ab", 32)
	blockID, checkpointID := uuid.New(), uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', now(), now())`,
		blockID, blockchainID, blockHash, "0x"+strings.Repeat("cd", 32))
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, halted_at, halt_reason, last_error, created_at, updated_at
		) VALUES (?, ?, 'live:tron:canonical:v1', 1, 1, 2, ?, ?, 1, ?, now(), now(),
			true, 0, clock_timestamp(), 'reorg deeper than policy',
			'reorg depth 12 exceeds 6 confirmations', now(), now())`,
		checkpointID, blockchainID, blockID, blockHash, blockHash)
	return checkpointID, blockchainID
}

const clearHaltReason = "reorg reconciled manually; chain re-verified from block 1"

// The console's row for a decision on target, and the door that sends it.
func consoleDoor(t *testing.T, db *gorm.DB, action, targetType, target string, after map[string]any) ConsoleDoor {
	t.Helper()
	reason, _ := after["reason"].(string)
	return ConsoleDoor{Operator: "operator:console", Reason: reason,
		ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, db, action, targetType, target, after)}
}

func clearHaltDoor(t *testing.T, db *gorm.DB, network uuid.UUID, reason string) ClearHaltRequest {
	t.Helper()
	return ClearHaltRequest{NetworkID: network, ConsoleDoor: consoleDoor(t, db, clearHaltConsoleAction, "blockchain",
		network.String(), map[string]any{"reason": reason})}
}

func requireDoorRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *DoorRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("door = %v, want the %s refusal", err, code)
	}
}

// The person the console's row names clears the halt; the audit row keeps the halt it replaced, the key and the row.
func TestClearHaltReturnsAChainToServiceWithAuditEvidence(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	checkpointID, blockchainID := haltedCheckpoint(t, db)
	request := clearHaltDoor(t, db, blockchainID, clearHaltReason)

	result, err := ClearHalt(context.Background(), db, request)
	if err != nil {
		t.Fatalf("clear halt: %v", err)
	}
	if result.HaltReason != "reorg deeper than policy" || result.NetworkID != blockchainID ||
		result.By != "owner@example.test" || result.ConsoleAuditEventID != request.ConsoleAuditEventID {
		t.Fatalf("result = %+v, want the halt it discarded, the network and the person", result)
	}

	var cleared int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_sync_checkpoints
		 WHERE id = ? AND halted_at IS NULL AND halt_reason IS NULL AND last_error IS NULL
	`, checkpointID).Scan(&cleared).Error; err != nil {
		t.Fatal(err)
	}
	if cleared != 1 {
		t.Fatal("the halt was not cleared")
	}

	var audited int64
	if err := db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE id = ? AND actor_type = 'admin_user'
		   AND actor_id = 'owner@example.test'
		   AND action = 'chain_sync_checkpoint.clear_halt'
		   AND target_type = 'chain_sync_checkpoint' AND target_id = ?
		   AND before_state->>'halt_reason' = 'reorg deeper than policy'
		   AND before_state->>'last_error' = 'reorg depth 12 exceeds 6 confirmations'
		   AND after_state->>'halt_reason' IS NULL
		   AND metadata->>'reason' = ? AND metadata->>'api_key' = 'operator:console'
		   AND metadata->>'console_audit_event_id' = ?
		   AND metadata->>'blockchain_id' = ?
	`, result.AuditEventID, checkpointID.String(), clearHaltReason, request.ConsoleAuditEventID.String(),
		blockchainID.String()).Scan(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if audited != 1 {
		t.Fatal("the Clear halt action left no usable audit evidence")
	}
}

func TestClearHaltRefusesWhenThereIsNothingToClear(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	checkpointID, blockchainID := haltedCheckpoint(t, db)
	testutil.MustExec(t, db, `
		UPDATE chain_sync_checkpoints
		   SET halted_at = NULL, halt_reason = NULL, last_error = NULL
		 WHERE id = ?`, checkpointID)

	_, err := ClearHalt(context.Background(), db, clearHaltDoor(t, db, blockchainID, "speculative"))
	requireDoorRefusal(t, err, NetworkNotHalted)

	var events int64
	if err := db.Raw(`SELECT count(*) FROM audit_events WHERE action NOT LIKE 'admin_console.%'`).
		Scan(&events).Error; err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatal("a refused action still wrote an audit event")
	}
}

func TestClearHaltRefusesWhileAScannerHoldsTheLease(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	checkpointID, blockchainID := haltedCheckpoint(t, db)
	// A generous lease: a short one can expire during setup under parallel runs and turn a refusal into a flake.
	testutil.MustExec(t, db, `
		UPDATE chain_sync_checkpoints
		   SET lease_owner = 'fiatless-tron', lease_acquired_at = clock_timestamp(),
		       lease_expires_at = clock_timestamp() + interval '30 minutes'
		 WHERE id = ?`, checkpointID)

	_, err := ClearHalt(context.Background(), db, clearHaltDoor(t, db, blockchainID, "racing the scanner"))
	requireDoorRefusal(t, err, ScannerLeaseHeld)

	var stillHalted int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_sync_checkpoints WHERE id = ? AND halted_at IS NOT NULL
	`, checkpointID).Scan(&stillHalted).Error; err != nil {
		t.Fatal(err)
	}
	if stillHalted != 1 {
		t.Fatal("a refused clear still modified the checkpoint")
	}
}

// The person is read from the console's row, never taken from the key: a row that records anything else clears nothing,
// and one row clears one halt.
func TestClearHaltTakesThePersonFromTheConsolesOwnRow(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	checkpointID, blockchainID := haltedCheckpoint(t, db)
	reason := map[string]any{"reason": clearHaltReason}
	door := func(event uuid.UUID) ClearHaltRequest {
		return ClearHaltRequest{NetworkID: blockchainID, ConsoleDoor: ConsoleDoor{Operator: "operator:console",
			Reason: clearHaltReason, ConsoleAuditEventID: event}}
	}
	for name, tc := range map[string]struct {
		request ClearHaltRequest
		want    string
	}{
		"no console row": {door(uuid.Nil), "console audit event are required"},
		"no such row":    {door(uuid.New()), "does not exist"},
		"another door": {door(testutil.ConsoleAuditEvent(t, db, resolveCaseConsoleAction, "blockchain",
			blockchainID.String(), reason)), "is not this console decision"},
		"another network": {door(testutil.ConsoleAuditEvent(t, db, clearHaltConsoleAction, "blockchain",
			uuid.NewString(), reason)), "records another decision"},
		"another reason": {door(testutil.ConsoleAuditEvent(t, db, clearHaltConsoleAction, "blockchain",
			blockchainID.String(), map[string]any{"reason": "x"})), "records another decision"},
	} {
		if _, err := ClearHalt(context.Background(), db, tc.request); !errors.Is(err, ErrInvalidConsoleDoor) ||
			!strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: clear halt = %v, want a refusal saying %q", name, err, tc.want)
		}
	}
	aged := approvalConsoleRow(t, db, clearHaltConsoleAction, blockchainID.String(), reason, 10*time.Minute)
	if _, err := ClearHalt(context.Background(), db, door(aged)); err == nil ||
		!strings.Contains(err.Error(), "not from the last few minutes") {
		t.Fatalf("an old console row = %v, want it refused", err)
	}

	once := door(testutil.ConsoleAuditEvent(t, db, clearHaltConsoleAction, "blockchain", blockchainID.String(), reason))
	if _, err := ClearHalt(context.Background(), db, once); err != nil {
		t.Fatalf("clear halt: %v", err)
	}
	testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints SET halted_at = clock_timestamp(),
		halt_reason = 'halted again' WHERE id = ?`, checkpointID)
	if _, err := ClearHalt(context.Background(), db, once); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("the same console row a second time = %v, want it refused", err)
	}
}

func TestClearedHaltIsClaimableAgain(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	checkpointID, blockchainID := haltedCheckpoint(t, db)

	claimable := func() int64 {
		t.Helper()
		var count int64
		if err := db.Raw(`
			SELECT count(*) FROM chain_sync_checkpoints candidate
			 WHERE candidate.id = ?
			   AND candidate.halted_at IS NULL
			   AND (candidate.lease_expires_at IS NULL
			        OR candidate.lease_expires_at <= clock_timestamp())
		`, checkpointID).Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}
	if claimable() != 0 {
		t.Fatal("fixture is not actually halted, so this test proves nothing")
	}

	if _, err := ClearHalt(context.Background(), db, clearHaltDoor(t, db, blockchainID, "verified")); err != nil {
		t.Fatalf("clear halt: %v", err)
	}
	if claimable() != 1 {
		t.Fatal("a cleared checkpoint is still unclaimable: the chain stays frozen")
	}
}
