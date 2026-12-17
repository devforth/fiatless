package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func (f adoptionFixture) leaseExpiry(t *testing.T, withdrawalID uuid.UUID) time.Time {
	t.Helper()
	var expiry time.Time
	if err := f.db.Raw(`SELECT lease_expires_at FROM withdrawals WHERE id = ?`, withdrawalID).
		Row().Scan(&expiry); err != nil {
		t.Fatalf("read the lease: %v", err)
	}
	return expiry
}

// Claims the oldest due payout and signs it, and the node accepts it; the network never includes it.
func (f adoptionFixture) sendDropped(t *testing.T, window time.Duration) PreparedTransaction {
	t.Helper()
	execution, err := f.store.Claim(context.Background(), "tron-worker", f.networks(), 2*time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer,
		SigningRequest{
			Reference: ReferenceBlock{Number: 1, ID: make([]byte, 32)}, ExpirationAfter: window,
			MaximumFeeSun: big.NewInt(1_100_000), ProviderID: "tron-node",
		})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (SendOutcome, string, error) { return SendAccepted, "SUCCESS", nil },
	); err != nil {
		t.Fatalf("record the accepted send: %v", err)
	}
	return prepared
}

// A deploy or an OOM kill between the claim and the signing: no intent, no holds, and a fence no one else may take.
func TestAClaimWhoseWorkerDiedBeforeSigningIsRequeuedAndPaid(t *testing.T) {
	f := newAdoptionFixture(t)
	if _, err := f.store.Claim(context.Background(), "tron-worker-that-died", f.networks(), time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	f.waitForClock(t, f.leaseExpiry(t, f.withdrawalID))
	node := &treasuryNode{trx: plentySun, tokens: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recover: %v", err)
		}
		if got, want := f.text(t, withdrawalState, f.withdrawalID),
			"queued - "+outbound.StrandedClaimCode+" attempts=1 fence=1 lease=none ready"; got != want {
			t.Fatalf("a dead worker's claim after recovery = %q, want %q", got, want)
		}
		f.cycle(t, worker, 1)
	})
	if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/2" || node.sent != 1 {
		t.Fatalf("the requeued payout is %s after %d sends, want broadcast/2 after 1", got, node.sent)
	}
}

