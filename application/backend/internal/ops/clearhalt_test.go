package ops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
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

// testutilDB is the shared alias the ops tests use for a migrated database.
func testutilDB(t *testing.T) *gorm.DB { return testutil.NewPostgresDB(t) }

func mustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("seed failed: %v", err)
	}
}

// haltedCheckpoint seeds a chain whose canonical scanner has halted, and
// returns the checkpoint id.
func haltedCheckpoint(t *testing.T, db *gorm.DB) (uuid.UUID, uuid.UUID) {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Tronix', 'TRX', true)`, coinID, "trx-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'halt recovery test', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))

	// The real provisioning path, not hand-rolled rows: it writes the asset
	// allowlist revision the checkpoint's foreign key requires, and admits and
	// adopts it in one transaction.
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x2b6653dc",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "halt recovery test", VerificationSource: "test",
	}}, "halt-recovery-test"); err != nil {
		t.Fatalf("provision canonical configuration: %v", err)
	}

	blockHash := "0x" + strings.Repeat("ab", 32)
	blockID, checkpointID := uuid.New(), uuid.New()
	mustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, blockchainID, blockHash, "0x"+strings.Repeat("cd", 32))
	mustExec(t, db, `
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

func TestClearHaltReturnsAChainToServiceWithAuditEvidence(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	checkpointID, blockchainID := haltedCheckpoint(t, db)

	result, err := ClearHalt(context.Background(), db, ClearHaltRequest{
		CheckpointID: checkpointID,
		Operator:     "oncall@example.com",
		Reason:       "reorg reconciled manually; chain re-verified from block 1",
	})
	if err != nil {
		t.Fatalf("clear halt: %v", err)
	}
	if result.HaltReason != "reorg deeper than policy" {
		t.Fatalf("result must report the halt it discarded, got %q", result.HaltReason)
	}
	if result.BlockchainID != blockchainID {
		t.Fatalf("result names chain %s, want %s", result.BlockchainID, blockchainID)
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

	// The evidence must name the operator, the reason, and the halt that was
	// discarded — a bare "someone cleared it" is not an audit trail.
	var audited int64
	if err := db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE id = ? AND actor_type = 'admin_user'
		   AND actor_id = 'oncall@example.com'
		   AND action = 'chain_sync_checkpoint.clear_halt'
		   AND target_type = 'chain_sync_checkpoint' AND target_id = ?
		   AND before_state->>'halt_reason' = 'reorg deeper than policy'
		   AND before_state->>'last_error' = 'reorg depth 12 exceeds 6 confirmations'
		   AND after_state->>'halt_reason' IS NULL
		   AND metadata->>'reason' LIKE 'reorg reconciled manually%'
		   AND metadata->>'blockchain_id' = ?
		   AND occurred_at IS NOT NULL
	`, result.AuditEventID, checkpointID.String(), blockchainID.String()).Scan(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if audited != 1 {
		t.Fatal("the clear-halt action left no usable audit evidence")
	}
}

func TestClearHaltRefusesWhenThereIsNothingToClear(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	checkpointID, _ := haltedCheckpoint(t, db)
	mustExec(t, db, `
		UPDATE chain_sync_checkpoints
		   SET halted_at = NULL, halt_reason = NULL, last_error = NULL
		 WHERE id = ?`, checkpointID)

	_, err := ClearHalt(context.Background(), db, ClearHaltRequest{
		CheckpointID: checkpointID, Operator: "oncall@example.com", Reason: "speculative",
	})
	if !errors.Is(err, ErrNotHalted) {
		t.Fatalf("clearing a running checkpoint must refuse, got %v", err)
	}

	var events int64
	if err := db.Raw(`SELECT count(*) FROM audit_events`).Scan(&events).Error; err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatal("a refused action still wrote an audit event")
	}
}

func TestClearHaltRefusesWhileAScannerHoldsTheLease(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	checkpointID, _ := haltedCheckpoint(t, db)
	// A generous lease: a short one can expire while the test is being set up
	// under parallel runs, which would turn a real refusal into a flake.
	mustExec(t, db, `
		UPDATE chain_sync_checkpoints
		   SET lease_owner = 'fiatless-tron', lease_acquired_at = clock_timestamp(),
		       lease_expires_at = clock_timestamp() + interval '30 minutes'
		 WHERE id = ?`, checkpointID)

	_, err := ClearHalt(context.Background(), db, ClearHaltRequest{
		CheckpointID: checkpointID, Operator: "oncall@example.com", Reason: "racing the scanner",
	})
	if !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("clearing under a live lease must refuse, got %v", err)
	}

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

func TestClearHaltRequiresAnAccountableOperatorAndReason(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	checkpointID, _ := haltedCheckpoint(t, db)

	for _, request := range []ClearHaltRequest{
		{CheckpointID: checkpointID, Operator: "", Reason: "why"},
		{CheckpointID: checkpointID, Operator: "  ", Reason: "why"},
		{CheckpointID: checkpointID, Operator: "oncall", Reason: ""},
		{CheckpointID: uuid.Nil, Operator: "oncall", Reason: "why"},
	} {
		if _, err := ClearHalt(context.Background(), db, request); err == nil {
			t.Fatalf("accepted an unaccountable request: %+v", request)
		}
	}
}

// TestClearedHaltIsClaimableAgain closes the loop the DoD asks for: the point
// of clearing is that the scanner can pick the chain up, and the scanner's own
// claim predicate excludes halted rows.
func TestClearedHaltIsClaimableAgain(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	checkpointID, _ := haltedCheckpoint(t, db)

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

	if _, err := ClearHalt(context.Background(), db, ClearHaltRequest{
		CheckpointID: checkpointID, Operator: "oncall@example.com", Reason: "verified",
	}); err != nil {
		t.Fatalf("clear halt: %v", err)
	}
	if claimable() != 1 {
		t.Fatal("a cleared checkpoint is still unclaimable: the chain stays frozen")
	}
}
