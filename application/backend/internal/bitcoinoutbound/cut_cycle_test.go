package bitcoinoutbound

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type recordingNode struct{ sent [][]byte }

func (n *recordingNode) SendRaw(_ context.Context, raw []byte) (SendOutcome, string, error) {
	n.sent = append(n.sent, append([]byte(nil), raw...))
	return SendAccepted, "", nil
}

func (n *recordingNode) TestMempoolAccept(context.Context, []byte) (string, error) { return "", nil }

// A signing that committed though its cycle never learned it: a cut's deferral refuses it, leaving it to the
// stranded-send recovery, and after the lane's own release the next claim sends only those bytes again.
func TestABitcoinSigningThatCommittedUnseenGoesOutOnlyAsItsOwnBytes(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if err := f.store.lane.DeferUnsignedClaim(context.Background(), execution.Lease, time.Second,
		outbound.SigningInterruptedCode); !errors.Is(err, outbound.ErrClaimSigned) {
		t.Fatalf("deferring a claim whose signing committed = %v, want ErrClaimSigned", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "signing" {
		t.Fatalf("the payout is %s, want signing for the stranded-send recovery", got)
	}
	if err := f.store.ReleaseClaim(context.Background(), execution.Lease, 0, CodeSigningFailed); err != nil {
		t.Fatalf("release: %v", err)
	}
	node := &recordingNode{}
	if err := f.worker(t, node, &stubFees{rate: 10}).ProcessNext(context.Background()); err != nil {
		t.Fatalf("the next cycle: %v", err)
	}
	if len(node.sent) != 1 || !bytes.Equal(node.sent[0], prepared.Wire()) {
		t.Fatalf("the next claim sent %d transactions, want the committed signing's own bytes once", len(node.sent))
	}
	if got := f.scalar(t, `SELECT status || '/' || tx_hash FROM withdrawals WHERE id = ?`, f.withdrawalID); got !=
		"broadcast/"+prepared.TxID {
		t.Fatalf("the payout is %s, want broadcast/%s", got, prepared.TxID)
	}
}

// The coin lock waits out the cycle's deadline, as a slow statement does.
func (f *outboundFixture) cutAtTheCoinLock(t *testing.T) {
	t.Helper()
	if err := f.db.Callback().Row().Before("gorm:row").Register("test:cut-at-the-coin-lock", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "FOR UPDATE OF coin SKIP LOCKED") {
			<-tx.Statement.Context.Done()
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// A cycle its deadline cut still frees its claim: released on the cycle's own expired context, the payout or the run
// waited out its whole lease. A cut is not a failure, so neither spends its attempt.
func TestACycleCutByItsDeadlineStillReleasesItsClaim(t *testing.T) {
	t.Run("a payout", func(t *testing.T) {
		f := newOutboundFixture(t)
		f.fund(t, nonPalindromicTxID, 0, 900_000)
		f.cutAtTheCoinLock(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}).ProcessNext(ctx)
		if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "the claim") {
			t.Fatalf("the cut cycle = %v, want its deadline and a released claim", err)
		}
		if got := f.scalar(t, `SELECT status || '/' || COALESCE(lease_owner, '-') || '/' || COALESCE(last_error, '-')
			|| '/' || attempt_count FROM withdrawals WHERE id = ?`, f.withdrawalID); got !=
			"queued/-/signing_interrupted/0" {
			t.Fatalf("the payout is %s, want queued/-/signing_interrupted/0", got)
		}
	})

	t.Run("a consolidation", func(t *testing.T) {
		f := newOutboundFixture(t)
		f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
		f.cutAtTheCoinLock(t)
		worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 1})
		if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), f.sweepSettings()); err != nil {
			t.Fatalf("open a run: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := worker.SweepNext(ctx, f.sweepSettings())
		if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "release the sweep claim") {
			t.Fatalf("the cut cycle = %v, want its deadline and a released claim", err)
		}
		if got := f.scalar(t, `SELECT status || '/' || COALESCE(lease_owner, '-') || '/' || attempt_count
			FROM bitcoin_sweep_runs`); got != "queued/-/0" {
			t.Fatalf("the run is %s, want queued/-/0", got)
		}
	})

	// The other ways a cycle ends its claim, each on a context already over.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	for name, end := range map[string]struct {
		run  func(*outboundFixture, *Execution) error
		want string
	}{
		"deferred": {func(f *outboundFixture, claim *Execution) error {
			return f.store.lane.DeferUnsignedClaim(expired, claim.Lease, time.Second, "rpc_estimate_failed")
		}, "queued/-/0"},
		"released unsigned": {func(f *outboundFixture, claim *Execution) error {
			return f.store.lane.ReleaseUnsignedClaim(expired, claim.Lease, time.Second, string(CodeSigningFailed))
		}, "queued/-/1"},
		"failed": {func(f *outboundFixture, claim *Execution) error {
			return f.store.FailUnsignedClaim(expired, claim.Lease, CodeAmountBelowDustLimit, amountBelowDustMessage)
		}, "failed/-/1"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			claim, err := f.store.Claim(context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, time.Minute)
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			if err := end.run(f, claim); err != nil {
				t.Fatalf("ending the claim on an expired context: %v", err)
			}
			if got := f.scalar(t, `SELECT status || '/' || COALESCE(lease_owner, '-') || '/' || attempt_count
				FROM withdrawals WHERE id = ?`, f.withdrawalID); got != end.want {
				t.Fatalf("the payout is %s, want %s", got, end.want)
			}
		})
	}

	t.Run("a consolidation released", func(t *testing.T) {
		f := newOutboundFixture(t)
		f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
		worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 1})
		if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), f.sweepSettings()); err != nil {
			t.Fatalf("open a run: %v", err)
		}
		run, err := f.store.ClaimSweep(context.Background(), "sweep-worker", []uuid.UUID{f.blockchainID}, time.Minute)
		if err != nil {
			t.Fatalf("claim the run: %v", err)
		}
		if err := f.store.ReleaseSweepClaim(expired, *run, time.Second, "fee_rate_unavailable", SweepWaited); err != nil {
			t.Fatalf("releasing on an expired context: %v", err)
		}
		if got := f.scalar(t, `SELECT status || '/' || COALESCE(lease_owner, '-') || '/' || attempt_count
			FROM bitcoin_sweep_runs`); got != "queued/-/0" {
			t.Fatalf("the run is %s, want queued/-/0", got)
		}
	})
}

