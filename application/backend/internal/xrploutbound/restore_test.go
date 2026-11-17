package xrploutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/ops"
	"fiatless/internal/outbound"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Before: no door settled an XRPL payout the old database paid after the restore point; the recovery stayed open with
// every network held, and the restored lane paid it again at the account's next sequence once accepted. Now it settles
// on the validated transfer as the lane did.
func TestARestoredXRPLPayoutSettlesOnTheTransferThatPaidIt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	point := f.now(t)
	restore := testutil.Dump(t, f.db)

	prepared, settled := f.payAtSequence7(t, f.claim(t))

	restored := f.restoredAt(t, restore, point)
	testutil.Replay(t, f.db, restored.db, f.blockchainID, prepared.TxHash)
	if _, err := restored.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the restored lane claimed during the recovery: %v", err)
	}
	restored.matchAndAccept(t, prepared.TxHash, settled)
}

// A last attempt claimed before the point and paid after it is requeued while held, not failed, so it is matched.
func TestARestoredXRPLPayoutPaidOnItsLastAttemptIsMatchedNotFailed(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = 1, updated_at = clock_timestamp() WHERE id = ?`,
		f.withdrawalID)
	execution, err := f.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, crashLease)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	point := f.now(t)
	restore := testutil.Dump(t, f.db)

	prepared, settled := f.payAtSequence7(t, execution)

	restored := f.restoredAt(t, restore, point)
	restored.awaitLeaseExpiry(t)
	if err := restored.recover(t); err != nil {
		t.Fatalf("recover the stranded last attempt during the recovery: %v", err)
	}
	if got := restored.scalar(t, `
		SELECT status || ' ' || COALESCE(failure_code, '-') || ' ' || attempt_count || '/' || max_attempts ||
		       ' holds=' || (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active')
		  FROM withdrawals AS w WHERE id = ?`, f.withdrawalID); got != "queued - 1/1 holds=0" {
		t.Fatalf("during the recovery the stranded last attempt is %s, want queued - 1/1 holds=0", got)
	}
	testutil.Replay(t, f.db, restored.db, f.blockchainID, prepared.TxHash)
	restored.matchAndAccept(t, prepared.TxHash, settled)
}

// Before: during the recovery an operator's fail-payout failed this payout, which the old database had paid on its last
// attempt after the point; the match door then refused it, and the books stayed above custody by the payout and its fee.
// Now fail-payout names the match, and the payout settles as the old database settled it.
func TestFailPayoutDuringARecoveryNamesTheMatchOfAPayoutTheOldDatabasePaid(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = 1, updated_at = clock_timestamp() WHERE id = ?`,
		f.withdrawalID)
	execution, err := f.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, crashLease)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	point := f.now(t)
	restore := testutil.Dump(t, f.db)

	prepared, settled := f.payAtSequence7(t, execution)

	restored := f.restoredAt(t, restore, point)
	restored.awaitLeaseExpiry(t)
	if err := restored.recover(t); err != nil {
		t.Fatalf("recover the stranded last attempt during the recovery: %v", err)
	}
	testutil.Replay(t, f.db, restored.db, f.blockchainID, prepared.TxHash)
	// Requested over fail-payout's hour ago; created_at is immutable, so its guard steps aside for the test.
	mustExec(t, restored.db, `ALTER TABLE withdrawals DISABLE TRIGGER withdrawals_identity_lifecycle_guard`)
	mustExec(t, restored.db, `UPDATE withdrawals SET created_at = created_at - interval '2 hours' WHERE id = ?`,
		f.withdrawalID)
	mustExec(t, restored.db, `ALTER TABLE withdrawals ENABLE TRIGGER withdrawals_identity_lifecycle_guard`)
	err = restored.asDoor(t, func(db *gorm.DB) error {
		_, err := ops.FailPayout(ctx, db, ops.FailPayoutRequest{
			WithdrawalID: f.withdrawalID, Operator: "alice", Reason: "the merchant asked to cancel it"})
		return err
	})
	var refusal *ops.FailPayoutRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.FailPayoutPaidAfterThePoint || !strings.Contains(
		refusal.Message, "recovery-match-payout -withdrawal "+f.withdrawalID.String()+" -tx "+prepared.TxHash) {
		t.Fatalf("fail-payout of a payout the old database paid = %v, want %s naming its match", err,
			ops.FailPayoutPaidAfterThePoint)
	}
	restored.matchAndAccept(t, prepared.TxHash, settled)
	posted := `SELECT trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END))::text
		FROM project_asset_postings WHERE chain_asset_id = ?`
	if old, now := f.scalar(t, posted, f.assetID), restored.scalar(t, posted, f.assetID); old != now {
		t.Fatalf("the project's posted XRP is %s here, %s in the old database, over the same chain", now, old)
	}
}

