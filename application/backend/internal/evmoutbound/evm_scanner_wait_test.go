package evmoutbound_test

// The EVM payout lane waits out the scanner's back-pressure inside its tick, at most min(a third of the retry delay,
// 5 s). Each retry rechecks the gate it waits on, so nothing signs or sends on evidence above the reference;
// back-pressure that outlasts the wait is named, never failed.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum"
	"github.com/google/uuid"
)

// The payout lane estimates with EstimateGas, which the drain world fires no hook for: this one runs once, there.
type estimateHookNode struct {
	*drainWorld
	once sync.Once
	hook func()
}

func (n *estimateHookNode) EstimateGas(ctx context.Context, call ethereum.CallMsg) (uint64, error) {
	n.once.Do(n.hook)
	return n.drainWorld.EstimateGas(ctx, call)
}

// The payout's reservation guard refuses: the scanner falls past the count between the estimate and the preparation.
// It stays there for the whole wait ("persistent": deferred with the attempt refunded, nothing durable or sent, named),
// or catches up 1.5 s later ("healed": sent once, on the first attempt). A retry delay of an hour still waits 5 s.
func TestThePayoutGuardWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		heal  time.Duration
		retry time.Duration
	}{
		{"persistent", 0, 3 * time.Second},
		{"healed", 1500 * time.Millisecond, bscPayoutRetry},
		{"capped", 0, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runPayoutGuardWait(t, tc.heal, tc.retry)
		})
	}
}

