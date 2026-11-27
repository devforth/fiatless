package evmsweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// A prepare must re-prove plan freshness before signing, as BroadcastInitial does before sending.

// Short enough to outwait, long enough for the steps before it on a loaded host.
const expiringQuoteMaxAge = 3 * MinimumProviderQuoteMaxAge

// quoteExpiringPolicies sets a short quote window on the network's policies, so a test can outwait it.
func quoteExpiringPolicies(t *testing.T, set PolicySet, namespace, reference string) PolicySet {
	t.Helper()
	var entries []AssetPolicy
	for _, key := range set.AssetKeys(namespace, reference) {
		entry, _ := set.Lookup(namespace, reference, key)
		entry.ProviderQuoteMaxAge = expiringQuoteMaxAge
		entries = append(entries, entry)
	}
	rebuilt, err := NewPolicySet(entries)
	if err != nil {
		t.Fatalf("rebuild the policy set with an expiring quote: %v", err)
	}
	return rebuilt
}

func outwaitTheQuote() { time.Sleep(expiringQuoteMaxAge + 500*time.Millisecond) }

func TestAnXRPLPlanIsNotSignedAfterItsQuoteExpired(t *testing.T) {
	f := newXRPLSweepFixtureWithPolicies(t, quoteExpiringPolicies(t, xrplSweepPolicies(t), XRPLProfile.Namespace, xrplSweepFixtureReference))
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
		t, models.AssetStandardNative, true, quoteExpiringPolicies(t, solanaSweepPolicies(t), SolanaProfile.Namespace, solanaSweepFixtureReference),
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
