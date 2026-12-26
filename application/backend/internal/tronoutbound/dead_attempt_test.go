package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Answers every read and accepts every send, counting them; cancel or hang cuts the caller mid-send.
type sendCountingNode struct {
	fundedTreasury
	sends  *int
	cancel context.CancelFunc
	hang   bool
}

func (sendCountingNode) NowBlock(context.Context) (*api.BlockExtention, error) {
	return &api.BlockExtention{
		Blockid:     make([]byte, 32),
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: 7}},
	}, nil
}

func (n sendCountingNode) BroadcastRaw(ctx context.Context, _ []byte) (bool, string, error) {
	*n.sends++
	switch {
	case n.cancel != nil:
		n.cancel()
		return false, "", ctx.Err()
	case n.hang:
		<-ctx.Done()
		return false, "", ctx.Err()
	}
	return true, "SUCCESS", nil
}

const deadAttemptPayout = `
	SELECT status || ' ' || COALESCE(failure_code, '-') || ' ' || COALESCE(last_error, '-')
	    || ' attempts=' || attempt_count || '/' || max_attempts
	    || ' intents=' || (SELECT count(*) FROM signed_transaction_intents AS intent WHERE intent.withdrawal_id = w.id)
	    || ' started=' || (SELECT count(*) FROM outbound_broadcast_attempts AS attempt
	                        WHERE attempt.withdrawal_id = w.id AND attempt.status = 'started')
	    || ' holds=' || (SELECT count(*) FROM withdrawal_reservations AS hold
	                      WHERE hold.withdrawal_id = w.id AND hold.status = 'active')
	  FROM withdrawals AS w WHERE w.id = ?`

func (f adoptionFixture) attemptOutcomes(t *testing.T) string {
	t.Helper()
	return f.text(t, `
		SELECT string_agg(status || ':' || COALESCE(safe_error_code, '-'), ',' ORDER BY created_at)
		  FROM outbound_broadcast_attempts WHERE withdrawal_id = ?`, f.withdrawalID)
}