func (f *drainFixture) payoutWorkerOver(t *testing.T, node evmoutbound.NodeRPC, retry time.Duration) *evmoutbound.Worker {
	t.Helper()
	store, err := evmoutbound.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := evmoutbound.NewWorkerWithConfig(store, evmoutbound.WorkerConfig{
		Owner: "scanner-wait-payouts", LeaseDuration: 2 * time.Minute, ObservationTimeout: 30 * time.Second,
		BroadcastTimeout: 30 * time.Second, RetryDelay: retry, ReorgDepth: 64,
	}, map[uuid.UUID]evmoutbound.Network{f.asset.BlockchainID: {
		Provider: "drain-rpc", Node: node, Signer: sweepFixtureTreasurySigner(t), Policy: testSweepFeePolicy(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

// Catches the checkpoint up heal after it first reads as far behind as the count; never when heal is 0.
func (f *drainFixture) healAfterFallingBehind(heal time.Duration) chan error {
	healed := make(chan error, 1)
	if heal == 0 {
		healed <- nil
		return healed
	}
	go func() {
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			var lag *int64
			if err := f.db.Raw(`SELECT scanner_lag FROM chain_sync_checkpoints WHERE id = ?`,
				f.checkpointID).Scan(&lag).Error; err != nil {
				healed <- err
				return
			}
			if lag != nil && *lag >= testutil.DrainRequired {
				time.Sleep(heal)
				healed <- f.db.Exec(`
					UPDATE chain_sync_checkpoints SET scanner_lag = 0, observed_position = next_position - 1
					 WHERE id = ?`, f.checkpointID).Error
				return
			}
		}
		healed <- fmt.Errorf("the scanner never fell behind")
	}()
	return healed
}

const fallBehindSQL = `
	UPDATE chain_sync_checkpoints SET scanner_lag = ?, observed_position = next_position - 1 + ? WHERE id = ?`

func runPayoutGuardWait(t *testing.T, heal, retry time.Duration) {
	budget := min(retry/3, evmoutbound.MaxScannerWait)
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	node := &estimateHookNode{drainWorld: f.world}
	worker := f.payoutWorkerOver(t, node, retry)
	payout := f.queuePayout(t, "0.05")
	fired := make(chan error, 1)
	node.hook = func() {
		fired <- f.db.Exec(fallBehindSQL, testutil.DrainRequired, testutil.DrainRequired, f.checkpointID).Error
	}
	healed := f.healAfterFallingBehind(heal)
	logs := testutil.CaptureNetworkLog(t, f.asset.BlockchainID)
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := worker.ProcessNext(ctx)
	cancel()
	took := time.Since(began)
	select {
	case hookErr := <-fired:
		if hookErr != nil {
			t.Fatal(hookErr)
		}
	default:
		t.Fatalf("premise: the payout never reached its estimate (err %v):\n%s", err, f.payoutReport(t, payout.ID))
	}
	if healErr := <-healed; healErr != nil {
		t.Fatal(healErr)
	}
	leftovers := f.scalar(t, `SELECT (SELECT count(*) FROM evm_nonce_allocations WHERE withdrawal_id = ?)
		+ (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ? AND status = 'active')
		+ (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = ?)`, payout.ID, payout.ID, payout.ID)
	sent := f.scalar(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND broadcast_at IS NOT NULL`, payout.ID)
	spent := f.scalar(t, `SELECT attempt_count FROM withdrawals WHERE id = ?`, payout.ID)
	report := fmt.Sprintf("ProcessNext returned %v after %s; sent %d; attempts %d; durable rows %d; node sends %d\n%s"+
		"\nlog:\n%s", err, took.Round(time.Millisecond), sent, spent, leftovers, len(f.world.Sent()),
		f.payoutReport(t, payout.ID), logs.String())
	if err != nil {
		t.Fatalf("the payout tick failed:\n%s", report)
	}
	if heal == 0 {
		gaveUp := `msg="an EVM payout gave up waiting for the scanner this tick" network_id=` +
			f.asset.BlockchainID.String() + ` gate=scanner_lag required=12 scanner_lag=12 step=reservation`
		if sent != 0 || spent != 0 || leftovers != 0 || len(f.world.Sent()) != 0 ||
			!strings.Contains(f.payoutReport(t, payout.ID), "canonical_checkpoint_unavailable") ||
			!strings.Contains(logs.String(), gaveUp) {
			t.Fatalf("a payout the guard refused throughout was not deferred clean, refunded and named:\n%s", report)
		}
		if took < budget-300*time.Millisecond || took > budget+3*time.Second {
			t.Fatalf("the tick waited %s, want its %s budget:\n%s", took, budget, report)
		}
		return
	}
	if sent != 1 || spent != 1 || len(f.world.Sent()) != 1 || took > budget {
		t.Fatalf("a payout whose guard healed was not sent once in the same tick, on one attempt:\n%s", report)
	}
}

// The send gate refuses before the node is called: the scanner falls past the count after the payout was signed.
// The same bytes wait under the same lease; healed, they go out once on the first attempt, and persistent, the send is
// deferred unsent, as before, and named.
func TestThePayoutSendGateWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		heal, retry time.Duration
	}{
		{"persistent", 0, 3 * time.Second},
		{"healed", 1500 * time.Millisecond, bscPayoutRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runPayoutSendGateWait(t, tc.heal, tc.retry)
		})
	}
}

func runPayoutSendGateWait(t *testing.T, heal, retry time.Duration) {
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	worker := f.payoutWorkerOver(t, f.world, retry)
	budget := min(retry/3, evmoutbound.MaxScannerWait)
	payout := f.queuePayout(t, "0.05")
	// Inside the signing transaction, after the reservation guard passed: it commits with the signed bytes.
	testutil.MustExec(t, f.db, fmt.Sprintf(`
		CREATE FUNCTION public.fall_behind_after_signing() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
		SET search_path = public AS $$
		BEGIN
			UPDATE chain_sync_checkpoints SET scanner_lag = %[1]d, observed_position = next_position - 1 + %[1]d
			 WHERE id = '%[2]s';
			RETURN NEW;
		END $$`, testutil.DrainRequired, f.checkpointID))
	testutil.MustExec(t, f.db, `CREATE TRIGGER fall_behind_after_signing AFTER INSERT ON outbound_broadcast_attempts
		FOR EACH ROW WHEN (NEW.reconciliation_case_id IS NULL) EXECUTE FUNCTION public.fall_behind_after_signing()`)
	healed := f.healAfterFallingBehind(heal)
	logs := testutil.CaptureNetworkLog(t, f.asset.BlockchainID)
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := worker.ProcessNext(ctx)
	cancel()
	took := time.Since(began)
	testutil.MustExec(t, f.db, `DROP TRIGGER fall_behind_after_signing ON outbound_broadcast_attempts`)
	if healErr := <-healed; healErr != nil {
		t.Fatal(healErr)
	}
	sent := f.scalar(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND broadcast_at IS NOT NULL`, payout.ID)
	spent := f.scalar(t, `SELECT attempt_count FROM withdrawals WHERE id = ?`, payout.ID)
	deferred := f.scalar(t, `SELECT count(*) FROM outbound_broadcast_attempts
		WHERE withdrawal_id = ? AND status = 'rejected' AND safe_error_code = 'canonical_send_deferred'`, payout.ID)
	report := fmt.Sprintf("ProcessNext returned %v after %s; sent %d; attempts %d; deferred sends %d; node sends %d\n%s"+
		"\nlog:\n%s", err, took.Round(time.Millisecond), sent, spent, deferred, len(f.world.Sent()),
		f.payoutReport(t, payout.ID), logs.String())
	if err != nil {
		t.Fatalf("the payout tick failed:\n%s", report)
	}
	if heal == 0 {
		gaveUp := `msg="an EVM payout gave up waiting for the scanner this tick" network_id=` +
			f.asset.BlockchainID.String() + ` gate=scanner_lag required=12 scanner_lag=12 step=send`
		if sent != 0 || len(f.world.Sent()) != 0 || deferred != 1 || !strings.Contains(logs.String(), gaveUp) ||
			took < budget-300*time.Millisecond || took > budget+3*time.Second {
			t.Fatalf("a send the gate refused throughout was not deferred unsent and named:\n%s", report)
		}
		return
	}
	if sent != 1 || spent != 1 || deferred != 0 || len(f.world.Sent()) != 1 || took > budget {
		t.Fatalf("a send whose gate healed did not go out once in the same tick, on one attempt:\n%s", report)
	}
}
