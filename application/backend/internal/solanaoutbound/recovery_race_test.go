package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

const proofPauseKey = 7_774_201

// Holds every caller of the absence proof inside its statement, after that statement's snapshot, until release.
// The wrapper keeps the original's body and snapshot; it stands in for a slow statement.
func (f *fixture) pauseTheAbsenceProof(t *testing.T) (release func()) {
	t.Helper()
	mustExec(t, f.db, `ALTER FUNCTION solana_signed_send_is_provably_absent(uuid, uuid)
		RENAME TO paused_solana_signed_send_is_provably_absent`)
	mustExec(t, f.db, `
		CREATE FUNCTION solana_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid)
		RETURNS boolean LANGUAGE sql STABLE SET search_path TO 'pg_catalog', 'public' AS $$
			SELECT pg_advisory_xact_lock_shared(7774201);
			SELECT public.paused_solana_signed_send_is_provably_absent(checked_withdrawal_id, checked_blockchain_id);
		$$`)
	pool, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	holder, err := pool.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(context.Background(), `SELECT pg_advisory_lock($1)`, proofPauseKey); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			_, _ = holder.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, proofPauseKey)
			_ = holder.Close()
		})
	}
	t.Cleanup(release)
	return release
}

// Returns once recovery waits inside the paused proof, or has already answered without reaching it.
func (f *fixture) awaitRecovery(t *testing.T, recovered chan error) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if len(recovered) > 0 {
			return
		}
		var waiting int64
		if err := f.db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`).
			Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
	}
	var sessions []string
	_ = f.db.Raw(`SELECT state || '/' || COALESCE(wait_event_type, '-') || '/' || COALESCE(wait_event, '-') || '/' ||
		left(regexp_replace(query, '\s+', ' ', 'g'), 160) FROM pg_stat_activity WHERE datname = current_database()`).
		Scan(&sessions).Error
	t.Fatalf("recovery neither reached the absence proof nor answered; sessions %q", sessions)
}

// A (fence 1) went unanswered, aged out and was proven absent; the payout is re-claimed at fence 2.
func (f *fixture) reclaimAfterAnExpiredSend(t *testing.T, lastAttempt bool) *Execution {
	t.Helper()
	f.held(t, 100_000, 100_100)
	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("requeue A once provably absent: %v", err)
	}
	f.makeClaimable(t)
	execution := f.claim(t)
	if lastAttempt {
		f.spendAttempts(t)
	}
	return execution
}

// Recovery runs while the fence-2 worker signs B, and B's signing commits after recovery's snapshot.
func (f *fixture) reSignDuringRecovery(t *testing.T, execution *Execution) (PreparedTransaction, error) {
	t.Helper()
	release := f.pauseTheAbsenceProof(t)
	recovered := make(chan error, 1)
	go func() {
		recovered <- f.store.RecoverExpired(context.Background(), "recovery-replica",
			[]uuid.UUID{f.blockchainID}, pastExpiry, f.ingestion(pastExpiry), time.Second)
	}()
	f.awaitRecovery(t, recovered)
	// B: a fresh blockhash, includable until height 100_250.
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(pastExpiry, 100_250))
	release()
	if err != nil {
		t.Fatalf("sign B: %v", err)
	}
	return prepared, <-recovered
}

func (f *fixture) payoutState(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT w.status || ' fence=' || w.lease_fencing_token || ' holds=' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active')
		  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID)
}

// Signing holds the payout FOR SHARE and writes no new row version, so nothing re-checks a recovery statement
// whose snapshot predates B and whose row lock follows B's commit: only the fence scope keeps B's holds.
func TestRecoveryNeverReleasesAReSignThatCommitsDuringItsStatement(t *testing.T) {
	for _, lastAttempt := range []bool{false, true} {
		t.Run(fmt.Sprintf("last attempt %t", lastAttempt), func(t *testing.T) {
			f := newFixture(t)
			execution := f.reclaimAfterAnExpiredSend(t, lastAttempt)

			_, recoveryErr := f.reSignDuringRecovery(t, execution)

			if !errors.Is(recoveryErr, ErrStillLive) {
				t.Fatalf("recovery answered %v on a payout whose B can land until 100250: %s",
					recoveryErr, f.payoutState(t))
			}
			if got := f.payoutState(t); got != "signing fence=2 holds=2" {
				t.Fatalf("payout = %s, want B's claim left signing with both of its holds", got)
			}
		})
	}
}

// The fence scope is a signing row's: an exhausted payout whose last claim never signed is still closed.
func TestAnExhaustedSolanaPayoutWhoseLastClaimNeverSignedIsClosed(t *testing.T) {
	f := newFixture(t)
	retry := f.reclaimAfterAnExpiredSend(t, false)
	if err := f.store.ReleaseClaim(context.Background(), retry.Lease, 0, "signing_failed"); err != nil {
		t.Fatalf("release the unsigned retry: %v", err)
	}
	f.spendAttempts(t)

	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("close the exhausted payout: %v", err)
	}
	if got := f.scalar(t, `SELECT status || ' ' || failure_code || ' fence=' || lease_fencing_token
		FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "failed attempts_exhausted fence=2" {
		t.Fatalf("payout = %s, want failed as attempts_exhausted at the unsigned retry's fence", got)
	}
}

