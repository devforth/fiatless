package bitcoinoutbound

import (
	"context"
	"testing"
)

func TestAWithdrawalWaitingForCoinsKeepsItsAttempts(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	// Deliberately unfunded: every treasury coin momentarily reserved elsewhere.
	ceiling := f.scalar(t, `SELECT max_attempts::text FROM withdrawals WHERE id = ?`,
		f.withdrawalID)
	if ceiling == "" || ceiling == "0" {
		t.Fatalf("withdrawal has max_attempts %q; the test proves nothing", ceiling)
	}

	worker := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	for round := 1; round <= 3; round++ {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("round %d: a payout waiting for coins failed the cycle: %v", round, err)
		}
	}

	if got := f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued/0/"+string(CodeTreasuryFundsInsufficient) {
		t.Fatalf("waiting for coins = %s of %s attempts, want queued/0/%s: a solvent treasury "+
			"with its coins briefly reserved retires the payout as failed/attempts_exhausted",
			got, ceiling, CodeTreasuryFundsInsufficient)
	}
}
