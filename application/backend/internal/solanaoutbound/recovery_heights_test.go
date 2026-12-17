package solanaoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The scanner read blocks made after the open recovery's first 5 minutes, each a height above the last (from 100,001),
// as a cluster that makes blocks again does; the newest is its checkpoint's tip.
func (f *fixture) scannedAfterTheMargin(t *testing.T, blocks int) {
	t.Helper()
	testutil.RecoveryPastItsMargin(t, f.db)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status,
		                          metadata)
		SELECT gen_random_uuid(), tip.blockchain_id, tip.position + step,
		       '0x' || lpad(to_hex(tip.position + step), 64, '0'), '0x' || lpad(to_hex(tip.position + step - 1), 64, '0'),
		       (SELECT opened_at FROM recovery_holds WHERE accepted_at IS NULL) + interval '5 minutes 1 second',
		       'canonical', jsonb_build_object('block_height', tip.height + step)
		  FROM (SELECT blockchain_id, max(position) AS position,
		               COALESCE(max((metadata ->> 'block_height')::bigint), 100000) AS height
		          FROM chain_blocks WHERE blockchain_id = ? GROUP BY blockchain_id) AS tip
		 CROSS JOIN generate_series(1, ?) AS step`, f.blockchainID, blocks)
	var tip int64
	if err := f.db.Raw(`SELECT max(position) FROM chain_blocks WHERE blockchain_id = ?`, f.blockchainID).
		Scan(&tip).Error; err != nil {
		t.Fatal(err)
	}
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, "live:solana:canonical:v1", tip)
}

// A cluster clock ahead of the database's stamps blocks made inside the recovery's first minutes as made after them.
// The cluster halts at height 100,100 a minute after the opening, the old send (valid to 100,150) may land when it
// resumes, and its 183 newest blocks, stamped past the margin, read as made after it: before, the accept passed. It
// counts only blocks the database stored after those minutes too.
func TestTheAcceptCountsOnlyBlocksTheDatabaseStoredAfterTheFirstMinutes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	point := f.now(t)
	restore := testutil.Dump(t, f.db)
	execution := f.claim(t)
	old, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, f.request(100_000, 100_150))
	if err != nil {
		t.Fatalf("the old database signs: %v", err)
	}
	if _, err := f.store.Broadcast(ctx, old, func(context.Context, string) (SendOutcome, string, error) {
		return SendAccepted, "sig", nil
	}); err != nil {
		t.Fatalf("the old database sends: %v", err)
	}
	restored := f.restoredAt(t, restore, point)
	testutil.RecoveryPastItsMargin(t, restored.db)
	mustExec(t, restored.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, metadata,
		                          created_at)
		SELECT gen_random_uuid(), tip.blockchain_id, tip.position + step,
		       '0x' || lpad(to_hex(tip.position + step), 64, '0'), '0x' || lpad(to_hex(tip.position + step - 1), 64, '0'),
		       hold.opened_at + interval '5 minutes 1 second', 'canonical',
		       jsonb_build_object('block_height', 99917 + step), hold.opened_at + interval '1 minute'
		  FROM (SELECT blockchain_id, max(position) AS position FROM chain_blocks WHERE blockchain_id = ?
		         GROUP BY blockchain_id) AS tip
		 CROSS JOIN recovery_holds AS hold CROSS JOIN generate_series(1, 183) AS step
		 WHERE hold.accepted_at IS NULL`, restored.blockchainID)
	var tip int64
	if err := restored.db.Raw(`SELECT max(position) FROM chain_blocks WHERE blockchain_id = ?`, restored.blockchainID).
		Scan(&tip).Error; err != nil {
		t.Fatal(err)
	}
	testutil.MoveCheckpoint(t, restored.db, restored.blockchainID, "live:solana:canonical:v1", tip)
	accept := func() error {
		return restored.runtime(t, func(runtime *gorm.DB) error {
			_, _, err := ops.AcceptRecovery(ctx, runtime, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "read"})
			return err
		})
	}
	var refusal *ops.RecoveryRefusal
	if err := accept(); !errors.As(err, &refusal) || refusal.Code != ops.RecoveryNotSettled ||
		!strings.Contains(refusal.Message, "183 blocks made after them") {
		t.Fatalf("the accept with the cluster halted at height 100,100, inside the old send's window: %v", err)
	}
	// The cluster resumes: 183 blocks stored after the margin, to height 100,283.
	restored.scannedAfterTheMargin(t, 183)
	if err := accept(); err != nil {
		t.Fatalf("the accept once 183 blocks were stored after the margin: %v", err)
	}
}

// Before: the accept waited for the scanner's tip to be 5 minutes of block time past the opening, while a Solana send
// expires by height. The old database sent the payout at height 100,000 (valid to 100,150) and the cluster halted; it
// came back with its clock past the margin and its height inside that window, the accept passed, and the restored lane
// signed the payout again under another blockhash, which nothing on Solana fences. Now the accept waits for 151 blocks
// made after the margin, by which the old send has landed or never will, and 32 more the scanner may still rewind.
func TestTheAcceptWaitsForTheBlocksASolanaSendLivesNotItsMinutes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	point := f.now(t)
	restore := testutil.Dump(t, f.db)
	execution := f.claim(t)
	old, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, f.request(100_000, 100_150))
	if err != nil {
		t.Fatalf("the old database signs: %v", err)
	}
	if _, err := f.store.Broadcast(ctx, old, func(context.Context, string) (SendOutcome, string, error) {
		return SendAccepted, "sig", nil
	}); err != nil {
		t.Fatalf("the old database sends: %v", err)
	}
	restored := f.restoredAt(t, restore, point)
	accept := func() error {
		return restored.runtime(t, func(runtime *gorm.DB) error {
			_, _, err := ops.AcceptRecovery(ctx, runtime, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "read"})
			return err
		})
	}
	// The cluster resumes: every block it makes is past the margin by the clock, the 182nd at height 100,182.
	restored.scannedAfterTheMargin(t, 182)
	var refusal *ops.RecoveryRefusal
	if err := accept(); !errors.As(err, &refusal) || refusal.Code != ops.RecoveryNotSettled ||
		!strings.Contains(refusal.Message, "Solana outbound test (live:solana:canonical:v1) has not yet read the "+
			"blocks of the first 5 minutes after the recovery opened and 183 blocks made after them") {
		t.Fatalf("the accept with the old send's block still within a rewind at height 100,182: %v", err)
	}
	restored.scannedAfterTheMargin(t, 1)
	if err := accept(); err != nil {
		t.Fatalf("the accept at height 100,183, past the old send's window and a rewind: %v", err)
	}
}