// B pays whatever recovery did, so its landing must settle the payout and debit the ledger.
func TestAReSignThatRacedRecoverySettlesWhenItLands(t *testing.T) {
	f := newFixture(t)
	execution := f.reclaimAfterAnExpiredSend(t, false)
	prepared, _ := f.reSignDuringRecovery(t, execution)

	// The worker sends before it records, so B pays whatever the record answers.
	_, sendErr := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (SendOutcome, string, error) { return SendAccepted, "sig-B", nil })
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
	f.recordIngestedHeight(t, 100_300)
	worker, err := NewWorker(f.store, &broadcastNode{}, f.signer, WorkerConfig{
		Owner: "fiatless-solana-outbound", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: 90 * time.Second, FeeLamports: 5000, RetryDelay: 5 * time.Second, ProviderID: "solana-rpc",
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}
	for range 3 {
		_ = worker.RecoverExpired(context.Background())
		_ = worker.SettleNext(context.Background())
	}
	if got := f.scalar(t, `
		SELECT w.status || ' SOL=' || (SELECT trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END))
		                                  FROM project_asset_postings WHERE chain_asset_id = ?)
		  FROM withdrawals AS w WHERE w.id = ?`, f.nativeAssetID, f.withdrawalID); got != "confirmed SOL=97.499995" {
		t.Fatalf("payout = %s (recording B's send answered %v), want confirmed with 2.5 SOL and its fee debited "+
			"from 100", got, sendErr)
	}
}

type signalSigner struct {
	inner   Signer
	signing chan struct{}
	once    sync.Once
}

func (s *signalSigner) Address() string { return s.inner.Address() }

// Signs slowly, inside Prepare's transaction, after it took the payout FOR SHARE.
func (s *signalSigner) Sign(plan TransferPlan) (string, string, error) {
	s.once.Do(func() { close(s.signing) })
	time.Sleep(20 * time.Millisecond)
	return s.inner.Sign(plan)
}

// No pause and no schema change: recoveries run back to back, as a second replica would, while B signs.
func TestBackToBackRecoveriesNeverReleaseAReSignInFlight(t *testing.T) {
	ctx := context.Background()
	for iteration := range 20 {
		t.Run(fmt.Sprintf("iteration %d", iteration), func(t *testing.T) {
			f := newFixture(t)
			nets := []uuid.UUID{f.blockchainID}
			execution := f.reclaimAfterAnExpiredSend(t, false)

			// Warm connections, or a fresh pool loses the race to its own dial.
			pool, err := f.db.DB()
			if err != nil {
				t.Fatal(err)
			}
			pool.SetMaxIdleConns(8)
			var warm sync.WaitGroup
			for range 4 {
				warm.Add(1)
				go func() { defer warm.Done(); _ = f.db.Exec(`SELECT pg_sleep(0.02)`).Error }()
			}
			warm.Wait()

			signer := &signalSigner{inner: f.signer, signing: make(chan struct{})}
			stop := make(chan struct{})
			var released atomic.Int64
			var replicas sync.WaitGroup
			for range 2 {
				replicas.Add(1)
				go func() {
					defer replicas.Done()
					select {
					case <-signer.signing:
					case <-stop:
						return
					}
					for {
						select {
						case <-stop:
							return
						default:
						}
						if f.store.RecoverExpired(ctx, "recovery-replica", nets,
							pastExpiry, f.ingestion(pastExpiry), time.Second) == nil {
							released.Add(1)
							return
						}
					}
				}()
			}
			_, prepareErr := f.store.PrepareSignedTransaction(ctx, execution.Lease, signer, f.request(pastExpiry, 100_250))
			time.Sleep(10 * time.Millisecond)
			close(stop)
			replicas.Wait()
			if prepareErr != nil {
				t.Fatalf("sign B: %v", prepareErr)
			}
			if released.Load() > 0 {
				t.Fatalf("a recovery released the payout while B signed: %s", f.payoutState(t))
			}
			if got := f.payoutState(t); got != "signing fence=2 holds=2" {
				t.Fatalf("payout = %s, want B's claim left signing with both of its holds", got)
			}
		})
	}
}