// A deadline or a stop right after the send still records what the node answered: on the cycle's own context the
// attempt stayed `started` over an acceptance. The send itself goes out under the cycle's context.
func TestASendsOutcomeIsRecordedAfterItsCycleIsOver(t *testing.T) {
	cutBySend := func(t *testing.T) (context.Context, func(context.Context, []byte) (SendOutcome, string, error)) {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		return ctx, func(sent context.Context, _ []byte) (SendOutcome, string, error) {
			cancel()
			if sent.Err() == nil {
				t.Error("the send outlives its cycle")
			}
			return SendAccepted, "", nil
		}
	}

	t.Run("a payout", func(t *testing.T) {
		f := newOutboundFixture(t)
		f.fund(t, nonPalindromicTxID, 0, 900_000)
		prepared, err := f.store.PrepareSignedTransaction(context.Background(), f.claim(t).Lease, f.signer, f.request())
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		ctx, send := cutBySend(t)
		if outcome, err := f.store.Broadcast(ctx, prepared, time.Second, send); err != nil || outcome != SendAccepted {
			t.Fatalf("the send whose cycle ended with it = %s, %v, want accepted", outcome, err)
		}
		if got := f.scalar(t, `SELECT withdrawal.status || '/' || attempt.status
			  FROM withdrawals AS withdrawal JOIN outbound_broadcast_attempts AS attempt ON attempt.withdrawal_id = withdrawal.id
			 WHERE withdrawal.id = ?`, f.withdrawalID); got != "broadcast/accepted" {
			t.Fatalf("the payout and its send are %s, want broadcast/accepted", got)
		}
	})

	t.Run("a consolidation", func(t *testing.T) {
		f := newOutboundFixture(t)
		f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
		worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 1})
		if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), f.sweepSettings()); err != nil {
			t.Fatalf("open a run: %v", err)
		}
		run, err := f.store.ClaimSweep(context.Background(), "sweep-worker", []uuid.UUID{f.blockchainID}, time.Minute)
		if err != nil {
			t.Fatalf("claim the run: %v", err)
		}
		prepared, err := f.store.PrepareSweep(context.Background(), *run, f.sweepSigner(t), 10, SweepPolicy{
			MinimumSweepSat: 10_000, CoinLeaseDuration: time.Hour, ProviderID: "bitcoin-core",
		})
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		ctx, send := cutBySend(t)
		if outcome, err := f.store.SendSweep(ctx, prepared, send); err != nil || outcome != SendAccepted {
			t.Fatalf("the send whose cycle ended with it = %s, %v, want accepted", outcome, err)
		}
		if got := f.scalar(t, `SELECT run.status || '/' || attempt.status
			  FROM bitcoin_sweep_runs AS run CROSS JOIN bitcoin_sweep_broadcast_attempts AS attempt`); got !=
			"broadcast/accepted" {
			t.Fatalf("the run and its send are %s, want broadcast/accepted", got)
		}
	})
}