// Before: with the XRPL family switched off during the recovery, recovery-accept left its scanner out and passed before
// it read the old database's transfer, and once the family was on again the restored lane signed the payout again at
// sequence 8. Now the accept waits for that scanner while the payout is not final, and the match settles it.
func TestTheAcceptWaitsForTheScannerOfAnXRPLFamilySwitchedOffDuringTheRecovery(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	point := f.now(t)
	restore := testutil.Dump(t, f.db)

	prepared, settled := f.payAtSequence7(t, f.claim(t))

	restored := f.restoredAt(t, restore, point)
	family := `UPDATE chains SET is_active = ? WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)`
	mustExec(t, restored.db, family, false, f.blockchainID)
	err := restored.asDoor(t, func(db *gorm.DB) error {
		_, _, err := ops.AcceptRecovery(ctx, db, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "decided"})
		return err
	})
	var refusal *ops.RecoveryRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.RecoveryNotSettled ||
		!strings.Contains(refusal.Message, "its family is off") {
		t.Fatalf("the accept with the XRPL family off and its scanner behind = %v, want it to wait for that scanner", err)
	}
	mustExec(t, restored.db, family, true, f.blockchainID)
	testutil.Replay(t, f.db, restored.db, f.blockchainID, prepared.TxHash)
	restored.matchAndAccept(t, prepared.TxHash, settled)
}

// Not final at the point, claimed or sent: an expired send proven absent goes back to the queue and is paid again.
func TestTheAcceptWaitsForTheScannerOfAnXRPLFamilySwitchedOffWhileItsPayoutIsInFlight(t *testing.T) {
	for _, sent := range []bool{false, true} {
		f := newFixture(t)
		ctx := context.Background()
		execution := f.claim(t)
		if sent {
			prepared, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, f.request(7, 1000))
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			if _, err := f.store.Broadcast(ctx, prepared, time.Second,
				func(context.Context, string) (SendOutcome, string, error) { return SendAccepted, "rippled-1", nil },
			); err != nil {
				t.Fatalf("broadcast: %v", err)
			}
		}
		want := map[bool]string{false: "signing", true: "broadcast"}[sent]
		if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != want {
			t.Fatalf("premise: the payout is %s, want %s", got, want)
		}
		restored := f.restoredAt(t, testutil.Dump(t, f.db), f.now(t))
		mustExec(t, restored.db, `UPDATE chains SET is_active = false
			WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)`, f.blockchainID)
		err := restored.asDoor(t, func(db *gorm.DB) error {
			_, _, err := ops.AcceptRecovery(ctx, db, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "decided"})
			return err
		})
		var refusal *ops.RecoveryRefusal
		if !errors.As(err, &refusal) || refusal.Code != ops.RecoveryNotSettled ||
			!strings.Contains(refusal.Message, "its family is off") {
			t.Errorf("the accept with a %s payout on the XRPL family switched off = %v, want it to wait for its "+
				"scanner", want, err)
		}
	}
}

