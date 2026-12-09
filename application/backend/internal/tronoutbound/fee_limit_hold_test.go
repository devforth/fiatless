package tronoutbound

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/google/uuid"
)

const heldFor = `SELECT COALESCE(EXTRACT(EPOCH FROM next_attempt_at - clock_timestamp())::bigint, 0)
	FROM withdrawals WHERE id = ?`

// The token's hold as its payout's id and whether it runs past a retry, or "-" when the token has none.
func (f adoptionFixture) tokenHold(t *testing.T, assetID uuid.UUID) string {
	t.Helper()
	return f.text(t, `SELECT COALESCE((SELECT withdrawal_id::text || '/' ||
		(held_until > clock_timestamp() + interval '1 minute')::text
		  FROM outbound_fee_limit_holds WHERE chain_asset_id = ?), '-')`, assetID)
}

// A spent payout stays due for the reaper, and one waiting on the treasury keeps that reason, while the token is held.
func TestAHoldBackLeavesASpentPayoutAndATreasuryWaitAsTheyWere(t *testing.T) {
	t.Parallel()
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
	if got, want := f.tokenHold(t, token.assetID), token.withdrawalID.String()+"/true"; got != want {
		t.Fatalf("the token's hold is %s, want %s", got, want)
	}
	if got := f.text(t, payoutRow, held); got != "queued/0/-/-/0" {
		t.Fatalf("the token's other payout is %s, want it left unwritten under the token's hold", got)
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
	// The reaper keeps why the last attempt ended.
	if got := f.text(t, payoutRow, spent); got != "failed/1/"+withdrawalreaper.FailureCode+"/signing_failed/0" {
		t.Fatalf("the spent payout is %s, want failed as attempts_exhausted", got)
	}
}

// R27-SCALE-HOLDBACK: a wait writes one row for the token, never its payouts, so above a million of them every cycle
// no longer spends its budget writing them. The token's other payouts are left unclaimed while the held one alone asks
// the price; payouts of other assets go out meanwhile; once one fits, the hold ends and they are claimed again.
func TestAHeldTokenIsOneRowAndItsPayoutsComeBackWhenOneFits(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	prices := pricedAt(210)
	token, node := f.usdtPayout(t, &prices)
	var others []uuid.UUID
	for range 5 {
		others = append(others, f.seedPayout(t, token.assetID, "7.5"))
	}
	younger := f.seedPayout(t, f.assetID, "0.5")
	const rows = `SELECT string_agg(updated_at::text || '/' || COALESCE(next_attempt_at::text, '-') || '/' ||
		COALESCE(last_error, '-'), ',' ORDER BY id) FROM withdrawals WHERE id IN ?`
	untouched := f.text(t, rows, others)
	f.shippedWorker(t, node, func(worker *Worker) {
		f.cycle(t, worker, 1)
		if got, want := f.tokenHold(t, token.assetID), token.withdrawalID.String()+"/true"; got != want {
			t.Fatalf("the token's hold is %s, want %s", got, want)
		}
		if got := f.scalar(t, heldFor, token.withdrawalID); got > int64(RetryDelay.Seconds()) {
			t.Fatalf("the claimed payout waits %d s, want one retry", got)
		}
		f.cycle(t, worker, 1)
		if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
			younger); got != "broadcast/1" {
			t.Fatalf("the TRX payout behind the held token is %s, want broadcast/1", got)
		}
		reads := len(node.reads)
		f.cycle(t, worker, 1)
		if extra := len(node.reads) - reads; extra != 0 {
			t.Fatalf("a cycle with only the held token's payouts due read the treasury %d times, want none", extra)
		}

		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, token.withdrawalID)
		f.cycle(t, worker, 1)
		if got := f.text(t, rows, others); got != untouched {
			t.Fatalf("the held token's payouts were written:\n%s\nwant\n%s", got, untouched)
		}
		if got := f.scalar(t, `SELECT count(*) FROM withdrawals WHERE id IN ? AND status <> 'queued'`, others); got != 0 {
			t.Fatalf("%d of the held token's other payouts were claimed", got)
		}

		prices.EnergyPerUnit = 100
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, token.withdrawalID)
		f.cycle(t, worker, 1)
		if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, token.withdrawalID); got != "broadcast" {
			t.Fatalf("at 100 sun the claimed payout is %s, want broadcast", got)
		}
		if got := f.tokenHold(t, token.assetID); got != "-" {
			t.Fatalf("the token is still held (%s) after a payout of it fit", got)
		}
		f.cycle(t, worker, 1)
		if got := f.scalar(t, `SELECT count(*) FROM withdrawals WHERE id IN ? AND status = 'broadcast'`, others); got != 1 {
			t.Fatalf("%d of the token's other payouts went out on the cycle after the hold ended, want one", got)
		}
	})
}

// Replicas holding the token at once write its one row, and no payout: one another replica has locked delays none.
func TestReplicasHoldingATokenAtOnceWriteOneRowAndNoPayout(t *testing.T) {
	f := newAdoptionFixture(t)
	token, _ := f.usdtPayout(t, nil)
	locked := f.seedPayout(t, token.assetID, "7.5")
	other := f.db.Begin()
	t.Cleanup(func() { other.Rollback() })
	mustExec(t, other, `SELECT id FROM withdrawals WHERE id = ?`+` FOR UPDATE`, locked)
	store, err := NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for replica, payout := range []uuid.UUID{token.withdrawalID, locked} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[replica] = store.holdBackOverTheFeeLimit(ctx, Lease{
				WithdrawalID: payout, BlockchainID: f.blockchainID, ChainAssetID: token.assetID,
			})
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("two replicas holding the token = %v, want both to write its row", errs)
	}
	if got := f.scalar(t, `SELECT count(*) FROM outbound_fee_limit_holds WHERE chain_asset_id = ?`, token.assetID); got != 1 {
		t.Fatalf("the token has %d hold rows, want one", got)
	}
	if got := f.scalar(t, heldFor, locked); got > 0 {
		t.Fatalf("the locked payout waits %d s, want it left as it was", got)
	}
}
