package tronoutbound

import (
	"context"
	"testing"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/withdrawalreaper"

	"github.com/google/uuid"
)

const heldFor = `SELECT COALESCE(EXTRACT(EPOCH FROM next_attempt_at - clock_timestamp())::bigint, 0)
	FROM withdrawals WHERE id = ?`

// A spent payout stays due for the reaper, and one waiting on the treasury keeps that reason, while the token is held.
func TestAHoldBackLeavesASpentPayoutAndATreasuryWaitAsTheyWere(t *testing.T) {
	f := newAdoptionFixture(t)
	prices := pricedAt(210)
	token, node := f.usdtPayout(t, &prices)
	spent := f.seedPayout(t, token.assetID, "7.5")
	treasuryWait := f.seedPayout(t, token.assetID, "7.5")
	held := f.seedPayout(t, token.assetID, "7.5")
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour'
		WHERE id IN (?, ?, ?)`, token.withdrawalID, treasuryWait, held)
	store, err := NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	execution, err := store.Claim(context.Background(), "hold-test", f.networks(), time.Minute)
	if err != nil || execution.Lease.WithdrawalID != spent {
		t.Fatalf("premise: claimed %v, %v, want the payout to spend", execution, err)
	}
	if err := store.ReleaseClaim(context.Background(), execution.Lease, 0, "signing_failed"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = attempt_count WHERE id = ?`, spent)
	mustExec(t, f.db, `UPDATE withdrawals SET last_error = ?, last_error_at = clock_timestamp() WHERE id = ?`,
		treasuryHeldBackCode, treasuryWait)
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id IN (?, ?, ?)`,
		token.withdrawalID, treasuryWait, held)

	f.runShipped(t, node, 1)
	if got, want := f.text(t, payoutRow, token.withdrawalID), "queued/0/-/"+outbound.FeeAboveLimitCode+"/0"; got != want {
		t.Fatalf("the claimed payout is %s, want %s", got, want)
	}
	if got := f.text(t, payoutRow, held); got != "queued/0/-/"+outbound.FeeAboveLimitCode+"/0" {
		t.Fatalf("the token's other payout is %s, want it held over the fee limit", got)
	}
	if got := f.text(t, payoutRow, treasuryWait); got != "queued/0/-/"+treasuryHeldBackCode+"/0" {
		t.Fatalf("the payout waiting on the treasury is %s, want its reason kept", got)
	}
	if got := f.scalar(t, heldFor, treasuryWait); got > 0 {
		t.Fatalf("the payout waiting on the treasury was pushed %d s, want it left due", got)
	}
	reaper, err := withdrawalreaper.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	if failed, err := reaper.FailExhausted(context.Background(), f.networks(), 50); err != nil || failed != 1 {
		t.Fatalf("the reaper failed %d, %v, want the spent payout it can reach", failed, err)
	}
	if got := f.text(t, payoutRow, spent); got != "failed/1/"+withdrawalreaper.FailureCode+"/"+
		withdrawalreaper.FailureCode+"/0" {
		t.Fatalf("the spent payout is %s, want failed as attempts_exhausted", got)
	}
}

// One wait writes the token's payouts once, held far past a retry, in batches; a payout that fits brings a batch back.
func TestAHeldTokenIsWrittenOnceAWaitAndComesForwardWhenAPayoutFits(t *testing.T) {
	batch := feeLimitBatch
	feeLimitBatch = 2
	t.Cleanup(func() { feeLimitBatch = batch })
	f := newAdoptionFixture(t)
	prices := pricedAt(210)
	token, node := f.usdtPayout(t, &prices)
	var others []uuid.UUID
	for range 5 {
		others = append(others, f.seedPayout(t, token.assetID, "7.5"))
	}
	const due = `SELECT count(*) FROM withdrawals WHERE id IN ? AND next_attempt_at <= clock_timestamp()`
	f.shippedWorker(t, node, func(worker *Worker) {
		f.cycle(t, worker, 1)
		if got := f.scalar(t, heldFor, token.withdrawalID); got > int64(RetryDelay.Seconds()) {
			t.Fatalf("the claimed payout waits %d s, want one retry", got)
		}
		stamps := f.text(t, `SELECT string_agg(updated_at::text, ',' ORDER BY id) FROM withdrawals WHERE id IN ?`,
			others)
		for _, id := range others {
			if got := f.scalar(t, heldFor, id); got < int64(feeLimitHold.Seconds())-60 {
				t.Fatalf("a held payout waits %d s, want the hold of %s", got, feeLimitHold)
			}
		}

		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, token.withdrawalID)
		f.cycle(t, worker, 1)
		if got := f.text(t, `SELECT string_agg(updated_at::text, ',' ORDER BY id) FROM withdrawals WHERE id IN ?`,
			others); got != stamps {
			t.Fatal("a retry rewrote the payouts the token's wait already held")
		}

		prices.EnergyPerUnit = 100
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, token.withdrawalID)
		f.cycle(t, worker, 1)
		if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, token.withdrawalID); got != "broadcast" {
			t.Fatalf("at 100 sun the claimed payout is %s, want broadcast", got)
		}
		if got := f.scalar(t, due, others); got != 2 {
			t.Fatalf("%d held payouts came due when one fit, want a batch of 2", got)
		}
		f.cycle(t, worker, 1)
		if got := f.scalar(t, due+` AND status = 'queued'`, others); got != 3 {
			t.Fatalf("%d held payouts are due after the next one paid, want it gone and 2 more come due", got)
		}
	})
}

// Replicas holding back at once take different rows: a row another transaction holds is skipped, not waited on.
func TestAHoldBackSkipsAPayoutAnotherReplicaIsWriting(t *testing.T) {
	f := newAdoptionFixture(t)
	token, _ := f.usdtPayout(t, nil)
	locked, free := f.seedPayout(t, token.assetID, "7.5"), f.seedPayout(t, token.assetID, "7.5")
	other := f.db.Begin()
	t.Cleanup(func() { other.Rollback() })
	mustExec(t, other, `SELECT id FROM withdrawals WHERE id = ? FOR UPDATE`, locked)
	store, err := NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := store.holdBackOverTheFeeLimit(ctx, Lease{BlockchainID: f.blockchainID, ChainAssetID: token.assetID}); err != nil {
		t.Fatalf("the hold-back beside a locked payout = %v, want it to skip that row", err)
	}
	if got := f.scalar(t, heldFor, free); got < int64(feeLimitHold.Seconds())-60 {
		t.Fatalf("the free payout waits %d s, want it held", got)
	}
	if got := f.scalar(t, heldFor, locked); got > 0 {
		t.Fatalf("the locked payout waits %d s, want it left for the replica writing it", got)
	}
}
