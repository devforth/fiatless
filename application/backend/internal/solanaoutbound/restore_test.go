package solanaoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/ops"
	"fiatless/internal/outbound"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const payoutPostings = `
	SELECT w.status || ' ' || COALESCE((SELECT string_agg(p.role || '=' || trim_scale(p.amount)::text, ',' ORDER BY p.role)
	                                      FROM project_asset_postings AS p WHERE p.withdrawal_id = w.id), '-')
	  FROM withdrawals AS w WHERE w.id = ?`

func (f *fixture) runtime(t *testing.T, door func(*gorm.DB) error) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) { err = door(runtime) })
	return err
}

// Before: no door settled a Solana payout the old database paid after the restore point, so the recovery stayed open
// with every network held, and the restored lane paid it again under a fresh blockhash once accepted. Now it settles
// on the transfer as the lane did, the rent of the token account it opened included.
func TestARestoredSolanaPayoutSettlesOnTheTransferThatPaidIt(t *testing.T) {
	for _, token := range []bool{false, true} {
		t.Run(map[bool]string{false: "SOL", true: "a token opening its account"}[token], func(t *testing.T) {
			var f *fixture
			var request SigningRequest
			if token {
				f = newSPLFixture(t)
				request = f.splRequest(100_000, 100_100, destinationRentLamports)
			} else {
				f = newFixture(t)
				request = f.request(100_000, 100_100)
			}
			point := f.now(t)
			restore := testutil.Dump(t, f.db)

			prepared, settled := f.pay(t, f.claim(t), request, token)
			want := "confirmed network_fee=0.000005,principal=2.5"
			if token {
				want = "confirmed network_fee=0.000005,principal=2.5,rent=0.00203928"
			}
			if settled != want {
				t.Fatalf("premise: the old database settled %s", settled)
			}

			restored := f.restoredAt(t, restore, point)
			testutil.Replay(t, f.db, restored.db, f.blockchainID, prepared.TxHash)
			if _, err := restored.store.Claim(context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, outbound.ErrNoWork) {
				t.Fatalf("the restored lane claimed during the recovery: %v", err)
			}
			restored.matchAndAccept(t, prepared.TxHash, settled)
		})
	}
}

// A last attempt claimed before the point and paid after it stays queued while held, not failed, so it is matched.
func TestARestoredSolanaPayoutPaidOnItsLastAttemptIsMatchedNotFailed(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.accepted(t, 100_000, 100_100)
	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("requeue the dropped first send: %v", err)
	}
	mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = attempt_count + 1, next_attempt_at = clock_timestamp(),
		updated_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
	execution, err := f.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, 3*time.Second)
	if err != nil {
		t.Fatalf("the last claim: %v", err)
	}
	point := f.now(t)
	restore := testutil.Dump(t, f.db)

	request := f.request(100_200, 100_300)
	request.Window.Blockhash = "4uQeVj5tqViQh7yWWGStvkEG1Zmhx6uasJtWCJziofM"
	prepared, settled := f.pay(t, execution, request, false)

	restored := f.restoredAt(t, restore, point)
	for deadline := time.Now().Add(30 * time.Second); restored.scalar(t,
		`SELECT (lease_expires_at < clock_timestamp())::text FROM withdrawals WHERE id = ?`, f.withdrawalID) != "true"; {
		if time.Now().After(deadline) {
			t.Fatal("the last claim's lease never expired")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := restored.store.lane.RequeueStrandedClaims(ctx, []uuid.UUID{f.blockchainID}); err != nil {
		t.Fatalf("requeue the stranded last claim during the recovery: %v", err)
	}
	for cycle := 0; cycle < 2; cycle++ {
		if err := restored.recover(t, pastExpiry, pastExpiry); !errors.Is(err, ErrStillLive) {
			t.Fatalf("RecoverExpired cycle %d during the recovery: %v, want nothing to recover", cycle, err)
		}
	}
	if got := restored.scalar(t, `
		SELECT status || ' ' || COALESCE(failure_code, '-') || ' ' || attempt_count || '/' || max_attempts ||
		       ' holds=' || (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active')
		  FROM withdrawals AS w WHERE id = ?`, f.withdrawalID); got != "queued - 2/2 holds=0" {
		t.Fatalf("during the recovery the stranded last attempt is %s, want queued - 2/2 holds=0", got)
	}
	testutil.Replay(t, f.db, restored.db, f.blockchainID, prepared.TxHash)
	restored.matchAndAccept(t, prepared.TxHash, settled)
}

func (f *fixture) now(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	if err := f.db.Raw(`SELECT clock_timestamp()`).Row().Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

// The old database signs and sends the claim; the chain confirms it and the lane settles it.
func (f *fixture) pay(t *testing.T, execution *Execution, request SigningRequest, token bool) (PreparedTransaction, string) {
	t.Helper()
	ctx := context.Background()
	prepared, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, request)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := f.store.Broadcast(ctx, prepared, func(context.Context, string) (SendOutcome, string, error) {
		return SendAccepted, "sig", nil
	}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.landAt(t, prepared.TxHash, 600_001, token)
	if err := f.store.SettleNext(ctx, "settler-1"); err != nil {
		t.Fatalf("the old database settles: %v", err)
	}
	return prepared, f.scalar(t, payoutPostings, f.withdrawalID)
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
	if err := restored.runtime(t, func(runtime *gorm.DB) error {
		_, err := ops.BeginRecovery(context.Background(), runtime, ops.BeginRecoveryRequest{
			RecoveryPoint: point, Operator: "bob", Reason: "restored from the dump before the send"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return &restored
}

// The match door settles it as the old database did; once accepted the lane never sends it again.
func (f *fixture) matchAndAccept(t *testing.T, txHash, settled string) {
	t.Helper()
	ctx := context.Background()
	if err := f.runtime(t, func(runtime *gorm.DB) error {
		_, err := ops.MatchRecoveredPayout(ctx, runtime, ops.MatchRecoveredPayoutRequest{
			WithdrawalID: f.withdrawalID, TxHash: txHash, Operator: "alice",
			Reason: "the old database's log shows it sent"})
		return err
	}); err != nil {
		t.Fatalf("match: %v", err)
	}
	if got := f.scalar(t, payoutPostings, f.withdrawalID); got != settled {
		t.Fatalf("the restored database settled %s, the old one %s", got, settled)
	}
	mustExec(t, f.db, `UPDATE chain_blocks SET block_time = (SELECT opened_at FROM recovery_holds)
		+ interval '5 minutes 1 second' WHERE id IN (SELECT last_block_id FROM chain_sync_checkpoints)`)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp(),
		node_heads_observed_at = clock_timestamp()`)
	if err := f.runtime(t, func(runtime *gorm.DB) error {
		_, _, err := ops.AcceptRecovery(ctx, runtime, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "matched"})
		return err
	}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if lease, err := f.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("after the accept the lane claimed %v (%v): the payout would be sent again", lease, err)
	}
	if got := f.scalar(t, payoutPostings, f.withdrawalID); got != settled {
		t.Fatalf("after the accept the payout is %s, want %s", got, settled)
	}
}
