package repositories_test

// The EVM lanes wait out the scanner's back-pressure inside their tick, at most min(half a tick, 5 s) for a sweep and
// min(a third of the retry delay, 5 s) for a payout. Each retry rechecks the gate it waits on, so nothing reserves,
// signs or sends on evidence above the reference; back-pressure that outlasts the wait is named, never failed.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"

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

// The highest block any balance observation of the item was read at, and the scanner's reference now.
func (f *drainFixture) evidenceAndReference(t *testing.T, walletID, assetID uuid.UUID) (evidence, reference int64) {
	t.Helper()
	evidence = f.scalar(t, `
		SELECT COALESCE(max(position), -1) FROM (
		    SELECT observation.block_position AS position
		      FROM evm_sweep_balance_observations AS observation
		      JOIN evm_sweep_items AS item ON item.id = observation.evm_sweep_item_id
		     WHERE item.deposit_wallet_id = ? AND item.chain_asset_id = ?
		    UNION ALL
		    SELECT observation.block_position
		      FROM evm_sweep_erc20_balance_observations AS observation
		      JOIN evm_sweep_items AS item ON item.id = observation.evm_sweep_item_id
		     WHERE item.deposit_wallet_id = ? AND item.chain_asset_id = ?) AS above`,
		walletID, assetID, walletID, assetID)
	reference = f.scalar(t, `SELECT next_position - ? FROM chain_sync_checkpoints WHERE id = ?`,
		drainRequired, f.checkpointID)
	return evidence, reference
}

// The block the active reservation's plan observed, or -1.
func (f *drainFixture) reservedAt(t *testing.T, walletID, assetID uuid.UUID) int64 {
	t.Helper()
	return f.scalar(t, `
		SELECT COALESCE(max(position), -1) FROM (
		    SELECT observation.block_position AS position
		      FROM evm_sweep_fee_reservations AS reservation
		      JOIN evm_sweep_items AS item ON item.id = reservation.evm_sweep_item_id
		      JOIN evm_sweep_native_plans AS plan ON plan.id = reservation.native_plan_id
		      JOIN evm_sweep_balance_observations AS observation ON observation.id = plan.balance_observation_id
		     WHERE item.deposit_wallet_id = ? AND item.chain_asset_id = ? AND reservation.status = 'active'
		    UNION ALL
		    SELECT observation.block_position
		      FROM evm_sweep_fee_reservations AS reservation
		      JOIN evm_sweep_items AS item ON item.id = reservation.evm_sweep_item_id
		      JOIN evm_sweep_erc20_plans AS plan ON plan.id = reservation.erc20_plan_id
		      JOIN evm_sweep_erc20_balance_observations AS observation
		        ON observation.id = plan.erc20_balance_observation_id
		     WHERE item.deposit_wallet_id = ? AND item.chain_asset_id = ? AND reservation.status = 'active') AS held`,
		walletID, assetID, walletID, assetID)
}

// A rewind inside the count lands between a wallet's observation and its plan. It stays ("persistent": the tick waits
// its whole budget, reserves nothing and is named, not failed) or the scanner passes the old tip again 1.5 s later
// ("healed": the same tick reserves, on evidence at or below the reference). A 15-minute poll still waits only 5 s.
func TestTheReserveWaitUnderARewind(t *testing.T) {
	for _, tc := range []struct {
		name     string
		standard string
		heal     time.Duration
		poll     time.Duration
	}{
		{"persistent/native", "native", 0, 6 * time.Second},
		{"persistent/token", "token", 0, 6 * time.Second},
		{"healed/native", "native", 1500 * time.Millisecond, bscSweepPoll},
		{"healed/token", "token", 1500 * time.Millisecond, bscSweepPoll},
		{"capped", "native", 0, 15 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) { runReserveWaitUnderARewind(t, tc.standard, tc.heal, tc.poll) })
	}
}

