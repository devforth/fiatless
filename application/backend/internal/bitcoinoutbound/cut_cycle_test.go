package bitcoinoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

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
// waited out its whole lease.
func TestACycleCutByItsDeadlineStillReleasesItsClaim(t *testing.T) {
	t.Run("a payout", func(t *testing.T) {
		f := newOutboundFixture(t)
		f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
		f.cutAtTheCoinLock(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}).ProcessNext(ctx)
		if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "release the claim") {
			t.Fatalf("the cut cycle = %v, want its deadline and a released claim", err)
		}
		if got := f.scalar(t, `SELECT status || '/' || COALESCE(lease_owner, '-') || '/' || COALESCE(last_error, '-')
			FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "queued/-/signing_failed" {
			t.Fatalf("the payout is %s, want queued/-/signing_failed", got)
		}
	})

	t.Run("a consolidation", func(t *testing.T) {
		f := newOutboundFixture(t)
		f.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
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
			FROM bitcoin_sweep_runs`); got != "queued/-/1" {
			t.Fatalf("the run is %s, want queued/-/1", got)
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
		f.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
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