// Requeued with its attempt spent: on the last one the exhaustion lane closes it, holding nothing.
func TestADeadClaimOnItsLastAttemptIsClosedByTheExhaustionLane(t *testing.T) {
	f := newAdoptionFixture(t)
	mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = 1 WHERE id = ?`, f.withdrawalID)
	if _, err := f.store.Claim(context.Background(), "tron-worker-that-died", f.networks(), time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	f.waitForClock(t, f.leaseExpiry(t, f.withdrawalID))
	f.recoverAsRuntime(t)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		reaper, err := withdrawalreaper.NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if reaped, err := reaper.FailExhausted(context.Background(), f.networks(), 10); err != nil || reaped != 1 {
			t.Fatalf("reaped = %d, %v; want the dead claim", reaped, err)
		}
	})
	if got, want := f.text(t, `SELECT status || '/' || failure_code || '/' || attempt_count || '/' ||
		(SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id) FROM withdrawals AS w WHERE id = ?`,
		f.withdrawalID), "failed/"+withdrawalreaper.FailureCode+"/1/0"; got != want {
		t.Fatalf("a dead claim on its last attempt = %s, want %s", got, want)
	}
}

// While a recovery is open a dead last attempt waits queued, holding nothing, and fails once the recovery is accepted.
func TestATronLastAttemptWaitsForTheRecoveryBeforeTheExhaustionLane(t *testing.T) {
	for _, test := range []struct {
		name, held string
		last       func(*testing.T, adoptionFixture)
	}{
		{"its own send dead", "queued - expired_without_inclusion attempts=1 fence=1 lease=none ready",
			func(t *testing.T, f adoptionFixture) {
				prepared := f.signAccepted(t, 2*time.Second)
				f.spendAttempts(t)
				f.waitForExpiry(t, prepared.Expiration)
			}},
		{"claimed unsigned behind a dead send", "queued - " + outbound.StrandedClaimCode +
			" attempts=2 fence=2 lease=none ready",
			func(t *testing.T, f adoptionFixture) {
				f.waitForExpiry(t, f.signAmbiguously(t, 2*time.Second).Expiration)
				f.recoverAsRuntime(t)
				mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = attempt_count + 1,
					next_attempt_at = clock_timestamp(), updated_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
				if _, err := f.store.Claim(context.Background(), "tron-worker-that-died", f.networks(),
					time.Second); err != nil {
					t.Fatalf("the last claim: %v", err)
				}
				f.waitForClock(t, f.leaseExpiry(t, f.withdrawalID))
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			test.last(t, f)
			accept := testutil.OpenRecoveryHold(t, f.db)
			f.recoverAsRuntime(t)
			f.recoverAsRuntime(t)
			if got := f.text(t, withdrawalState, f.withdrawalID); got != test.held || f.activeHolds(t) != 0 {
				t.Fatalf("the last attempt during the recovery = %q holding %d, want %q holding none",
					got, f.activeHolds(t), test.held)
			}
			accept()
			f.recoverAsRuntime(t)
			if got, want := f.text(t, `SELECT status || '/' || failure_code FROM withdrawals WHERE id = ?`,
				f.withdrawalID), "failed/"+outbound.AttemptsExhaustedCode; got != want {
				t.Fatalf("the last attempt after the accept = %s, want %s", got, want)
			}
		})
	}
}

// Stops its caller at the reference-block read, as a deploy does, and answers once the caller gives up.
type stoppingNode struct {
	*treasuryNode
	stop context.CancelFunc
}

func (n stoppingNode) NowBlock(ctx context.Context) (*api.BlockExtention, error) {
	n.stop()
	<-ctx.Done()
	return nil, ctx.Err()
}

// A graceful stop does not cancel the claim's release with the cycle: the claim waits out no lease, and its attempt
// is refunded.
func TestAClaimCutByAGracefulStopIsDeferredAtOnce(t *testing.T) {
	f := newAdoptionFixture(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	// As the owner: a cancelled context poisons the pinned connection a role switch uses.
	stopped, err := NewWorker(f.store, stoppingNode{&treasuryNode{trx: plentySun, tokens: plentySun}, stop}, f.signer,
		WorkerConfig{
			Owner: "tron-worker-being-stopped", NetworkIDs: f.networks(),
			LeaseDuration: time.Second, ExpirationWindow: 500 * time.Millisecond,
			MaximumFeeSun: big.NewInt(treasuryMaximumFeeSun), FeeLimitSun: treasuryFeeLimitSun, ProviderID: "tron-node",
			Absence: agreeingTronscan{},
		})
	if err != nil {
		t.Fatal(err)
	}
	if err := stopped.ProcessNext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("the stopped cycle = %v, want it cancelled", err)
	}
	if got, want := f.text(t, withdrawalState, f.withdrawalID),
		"queued - reference_block_unavailable attempts=0 fence=1 lease=none ready"; got != want {
		t.Fatalf("a claim cut by the stop = %q, want %q", got, want)
	}
	node := &treasuryNode{trx: plentySun, tokens: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		f.cycle(t, worker, 1)
	})
	if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" || node.sent != 1 {
		t.Fatalf("the payout after the restart is %s after %d sends, want broadcast/1 after 1", got, node.sent)
	}
}

// Its bytes may be on the network: only adoption or the absence proof may move it.
func TestASignedClaimWhoseWorkerDiedIsLeftToTheAbsenceProof(t *testing.T) {
	f := newAdoptionFixture(t)
	// Long enough for the signing: a lease that expires under it makes the fixture refuse itself.
	execution, err := f.store.Claim(context.Background(), "tron-worker-that-died", f.networks(), 3*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer,
		SigningRequest{
			Reference: ReferenceBlock{Number: 1, ID: make([]byte, 32)}, ExpirationAfter: time.Hour,
			MaximumFeeSun: big.NewInt(1_100_000), ProviderID: "tron-node",
		}); err != nil {
		t.Fatalf("sign: %v", err)
	}
	f.waitForClock(t, f.leaseExpiry(t, f.withdrawalID))
	f.recoverAsRuntime(t)
	if got, want := f.text(t, withdrawalState, f.withdrawalID),
		"signing tron-worker-that-died - attempts=1 fence=1 lease=held not-ready"; got != want {
		t.Fatalf("a signed claim after recovery = %q, want %q", got, want)
	}
	if got := f.activeHolds(t); got != 2 {
		t.Fatalf("active holds = %d, want both kept while the bytes can land", got)
	}
}

// True once the call returned, false once another session waits on a lock (or after 30 s): never fails the test,
// so a caller holding that lock can always release it first.
func (f adoptionFixture) returnedWithoutWaiting(done <-chan error) (bool, error) {
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		select {
		case err := <-done:
			return true, err
		default:
		}
		// pg_locks: this role cannot see another role's wait events in pg_stat_activity, only its database.
		var waiting int64
		if f.db.Raw(`SELECT count(*) FROM pg_locks WHERE NOT granted AND pid IN (
			SELECT pid FROM pg_stat_activity WHERE datname = current_database())`).Scan(&waiting).Error == nil &&
			waiting > 0 {
			return false, nil
		}
	}
	return false, nil
}

// A signing whose commit comes after its lease ran out still holds the row: recovery must pass it by, not wait
// for the commit and then requeue it beside its intent.
func TestRecoveryPassesByASigningStillCommittingPastItsLease(t *testing.T) {
	f := newAdoptionFixture(t)
	ctx := context.Background()
	execution, err := f.store.Claim(ctx, "tron-worker-slow-to-commit", f.networks(), 5*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	signing := f.db.Begin()
	defer signing.Rollback()
	slow, err := NewStore(signing)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slow.PrepareSignedTransaction(ctx, execution.Lease, f.signer, SigningRequest{
		Reference: ReferenceBlock{Number: 1, ID: make([]byte, 32)}, ExpirationAfter: time.Hour,
		MaximumFeeSun: big.NewInt(1_100_000), ProviderID: "tron-node",
	}); err != nil {
		t.Fatalf("sign: %v", err)
	}
	f.waitForClock(t, f.leaseExpiry(t, f.withdrawalID))
	f.asRuntime(t, stubNode{}, func(_ *Store, worker *Worker) {
		done := make(chan error, 1)
		go func() { done <- worker.RecoverExpired(ctx) }()
		returned, err := f.returnedWithoutWaiting(done)
		committed := signing.Commit().Error
		if !returned {
			err = <-done
		}
		if committed != nil || err != nil {
			t.Fatalf("commit the signing: %v; recovery beside it: %v", committed, err)
		}
		if !returned {
			t.Fatal("recovery waited for a signing that still holds its row")
		}
		if err := worker.RecoverExpired(ctx); err != nil {
			t.Fatalf("recovery after the commit: %v", err)
		}
	})
	if got, want := f.text(t, withdrawalState, f.withdrawalID),
		"signing tron-worker-slow-to-commit - attempts=1 fence=1 lease=held not-ready"; got != want {
		t.Fatalf("a signing that committed past its lease = %q, want %q", got, want)
	}
	if got := f.activeHolds(t); got != 2 {
		t.Fatalf("active holds = %d, want both kept while its bytes can land", got)
	}
}

// A re-claim has an earlier episode's intent, proven gone; only its own fence says whether it signed.
func TestRecoveryRequeuesADeadReclaimAndLeavesALiveOneAlone(t *testing.T) {
	f := newAdoptionFixture(t)
	second := f.seedPayout(t, f.assetID, "1.5")
	if first := f.sendDropped(t, 2*time.Second); first.WithdrawalID != f.withdrawalID {
		t.Fatalf("sent %s first, want the fixture's payout", first.WithdrawalID)
	}
	dropped := f.sendDropped(t, 2*time.Second)
	if dropped.WithdrawalID != second {
		t.Fatalf("sent %s second, want %s", dropped.WithdrawalID, second)
	}
	f.waitForExpiry(t, dropped.Expiration)
	f.recoverAsRuntime(t)
	f.recoverAsRuntime(t)
	for _, id := range []uuid.UUID{f.withdrawalID, second} {
		if got, want := f.text(t, withdrawalState, id),
			"queued - expired_without_inclusion attempts=1 fence=1 lease=none ready"; got != want {
			t.Fatalf("a dropped payout after recovery = %q, want %q", got, want)
		}
	}

	ctx := context.Background()
	if execution, err := f.store.Claim(ctx, "tron-worker-still-signing", f.networks(), 5*time.Minute); err != nil ||
		execution.Lease.WithdrawalID != f.withdrawalID {
		t.Fatalf("re-claim the first payout: %+v %v", execution, err)
	}
	if execution, err := f.store.Claim(ctx, "tron-worker-that-died", f.networks(), time.Second); err != nil ||
		execution.Lease.WithdrawalID != second {
		t.Fatalf("re-claim the second payout: %+v %v", execution, err)
	}
	live := "signing tron-worker-still-signing expired_without_inclusion attempts=2 fence=2 lease=held not-ready"
	f.asRuntime(t, stubNode{}, func(_ *Store, worker *Worker) {
		if err := worker.RecoverExpired(ctx); err != nil {
			t.Fatalf("recovery over re-claims that have not signed yet: %v", err)
		}
		if got := f.text(t, withdrawalState, f.withdrawalID); got != live {
			t.Fatalf("the live re-claim after the first recovery = %q, want %q", got, live)
		}
		f.waitForClock(t, f.leaseExpiry(t, second))
		if err := worker.RecoverExpired(ctx); err != nil {
			t.Fatalf("recovery once the dead re-claim's lease expired: %v", err)
		}
	})
	if got := f.text(t, withdrawalState, f.withdrawalID); got != live {
		t.Fatalf("the live re-claim after recovery = %q, want %q", got, live)
	}
	if got, want := f.text(t, withdrawalState, second),
		"queued - "+outbound.StrandedClaimCode+" attempts=2 fence=2 lease=none ready"; got != want {
		t.Fatalf("the dead re-claim after recovery = %q, want %q", got, want)
	}
}