func runReserveWaitUnderARewind(t *testing.T, standard string, heal, poll time.Duration) {
	_, tick := tasks.Pace(poll)
	budget := min(tick/2, evmoutbound.MaxScannerWait)
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	f.planAll(t)
	sweeps := newSweepWorkerWithConfig(t, f.db, f.asset, f.world, &drainResolver{t: t, db: f.db},
		evmsweep.SweepTaskConfig{
			Owner: "rewind-wait-lane", LeaseDuration: 2 * time.Minute, PlanningPageSize: 100, PollInterval: poll,
		}.WorkerConfig())
	wallet, asset := f.nativeWallet, f.asset.NativeAssetID
	if standard == "token" {
		wallet, asset = f.tokenWallet, f.asset.TokenAssetID
	}
	tip := f.tip(t)
	fired, rewound := false, error(nil)
	healed := make(chan error, 1)
	f.world.OnNext(drainGasEstimate+" from "+strings.ToLower(*wallet.Address), func() {
		fired, rewound = true, f.tipAt(tip-3, 3)
		if heal > 0 {
			go func() { time.Sleep(heal); healed <- f.tipAt(tip, 0) }()
		}
	})
	logs := captureSweepLaneLog(t)
	var err error
	var took time.Duration
	for tick := 0; tick < 8 && !fired; tick++ {
		began := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = sweeps.ReserveNext(ctx)
		cancel()
		took = time.Since(began)
		if err != nil {
			t.Fatalf("tick %d: %v", tick, err)
		}
	}
	if !fired || rewound != nil {
		t.Fatalf("premise: the rewind did not land between the observation and the plan (fired %t): %v", fired, rewound)
	}
	if heal > 0 {
		if healErr := <-healed; healErr != nil {
			t.Fatal(healErr)
		}
	}
	evidence, reference := f.evidenceAndReference(t, wallet.ID, asset)
	reservedAt := f.reservedAt(t, wallet.ID, asset)
	status := f.itemStatus(t, wallet.ID, asset)
	report := fmt.Sprintf("tick took %s; item %s; evidence max %d, reference %d (tip %d), reserved plan observed %d\n%s"+
		"\nlog:\n%s", took.Round(time.Millisecond), status, evidence, reference, f.tip(t), reservedAt, f.sweepReport(t),
		logs.String())
	if charged := f.scalar(t, drainChargedItems, f.asset.BlockchainID); charged != 0 {
		t.Fatalf("%d items charged for the rewind:\n%s", charged, report)
	}
	if heal == 0 {
		gaveUp := `msg="an EVM sweep gave up waiting for the scanner this tick" network_id=` +
			f.asset.BlockchainID.String() + ` gate=none required=12 scanner_lag=3`
		if status != "queued" || reservedAt >= 0 || evidence <= reference || !strings.Contains(logs.String(), gaveUp) {
			t.Fatalf("not left queued and named while the evidence sat above the reference:\n%s", report)
		}
		if took < budget-300*time.Millisecond || took > budget+3*time.Second {
			t.Fatalf("the tick waited %s, want its %s budget:\n%s", took, budget, report)
		}
		return
	}
	if status != "reserved" || reservedAt > reference || evidence > reference || took > budget {
		t.Fatalf("not reserved in the same tick on evidence at or below the reference:\n%s", report)
	}
}

// The payout's reservation guard refuses: the scanner falls past the count between the estimate and the preparation.
// It stays there for the whole wait ("persistent": deferred with the attempt refunded, nothing durable or sent, named),
// or catches up 1.5 s later ("healed": sent once, on the first attempt). A retry delay of an hour still waits 5 s.
func TestThePayoutGuardWait(t *testing.T) {
	for _, tc := range []struct {
		name  string
		heal  time.Duration
		retry time.Duration
	}{
		{"persistent", 0, 3 * time.Second},
		{"healed", 1500 * time.Millisecond, bscPayoutRetry},
		{"capped", 0, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) { runPayoutGuardWait(t, tc.heal, tc.retry) })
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
			if lag != nil && *lag >= drainRequired {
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
		fired <- f.db.Exec(fallBehindSQL, drainRequired, drainRequired, f.checkpointID).Error
	}
	healed := f.healAfterFallingBehind(heal)
	logs := captureSweepLaneLog(t)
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
	for _, tc := range []struct {
		name        string
		heal, retry time.Duration
	}{
		{"persistent", 0, 3 * time.Second},
		{"healed", 1500 * time.Millisecond, bscPayoutRetry},
	} {
		t.Run(tc.name, func(t *testing.T) { runPayoutSendGateWait(t, tc.heal, tc.retry) })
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
		END $$`, drainRequired, f.checkpointID))
	testutil.MustExec(t, f.db, `CREATE TRIGGER fall_behind_after_signing AFTER INSERT ON outbound_broadcast_attempts
		FOR EACH ROW WHEN (NEW.reconciliation_case_id IS NULL) EXECUTE FUNCTION public.fall_behind_after_signing()`)
	healed := f.healAfterFallingBehind(heal)
	logs := captureSweepLaneLog(t)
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
