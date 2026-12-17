package xrploutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The scanner read ledgers closed after the open recovery's first 5 minutes, as a network that closes ledgers again
// does; the newest is its checkpoint's tip.
func (f *fixture) scannedAfterTheMargin(t *testing.T, ledgers int) {
	t.Helper()
	testutil.RecoveryPastItsMargin(t, f.db)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		SELECT gen_random_uuid(), tip.blockchain_id, tip.position + step,
		       '0x' || lpad(to_hex(tip.position + step), 64, '0'), '0x' || lpad(to_hex(tip.position + step - 1), 64, '0'),
		       (SELECT opened_at FROM recovery_holds WHERE accepted_at IS NULL) + interval '5 minutes 1 second',
		       'canonical' FROM (SELECT blockchain_id, max(position) AS position FROM chain_blocks WHERE blockchain_id = ?
		         GROUP BY blockchain_id) AS tip
		 CROSS JOIN generate_series(1, ?) AS step`, f.blockchainID, ledgers)
	var tip int64
	if err := f.db.Raw(`SELECT max(position) FROM chain_blocks WHERE blockchain_id = ?`, f.blockchainID).
		Scan(&tip).Error; err != nil {
		t.Fatal(err)
	}
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, "live:xrpl:canonical:v1", tip)
}

// Before: the accept and Fail payout waited for the scanner's tip to close 5 minutes past the opening, while an XRPL send
// expires by ledger: the old database's send, valid 20 ledgers past the one it read, could still land after a network
// that paused came back with only a few ledgers. Now both wait for 21 ledgers closed after the margin.
func TestTheAcceptAndFailPayoutWaitForTheLedgersAnXRPLSendLivesNotItsMinutes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	point := f.now(t)
	restore := testutil.Dump(t, f.db)
	prepared, err := f.store.PrepareSignedTransaction(ctx, f.claim(t).Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("the old database signs: %v", err)
	}
	if _, err := f.store.Broadcast(ctx, prepared, time.Second, func(context.Context, string) (SendOutcome, string, error) {
		return SendAccepted, "rippled-1", nil
	}); err != nil {
		t.Fatalf("the old database sends: %v", err)
	}
	restored := f.restoredAt(t, restore, point)
	// Requested over Fail payout's hour ago; created_at is immutable, so its guard steps aside for the test.
	mustExec(t, restored.db, `ALTER TABLE withdrawals DISABLE TRIGGER withdrawals_identity_lifecycle_guard`)
	mustExec(t, restored.db, `UPDATE withdrawals SET created_at = created_at - interval '2 hours' WHERE id = ?`,
		f.withdrawalID)
	mustExec(t, restored.db, `ALTER TABLE withdrawals ENABLE TRIGGER withdrawals_identity_lifecycle_guard`)
	// The network closes ledgers again, each past the margin by its close time, but only 20 of them.
	restored.scannedAfterTheMargin(t, 20)
	const window = "has not yet read the blocks of the first 5 minutes after the recovery opened and 21 blocks made " +
		"after them"
	err = restored.asDoor(t, func(db *gorm.DB) error {
		_, _, err := ops.AcceptRecovery(ctx, db, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "read"})
		return err
	})
	var refusal *ops.RecoveryRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.RecoveryNotSettled || !strings.Contains(refusal.Message, window) {
		t.Fatalf("the accept with the old send still able to land in the 20th ledger: %v", err)
	}
	err = restored.asDoor(t, func(db *gorm.DB) error {
		_, err := ops.FailPayout(ctx, db, ops.FailPayoutRequest{
			WithdrawalID: f.withdrawalID, Operator: "alice", Reason: "the merchant asked to cancel it"})
		return err
	})
	var failRefusal *ops.FailPayoutRefusal
	if !errors.As(err, &failRefusal) || failRefusal.Code != ops.FailPayoutRecoveryUnsettled ||
		!strings.Contains(failRefusal.Message, window) {
		t.Fatalf("Fail payout with the old send still able to land: %v, want %s", err, ops.FailPayoutRecoveryUnsettled)
	}
	restored.scannedAfterTheMargin(t, 1)
	if err := restored.asDoor(t, func(db *gorm.DB) error {
		_, _, err := ops.AcceptRecovery(ctx, db, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "read"})
		return err
	}); err != nil {
		t.Fatalf("the accept past the old send's window: %v", err)
	}
}
