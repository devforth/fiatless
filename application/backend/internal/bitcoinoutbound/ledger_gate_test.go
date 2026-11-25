package bitcoinoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// An operator adjustment: postings never look at holds, so the ledger can fall below them.
func (f *outboundFixture) adjust(t *testing.T, direction, amount string) {
	t.Helper()
	mustExec(t, f.db, `
		WITH audit AS (
		    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		    VALUES (gen_random_uuid(), 'admin_user', 'operator@example.test', 'outbound.balance.adjustment',
		            'project_asset_account', gen_random_uuid()::text, '{"safe":true}'::jsonb, now())
		    RETURNING id)
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount,
			role, source_type, audit_event_id, created_by, effective_at)
		SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, ?, ?::numeric, ?,
		       'adjustment', 'operator_adjustment', audit.id, 'operator@example.test', now()
		  FROM project_asset_accounts AS account, audit
		 WHERE account.blockchain_id = ? AND account.chain_asset_id = ?`,
		direction, amount, amount, f.blockchainID, f.assetID)
}

// status/attempts/failure/last_error/active holds/intents/active coin reservations
func (f *outboundFixture) outcome(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, '-') || '/' ||
		       COALESCE(last_error, '-') || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/' ||
		       (SELECT count(*) FROM bitcoin_utxo_reservations WHERE withdrawal_id = w.id AND status = 'active')
		  FROM withdrawals AS w WHERE id = ?`, f.withdrawalID)
}

// Runs the lane as the role it has in production; the fixture was seeded as the owner.
func (f *outboundFixture) asRuntime(t *testing.T, node Node, fees FeeSource, run func(*Worker)) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatalf("build the runtime store: %v", err)
		}
		worker, err := NewWorker(store, node, fees, f.signer, WorkerConfig{
			Owner: "bitcoin-gate", NetworkIDs: []uuid.UUID{f.blockchainID},
			LeaseDuration: 5 * time.Minute, CoinLeaseDuration: 10 * time.Minute,
			RetryDelay: time.Second, ProviderID: "bitcoin-core",
		})
		if err != nil {
			t.Fatalf("build the worker: %v", err)
		}
		run(worker)
	})
}

func (f *outboundFixture) cycles(t *testing.T, worker *Worker, count int) {
	t.Helper()
	for cycle := 0; cycle < count; cycle++ {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
	}
}

// A precondition, not a delivery: the first attempt fails by name, nothing signed, whatever the coins.
func TestABitcoinPayoutTheLedgerCannotCoverFailsOnItsFirstAttempt(t *testing.T) {
	t.Parallel()
	for name, coinSat := range map[string]int64{"funded treasury": 900_000, "empty treasury": 0} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			if coinSat > 0 {
				f.fund(t, "0x"+nonPalindromicTxID, 0, coinSat)
			}
			// 1 BTC less 0.999: short of the 0.005 payout.
			f.adjust(t, "debit", "0.999")
			node := &stubNode{outcome: SendAccepted}
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
				f.cycles(t, worker, 2)
			})
			if got := f.outcome(t); got != "failed/1/insufficient_balance/insufficient_balance/0/0/0" {
				t.Fatalf("outcome = %s, want failed/1/insufficient_balance/insufficient_balance/0/0/0", got)
			}
			if node.calls != 0 {
				t.Fatalf("sent %d times for a payout the ledger cannot cover", node.calls)
			}
		})
	}
}

// The fee is paid from the same coins: a treasury holding the amount alone cannot fund the payout.
func TestABitcoinPayoutTheTreasuryCannotFundWithItsFeeWaitsUnclaimed(t *testing.T) {
	t.Parallel()
	// One taproot input to a taproot destination at 10 sat/vB: 10 * (12 + 58 + 43) = 1130 sat.
	for name, testCase := range map[string]struct {
		coinSat int64
		want    string
	}{
		"exactly the amount":    {coinSat: 500_000, want: "queued/0/-/treasury_funds_insufficient/0/0/0"},
		"one sat short the fee": {coinSat: 501_129, want: "queued/0/-/treasury_funds_insufficient/0/0/0"},
		"amount and fee":        {coinSat: 501_130, want: "broadcast/1/-/-/2/1/1"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, "0x"+nonPalindromicTxID, 0, testCase.coinSat)
			node := &stubNode{outcome: SendAccepted}
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
				f.cycles(t, worker, 3)
			})
			if got := f.outcome(t); got != testCase.want {
				t.Fatalf("outcome = %s, want %s", got, testCase.want)
			}
		})
	}
}

// Neither a fee read the node cannot answer nor a held-back payout is a delivery.
func TestAFeeEstimateOutageSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	fees := &stubFees{err: errors.New("estimatesmartfee: Insufficient data")}
	f.asRuntime(t, &stubNode{outcome: SendAccepted}, fees, func(worker *Worker) {
		for cycle := 0; cycle < 12; cycle++ {
			err := worker.ProcessNext(context.Background())
			if err == nil || !strings.Contains(err.Error(), "Insufficient data") {
				t.Fatalf("cycle %d = %v, want the node's error", cycle, err)
			}
		}
		if got := f.outcome(t); got != "queued/0/-/-/0/0/0" {
			t.Fatalf("outcome = %s, want queued/0/-/-/0/0/0: nothing may be claimed", got)
		}
		fees.err, fees.rate = nil, 10
		f.cycles(t, worker, 1)
	})
	if got := f.outcome(t); got != "broadcast/1/-/-/2/1/1" {
		t.Fatalf("outcome after the estimate returned = %s, want broadcast/1/-/-/2/1/1", got)
	}
}

// A requeued send can still confirm and Bitcoin never proves it will not: the holds stay, nothing fails.
func TestARequeuedBitcoinPayoutKeepsItsHoldsWhenTheLedgerFallsShort(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("min relay fee not met")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	// 1 BTC less 0.999: the 0.005 and its fee still held are more than the ledger has.
	f.adjust(t, "debit", "0.999")
	f.due(t)

	node := &stubNode{outcome: SendAccepted}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
		f.cycles(t, worker, 1)
	})
	if got := f.outcome(t); got != "queued/1/-/insufficient_balance/2/1/1" {
		t.Fatalf("outcome = %s, want queued/1/-/insufficient_balance/2/1/1", got)
	}
	if node.calls != 0 {
		t.Fatalf("sent %d times for a re-sign the ledger cannot cover", node.calls)
	}
}

func (f *outboundFixture) setFrozen(t *testing.T, frozen bool) {
	t.Helper()
	status, reason := "active", any(nil)
	if frozen {
		status, reason = "frozen", "operator_frozen"
	}
	mustExec(t, f.db, `
		UPDATE project_asset_accounts SET status = ?, status_reason_code = ?,
		       lock_version = lock_version + 1, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND chain_asset_id = ?`, status, reason, f.blockchainID, f.assetID)
}

func (f *outboundFixture) due(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
}

// Freezes a payout's own account inside its claim, as a fence landing just after the claim would.
func freezeOnClaim(t *testing.T, db *gorm.DB) (stop func()) {
	t.Helper()
	mustExec(t, db, `
		CREATE FUNCTION test_freeze_on_claim() RETURNS trigger
		LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
		BEGIN
			UPDATE project_asset_accounts
			   SET status = 'frozen', status_reason_code = 'operator_frozen',
			       lock_version = lock_version + 1, updated_at = clock_timestamp()
			 WHERE chain_asset_id = NEW.chain_asset_id AND status = 'active';
			RETURN NULL;
		END $$`)
	mustExec(t, db, `
		CREATE TRIGGER test_freeze_on_claim AFTER UPDATE ON withdrawals FOR EACH ROW
		WHEN (OLD.status = 'queued' AND NEW.status = 'signing') EXECUTE FUNCTION test_freeze_on_claim()`)
	return func() { mustExec(t, db, `DROP TRIGGER test_freeze_on_claim ON withdrawals`) }
}

// A reorg fence freezes an account and lifts: the payout waits unclaimed through it and pays once it thaws.
func TestABitcoinPayoutWhoseAccountIsFrozenWaitsUnclaimedAndPaysOnceItThaws(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	f.setFrozen(t, true)
	node := &stubNode{outcome: SendAccepted}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
		f.cycles(t, worker, 2)
		if got := f.outcome(t); got != "queued/0/-/-/0/0/0" {
			t.Fatalf("while frozen = %s, want queued/0/-/-/0/0/0", got)
		}
		f.setFrozen(t, false)
		f.cycles(t, worker, 1)
	})
	if got := f.outcome(t); got != "broadcast/1/-/-/2/1/1" {
		t.Fatalf("once thawed = %s, want broadcast/1/-/-/2/1/1", got)
	}
}

// A freeze after the claim is back-pressure: the claim goes back refunded, and the next one waits for the thaw.
func TestABitcoinPayoutFrozenAfterItsClaimIsDeferredAndWaits(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	stop := freezeOnClaim(t, f.db)
	node := &stubNode{outcome: SendAccepted}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
		// The deferral reports the freeze; the row is what must say it waits.
		_ = worker.ProcessNext(context.Background())
		stop()
		for _, when := range []string{"deferred", "while frozen"} {
			if got := f.outcome(t); got != "queued/0/-/project_account_frozen/0/0/0" {
				t.Fatalf("%s = %s, want queued/0/-/project_account_frozen/0/0/0", when, got)
			}
			f.due(t)
			f.cycles(t, worker, 1)
		}
		f.setFrozen(t, false)
		f.due(t)
		f.cycles(t, worker, 1)
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("once thawed = %s, want broadcast/1", got)
	}
	if node.calls != 1 {
		t.Fatalf("sent %d times, want once, after the thaw", node.calls)
	}
}

// A scanner fallen behind between the claim's gate and the reservation guard is back-pressure: refunded, paid later.
func TestABitcoinPayoutTheReservationGuardRefusesAfterItsClaimSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	stop := testutil.FallBehindAtReservation(t, f.db)
	node := &stubNode{outcome: SendAccepted}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			// The deferral reports the refusal; the row is what must say it waits.
			_ = worker.ProcessNext(context.Background())
			if got := f.outcome(t); got != "queued/0/-/canonical_checkpoint_unavailable/0/0/0" {
				t.Fatalf("cycle %d = %s, want queued/0/-/canonical_checkpoint_unavailable/0/0/0", cycle, got)
			}
			f.due(t)
		}
		stop()
		f.cycles(t, worker, 1)
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("once the guard admits it = %s, want broadcast/1", got)
	}
	if node.calls != 1 {
		t.Fatalf("sent %d times, want once", node.calls)
	}
}

// The overview's payable prices coins as this gate does, at the configured ceiling rate.
func TestThePayoutCeilingPricesCoinsAsTheGateDoes(t *testing.T) {
	t.Parallel()
	networkID := uuid.New()
	ceilings := (&Worker{
		config:      WorkerConfig{NetworkIDs: []uuid.UUID{networkID}},
		fees:        &PolicyFeeSource{policy: bitcoinutxo.FeeRatePolicy{MaximumSatPerVByte: 500}},
		inputVBytes: 68, changeVBytes: 31, changeDust: 294,
	}).PayoutCeilings()
	ceiling, ok := ceilings[networkID]
	if !ok || len(ceilings) != 1 || ceiling.SatPerVByte != 500 || ceiling.InputVBytes != 68 ||
		ceiling.FixedVBytes != fixedVBytes || ceiling.MaxInputs != maxSelectedInputs || fixedVBytes <= 0 ||
		ceiling.ChangeVBytes != 31 || ceiling.ChangeDust != 294 {
		t.Fatalf("ceilings = %+v, want the ceiling rate and the gate's own sizes", ceilings)
	}
	if (*Worker)(nil).PayoutCeilings() != nil {
		t.Fatal("a network without the lane has a ceiling")
	}
}