func (f *fixture) now(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	if err := f.db.Raw(`SELECT clock_timestamp()`).Row().Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

// The old database signs the claim at sequence 7, the ledger validates it and its lane settles it.
func (f *fixture) payAtSequence7(t *testing.T, execution *Execution) (PreparedTransaction, string) {
	t.Helper()
	ctx := context.Background()
	prepared, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := f.store.Broadcast(ctx, prepared, time.Second, func(context.Context, string) (SendOutcome, string, error) {
		return SendAccepted, "rippled-1", nil
	}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)
	// The decoder burns the fee in its own event, outside the treasury's delta.
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
			event_kind, source, status, finality, allowlist_revision, event_time, created_at, updated_at)
		SELECT gen_random_uuid(), landed.blockchain_id, landed.inclusion_block_id, landed.inclusion_position,
		       landed.inclusion_block_hash, landed.id, 'xrpl:' || landed.tx_hash || ':fee', landed.tx_hash,
		       'xrpl_transaction_fee', 'node', 'canonical', 'finalized', 1, now(), now(), now()
		  FROM chain_transactions AS landed WHERE landed.blockchain_id = ? AND landed.tx_hash = ?`,
		f.blockchainID, prepared.TxHash)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), event.blockchain_id, event.id, 'fee:' || ?, 0, ?, ?, -landed.fee,
		       '-' || landed.raw_fee, 'fee'
		  FROM chain_events AS event JOIN chain_transactions AS landed ON landed.id = event.chain_transaction_id
		 WHERE event.blockchain_id = ? AND event.event_key = 'xrpl:' || ? || ':fee'`,
		treasuryAddress, f.assetID, treasuryAddress, f.blockchainID, prepared.TxHash)
	if err := f.store.SettleNext(ctx, "settler-1"); err != nil {
		t.Fatalf("the old database settles: %v", err)
	}
	settled := f.scalar(t, settledPayout, f.withdrawalID)
	if settled != "confirmed/-: - holds=network_fee:consumed,principal:consumed "+
		"postings=network_fee:0.000012,principal:12.5 events=withdrawal.confirmed" {
		t.Fatalf("premise: the old database settled %s", settled)
	}
	return prepared, settled
}

// The restored database, with a recovery begun at the point.
func (f *fixture) restoredAt(t *testing.T, restore func(*testing.T) *gorm.DB, point time.Time) *fixture {
	t.Helper()
	restored := *f
	restored.db = restore(t)
	var err error
	if restored.store, err = NewStore(restored.db); err != nil {
		t.Fatal(err)
	}
	if err := restored.asDoor(t, func(db *gorm.DB) error {
		_, err := ops.BeginRecovery(context.Background(), db, ops.BeginRecoveryRequest{
			RecoveryPoint: point, Operator: "bob", Reason: "restored from the dump before the send"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return &restored
}

func (f *fixture) asDoor(t *testing.T, door func(*gorm.DB) error) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(db *gorm.DB) { err = door(db) })
	return err
}

// The match door settles it as the old database did; once accepted the lane never sends it again.
func (f *fixture) matchAndAccept(t *testing.T, txHash, settled string) {
	t.Helper()
	ctx := context.Background()
	if err := f.asDoor(t, func(db *gorm.DB) error {
		_, err := ops.MatchRecoveredPayout(ctx, db, ops.MatchRecoveredPayoutRequest{
			WithdrawalID: f.withdrawalID, TxHash: txHash, Operator: "alice",
			Reason: "the old database's log shows sequence 7 sent it"})
		return err
	}); err != nil {
		t.Fatalf("match: %v", err)
	}
	if got := f.scalar(t, settledPayout, f.withdrawalID); got != settled {
		t.Fatalf("the restored database settled %s, the old one %s", got, settled)
	}
	mustExec(t, f.db, `UPDATE chain_blocks SET block_time = (SELECT opened_at FROM recovery_holds)
		+ interval '5 minutes 1 second' WHERE id IN (SELECT last_block_id FROM chain_sync_checkpoints)`)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp(),
		node_heads_observed_at = clock_timestamp()`)
	if err := f.asDoor(t, func(db *gorm.DB) error {
		_, _, err := ops.AcceptRecovery(ctx, db, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "matched"})
		return err
	}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if execution, err := f.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("after the accept the lane claimed %v (%v): the payout would be sent again", execution, err)
	}
	if got := f.scalar(t, settledPayout, f.withdrawalID); got != settled {
		t.Fatalf("after the accept the payout is %s, want %s", got, settled)
	}
}