// A real fiatless_runtime login: a cancelled context drops its own connection, not a role-switched one.
func (f adoptionFixture) runtimeLogin(t *testing.T) *Store {
	t.Helper()
	runtimeDB, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)),
		&gorm.Config{})
	if err != nil {
		t.Fatalf("log in as fiatless_runtime: %v", err)
	}
	t.Cleanup(func() {
		if raw, err := runtimeDB.DB(); err == nil {
			_ = raw.Close()
		}
	})
	store, err := NewStore(runtimeDB)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func (f adoptionFixture) shortWindowWorker(t *testing.T, store *Store, node Node, owner string) *Worker {
	t.Helper()
	worker, err := NewWorker(store, node, f.signer, WorkerConfig{
		Owner: owner, NetworkIDs: f.networks(), LeaseDuration: 3 * time.Second, ExpirationWindow: 2 * time.Second,
		MaximumFeeSun: big.NewInt(treasuryMaximumFeeSun), FeeLimitSun: treasuryFeeLimitSun, ProviderID: "tron-node",
		Absence: agreeingTronscan{},
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}
	return worker
}

// Past the signed expiration and the first claim's lease, with the chain read past both.
func (f adoptionFixture) passTheWindow(t *testing.T) {
	t.Helper()
	var expiration, leaseEnd time.Time
	if err := f.db.Raw(`SELECT max(tron_expiration) FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		f.withdrawalID).Scan(&expiration).Error; err != nil {
		t.Fatalf("read the expiration: %v", err)
	}
	if err := f.db.Raw(`SELECT COALESCE(lease_expires_at, clock_timestamp()) FROM withdrawals WHERE id = ?`,
		f.withdrawalID).Scan(&leaseEnd).Error; err != nil {
		t.Fatalf("read the lease: %v", err)
	}
	if leaseEnd.After(expiration) {
		expiration = leaseEnd
	}
	f.waitForExpiry(t, expiration)
}

// A send no worker recorded, by a crash, a stop or the task deadline, is signed again once proven absent, spending
// only the attempt it used.
func TestASendNoWorkerRecordedIsSignedAgainOnceProvenAbsent(t *testing.T) {
	for _, variant := range []struct {
		name, attempts string
		first          func(t *testing.T, f adoptionFixture, sends *int)
	}{
		{"the worker dies before it records the send", "started:-", func(t *testing.T, f adoptionFixture, _ *int) {
			execution, err := f.store.Claim(context.Background(), "tron-worker-that-dies", f.networks(), 3*time.Second)
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			if _, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer,
				SigningRequest{
					Reference: ReferenceBlock{Number: 1, ID: make([]byte, 32)}, ExpirationAfter: 2 * time.Second,
					MaximumFeeSun: big.NewInt(treasuryMaximumFeeSun), FeeLimitSun: treasuryFeeLimitSun,
					ProviderID: "tron-node",
				}); err != nil {
				t.Fatalf("sign: %v", err)
			}
		}},
		{"a shutdown cancels the send", "ambiguous:send_outcome_unknown", func(t *testing.T, f adoptionFixture, sends *int) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			node := sendCountingNode{sends: sends, cancel: cancel}
			if err := f.shortWindowWorker(t, f.runtimeLogin(t), node, "tron-worker-shut-down").ProcessNext(ctx); err != nil {
				t.Fatalf("the cancelled cycle: %v", err)
			}
		}},
		{"the node answers the send after the task deadline", "ambiguous:send_outcome_unknown",
			func(t *testing.T, f adoptionFixture, sends *int) {
				ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				defer cancel()
				node := sendCountingNode{sends: sends, hang: true}
				if err := f.shortWindowWorker(t, f.runtimeLogin(t), node, "tron-worker-timed-out").ProcessNext(ctx); err != nil {
					t.Fatalf("the timed-out cycle: %v", err)
				}
			}},
	} {
		t.Run(variant.name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			sends := 0
			variant.first(t, f, &sends)
			if got := f.attemptOutcomes(t); got != variant.attempts {
				t.Fatalf("attempts after the first claim = %s, want %s", got, variant.attempts)
			}

			f.passTheWindow(t)
			f.recoverAsRuntime(t)
			if got, want := f.text(t, deadAttemptPayout, f.withdrawalID),
				"queued - expired_without_inclusion attempts=1/10 intents=1 started=0 holds=0"; got != want {
				t.Fatalf("after the absence proof = %q, want %q", got, want)
			}
			if variant.attempts == "started:-" {
				if got := f.attemptOutcomes(t); got != "ambiguous:send_outcome_unrecorded" {
					t.Fatalf("the dead worker's attempt = %s, want closed as unrecorded", got)
				}
			}

			before := sends
			f.asRuntime(t, sendCountingNode{sends: &sends}, func(store *Store, _ *Worker) {
				worker := f.shortWindowWorker(t, store, sendCountingNode{sends: &sends}, "tron-outbound")
				if err := worker.ProcessNext(context.Background()); err != nil {
					t.Fatalf("the claim after the proof: %v", err)
				}
			})
			if got, want := f.text(t, deadAttemptPayout, f.withdrawalID),
				"broadcast - expired_without_inclusion attempts=2/10 intents=2 started=0 holds=2"; got != want {
				t.Fatalf("after the next claim = %q, want %q", got, want)
			}
			if sends != before+1 {
				t.Fatalf("the next claim sent %d times, want once", sends-before)
			}
		})
	}
}

// On its last attempt the proof fails the payout instead, and closes the attempt no worker finished.
func TestADeadWorkersAttemptIsClosedWhenItsPayoutRunsOutOfAttempts(t *testing.T) {
	f := newAdoptionFixture(t)
	mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = 1 WHERE id = ?`, f.withdrawalID)
	execution, err := f.store.Claim(context.Background(), "tron-worker-that-dies", f.networks(), 3*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, SigningRequest{
		Reference: ReferenceBlock{Number: 1, ID: make([]byte, 32)}, ExpirationAfter: 2 * time.Second,
		MaximumFeeSun: big.NewInt(treasuryMaximumFeeSun), ProviderID: "tron-node",
	}); err != nil {
		t.Fatalf("sign: %v", err)
	}
	f.passTheWindow(t)
	f.recoverAsRuntime(t)
	if got := f.text(t, deadAttemptPayout, f.withdrawalID); !strings.HasPrefix(got,
		"failed attempts_exhausted attempts_exhausted attempts=1/1 intents=1 started=0 holds=0") {
		t.Fatalf("after the proof on the last attempt = %q, want failed attempts_exhausted", got)
	}
	if got := f.attemptOutcomes(t); got != "ambiguous:send_outcome_unrecorded" {
		t.Fatalf("the dead worker's attempt = %s, want closed as unrecorded", got)
	}
}

// The backup caught a worker between its signature and the send. The accept waits out what it signed; then the payout
// waits for a person with nothing held, and the approved payout is signed and sent once more.
func TestTheAcceptWaitsOutADeadWorkersSendAndTheApprovedPayoutIsSentOnce(t *testing.T) {
	f := newAdoptionFixture(t)
	ctx := context.Background()
	execution, err := f.store.Claim(ctx, "tron-worker-that-dies", f.networks(), 3*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	prepared, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, SigningRequest{
		Reference: ReferenceBlock{Number: 1, ID: make([]byte, 32)}, ExpirationAfter: 8 * time.Second,
		MaximumFeeSun: big.NewInt(treasuryMaximumFeeSun), FeeLimitSun: treasuryFeeLimitSun, ProviderID: "tron-node",
	})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	testutil.OpenRecoveryHold(t, f.db)
	testutil.RecoveryPastItsMargin(t, f.db)
	testutil.TreasuryWallet(t, f.db, f.blockchainID)
	accept := func() (err error) {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			_, err = ops.AcceptRecovery(ctx, runtime, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "read"})
		})
		return err
	}
	// The scanner past the recovery's first minutes and the dead worker's lease over, the send may still land.
	f.ingestBlockAt(t, prepared.Expiration.Add(-time.Second))
	f.waitForClock(t, time.Now().Add(4*time.Second))
	var refusal *ops.RecoveryRefusal
	if err := accept(); !errors.As(err, &refusal) || refusal.Code != ops.RecoveryNotSettled ||
		!strings.Contains(refusal.Message, "signed a transaction that may still land") {
		t.Fatalf("the accept while the send may land: %v", err)
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = runtime.Exec(`UPDATE withdrawals SET status = 'needs_approval', approval_reason = 'a restore',
			next_attempt_at = NULL, lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			updated_at = clock_timestamp() WHERE id = ?`, f.withdrawalID).Error
	})
	if testutil.PostgresCode(err) != "23514" || !strings.Contains(err.Error(), "signed bytes can never land") {
		t.Fatalf("the schema sent a payout whose send may land to approval: %v", err)
	}
	f.passTheWindow(t)
	if err := accept(); err != nil {
		t.Fatalf("the accept once the send expired: %v", err)
	}
	if got, want := f.text(t, deadAttemptPayout, f.withdrawalID),
		"needs_approval - - attempts=1/11 intents=1 started=0 holds=0"; got != want {
		t.Fatalf("after the accept = %q, want %q", got, want)
	}
	sends := 0
	for _, want := range []string{"needs_approval - - attempts=1/11 intents=1 started=0 holds=0",
		"broadcast - - attempts=2/11 intents=2 started=0 holds=2"} {
		f.asRuntime(t, sendCountingNode{sends: &sends}, func(store *Store, _ *Worker) {
			if err := f.shortWindowWorker(t, store, sendCountingNode{sends: &sends}, "tron-outbound").ProcessNext(ctx); err != nil {
				t.Fatalf("the lane's cycle: %v", err)
			}
		})
		if got := f.text(t, deadAttemptPayout, f.withdrawalID); got != want {
			t.Fatalf("after the lane's cycle = %q, want %q", got, want)
		}
		if sends == 0 {
			opstest.Approve(t, f.db, f.withdrawalID)
		}
	}
	if sends != 1 {
		t.Fatalf("the payout was sent %d times, want once", sends)
	}
}
