package evmsweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// The signing boundary of every account-model lane must run the proof the
// broadcast boundary runs. BroadcastInitial re-proves the plan's freshness
// before sending and durably rejects what fails; a prepare that signed first
// left signed bytes and a reconciliation case behind for a transaction no lane
// on these families resolves (there is no reconciliation loop off EVM, and only
// Tron can prove an expiry). The Tron token leg found it on Nile; these pin the
// same boundary on the other two families with the cheapest staleness there
// is: a fee quote older than the policy allows.

// quoteExpiringPolicies rebuilds a policy set with the shortest quote window
// the policy accepts, so a test can outwait it in a second instead of a minute.
func quoteExpiringPolicies(t *testing.T, set PolicySet) PolicySet {
	t.Helper()
	entries := make([]AssetPolicy, 0, len(set.entries))
	for _, entry := range set.entries {
		entry.ProviderQuoteMaxAge = MinimumProviderQuoteMaxAge
		entries = append(entries, entry)
	}
	rebuilt, err := NewPolicySet(entries)
	if err != nil {
		t.Fatalf("rebuild the policy set with an expiring quote: %v", err)
	}
	return rebuilt
}

func outwaitTheQuote() { time.Sleep(MinimumProviderQuoteMaxAge + 500*time.Millisecond) }

func TestAnXRPLPlanIsNotSignedAfterItsQuoteExpired(t *testing.T) {
	f := newXRPLSweepFixtureWithPolicies(t, quoteExpiringPolicies(t, xrplSweepPolicies(t)))
	ctx := context.Background()
	f.enrol(t)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	outwaitTheQuote()
	lease, err := f.executions.ClaimPreparation(
		ctx, xrplSweepFixtureOwner, 2*time.Minute, []uuid.UUID{f.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the XRPL leg: lease=%v err=%v", lease, err)
	}
	_, err = f.executions.PrepareXRPLSignedAttempt(ctx, *lease, f.planning)
	if !errors.Is(err, ErrExecutionConflict) {
		t.Fatalf("PrepareXRPLSignedAttempt() on an expired quote = %v, want ErrExecutionConflict", err)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE evm_sweep_leg_execution_id = ?`, lease.ExecutionID); got != 0 {
		t.Fatal("an XRPL leg was signed against an expired quote")
	}
}

func TestASolanaPlanIsNotSignedAfterItsQuoteExpired(t *testing.T) {
	f := newSolanaSweepFixtureWithPolicies(
		t, models.AssetStandardNative, true, quoteExpiringPolicies(t, solanaSweepPolicies(t)),
	)
	ctx := context.Background()
	f.sweepToReservation(t)
	outwaitTheQuote()
	lease, err := f.executions.ClaimPreparation(
		ctx, solanaSweepFixtureOwner, 2*time.Minute, []uuid.UUID{f.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the Solana leg: lease=%v err=%v", lease, err)
	}
	_, err = f.executions.PrepareSolanaSignedAttempt(ctx, *lease, f.worker.planning)
	if !errors.Is(err, ErrExecutionConflict) {
		t.Fatalf("PrepareSolanaSignedAttempt() on an expired quote = %v, want ErrExecutionConflict", err)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE evm_sweep_leg_execution_id = ?`, lease.ExecutionID); got != 0 {
		t.Fatal("a Solana leg was signed against an expired quote")
	}
}
