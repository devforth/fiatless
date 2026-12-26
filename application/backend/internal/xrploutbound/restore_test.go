package xrploutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Before: the restored lane paid a payout the old database had paid after the restore point again, at the account's next
// sequence. Now the accept records its transfer, and the payout waits for a person who ends it on that transfer.
func TestARestoredXRPLPayoutIsNeverSentAgainAndEndsOnTheTransferThatPaidIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	point := f.now(t)
	restore := testutil.Dump(t, f.db)

	prepared := f.payAtSequence7(t, f.claim(t))

	restored := f.restoredAt(t, restore, point)
	paying := testutil.Replay(t, f.db, restored.db, f.blockchainID, prepared.TxHash)
	if _, err := restored.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the restored lane claimed during the recovery: %v", err)
	}
	restored.acceptAsPaid(t, f, paying)
}

// A last attempt claimed before the point and paid after it is requeued while held, not failed.
func TestARestoredXRPLPayoutPaidOnItsLastAttemptIsNotFailed(t *testing.T) {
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

	prepared := f.payAtSequence7(t, execution)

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
	restored.acceptAsPaid(t, f, testutil.Replay(t, f.db, restored.db, f.blockchainID, prepared.TxHash))
}

// Before: with the XRPL family switched off during the recovery, recovery-accept left its scanner out and passed before
// it read the old database's transfer, and once the family was on again the restored lane signed the payout again at
// sequence 8. Now the accept waits for that scanner while the payout is not final.
func TestTheAcceptWaitsForTheScannerOfAnXRPLFamilySwitchedOffDuringTheRecovery(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	point := f.now(t)
	restore := testutil.Dump(t, f.db)

	prepared := f.payAtSequence7(t, f.claim(t))

	restored := f.restoredAt(t, restore, point)
	family := `UPDATE chains SET is_active = ? WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)`
	mustExec(t, restored.db, family, false, f.blockchainID)
	err := restored.asDoor(t, func(db *gorm.DB) error {
		_, err := ops.AcceptRecovery(ctx, db, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "decided"})
		return err
	})
	var refusal *ops.RecoveryRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.RecoveryNotSettled ||
		!strings.Contains(refusal.Message, "its family is off") {
		t.Fatalf("the accept with the XRPL family off and its scanner behind = %v, want it to wait for that scanner", err)
	}
	mustExec(t, restored.db, family, true, f.blockchainID)
	restored.acceptAsPaid(t, f, testutil.Replay(t, f.db, restored.db, f.blockchainID, prepared.TxHash))
}

// Not final at the point, claimed or sent: an expired send proven absent goes back to the queue and is paid again.
func TestTheAcceptWaitsForTheScannerOfAnXRPLFamilySwitchedOffWhileItsPayoutIsInFlight(t *testing.T) {
	t.Parallel()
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
			_, err := ops.AcceptRecovery(ctx, db, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "decided"})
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

// The backup holds a payout whose own transaction landed, not settled yet: it does not hold the accept, and its lane
// settles it.
func TestTheAcceptLeavesAnXRPLPayoutItsOwnTransactionPaidToItsLane(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	prepared := f.broadcastAccepted(t)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)
	restored := f.restoredAt(t, testutil.Dump(t, f.db), f.now(t))
	restored.accept(t)
	if err := restored.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the restored payout: %v", err)
	}
	if got := restored.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "confirmed" {
		t.Fatalf("the payout its own transaction paid is %s", got)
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
func (f *fixture) payAtSequence7(t *testing.T, execution *Execution) PreparedTransaction {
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
		"postings=network_fee:0.000012,principal:12.5 events=payout.confirmed" {
		t.Fatalf("premise: the old database settled %s", settled)
	}
	return prepared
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

// The accept, every scanner past the recovery's margin.
func (f *fixture) accept(t *testing.T) {
	t.Helper()
	f.scannedAfterTheMargin(t, 21)
	testutil.TreasuryWallet(t, f.db, f.blockchainID)
	if err := f.asDoor(t, func(db *gorm.DB) error {
		_, err := ops.AcceptRecovery(context.Background(), db,
			ops.AcceptRecoveryRequest{Operator: "alice", Reason: "read"})
		return err
	}); err != nil {
		t.Fatalf("accept: %v", err)
	}
}

func (f *fixture) acceptAsPaid(t *testing.T, lost *fixture, paying uuid.UUID) {
	t.Helper()
	f.accept(t)
	opstest.AcceptedAsPaid(t, lost.db, f.db, f.withdrawalID, paying, func() error {
		_, err := f.store.Claim(context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, time.Minute)
		return err
	})
}
