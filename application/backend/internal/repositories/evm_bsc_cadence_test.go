package repositories_test

// Production BSC: a block every 450 ms and a 12-block count. Every recurring task is a gocron fixed-rate job started at
// boot, so a live scanner polling every 10 s drains on the lanes' own 10 s grid. Its idle leaves about 15 blocks, so
// each drain's first commits store scanner_lag past the count for about a second, and the lanes read the node before
// their locked checks, which then land in exactly that second, tick after tick (nile2, 2026-10-14). These run the
// lanes at their production poll against a scanner draining at that cadence.

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

const (
	bscBlock       = 450 * time.Millisecond
	bscScanPoll    = 10 * time.Second        // the schedule's poll, which BSC ran before it had its own
	bscIdle        = 6500 * time.Millisecond // a drain at the head ends about 3.5 s into its 10 s cycle
	bscFirstCommit = 300 * time.Millisecond  // heads, then the first block's reads, before the first commit
	bscCommit      = 125 * time.Millisecond  // about 8 blocks/s, as measured at BSC_RPS=25
	bscNodeCall    = 120 * time.Millisecond  // one public-node round trip
	bscSweepPoll   = 30 * time.Second        // the EVM sweep lane's poll: the reserve lane ticks every 10 s
	bscPayoutPoll  = 30 * time.Second        // the EVM payout lane's poll: the broadcast lane ticks every 10 s
	bscPayoutRetry = 15 * time.Second        // evmOutboundRetryDelay
)

// A lane's wait, named with the gate that held it: the stored lag past BSC's count.
var waitedOnTheLag = regexp.MustCompile(`waits for the scanner inside its tick" network_id=\S+ gate=scanner_lag ` +
	`required=12 scanner_lag=(1[2-9]|[2-9][0-9])`)

// The node as a lane reaches it: every balance read costs a round trip.
type bscSlowNode struct{ *drainWorld }

func (n bscSlowNode) ChainID(ctx context.Context) (*big.Int, error) {
	time.Sleep(bscNodeCall)
	return n.drainWorld.ChainID(ctx)
}

func (n bscSlowNode) BalanceAtCanonicalHash(ctx context.Context, account common.Address, hash common.Hash) (*big.Int, error) {
	time.Sleep(bscNodeCall)
	return n.drainWorld.BalanceAtCanonicalHash(ctx, account, hash)
}

func (n bscSlowNode) ERC20BalanceAtCanonicalHash(
	ctx context.Context, account, contract common.Address, hash common.Hash,
) (*big.Int, error) {
	time.Sleep(bscNodeCall)
	return n.drainWorld.ERC20BalanceAtCanonicalHash(ctx, account, contract, hash)
}

// Every node read the payout lane makes costs a round trip.
type bscSlowPayoutNode struct{ bscSlowNode }

func (n bscSlowPayoutNode) PendingNonceAt(ctx context.Context, account common.Address) (uint64, error) {
	time.Sleep(bscNodeCall)
	return n.drainWorld.PendingNonceAt(ctx, account)
}

func (n bscSlowPayoutNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	time.Sleep(bscNodeCall)
	return n.drainWorld.CallContext(ctx, result, method, args...)
}

func (n bscSlowPayoutNode) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	time.Sleep(bscNodeCall)
	return n.drainWorld.HeaderByNumber(ctx, number)
}

func (n bscSlowPayoutNode) EstimateGas(ctx context.Context, call ethereum.CallMsg) (uint64, error) {
	time.Sleep(bscNodeCall)
	return n.drainWorld.EstimateGas(ctx, call)
}

func (n bscSlowPayoutNode) SuggestGasPrice(ctx context.Context) (*big.Int, error) {
	time.Sleep(bscNodeCall)
	return n.drainWorld.SuggestGasPrice(ctx)
}

func (n bscSlowPayoutNode) SuggestGasTipCap(ctx context.Context) (*big.Int, error) {
	time.Sleep(bscNodeCall)
	return n.drainWorld.SuggestGasTipCap(ctx)
}

// The live scanner at the 10 s poll, from grid on: each cycle reads heads and the first block, commits every block up
// to the node's head with the lag the real step writes (head minus position), and ends at the head (lag 0).
type bscCadence struct {
	f    *drainFixture
	grid time.Time
	// When the drain's first commit lands after its tick; bscFirstCommit when zero.
	firstCommit time.Duration
	stop        chan struct{}
	done        chan struct{}
	mu          sync.Mutex
	steps       []string
	err         error
}

func startBSCCadence(f *drainFixture, firstCommit time.Duration) *bscCadence {
	cadence := &bscCadence{f: f, grid: time.Now().Add(time.Second), firstCommit: firstCommit,
		stop: make(chan struct{}), done: make(chan struct{})}
	go cadence.run()
	return cadence
}

func (c *bscCadence) run() {
	defer close(c.done)
	tip := int64(0)
	if err := c.f.db.Raw(`SELECT next_position - 1 FROM chain_sync_checkpoints WHERE id = ?`,
		c.f.checkpointID).Scan(&tip).Error; err != nil {
		c.fail(err)
		return
	}
	// The previous drain ended at the head bscIdle before the first cycle, as in steady state.
	chainZero, base := c.grid.Add(-bscIdle), tip
	head := func() int64 { return base + int64(time.Since(chainZero)/bscBlock) }
	for cycle := 0; ; cycle++ {
		select {
		case <-c.stop:
			return
		case <-time.After(time.Until(c.grid.Add(time.Duration(cycle) * bscScanPoll))):
		}
		firstCommit := c.firstCommit
		if firstCommit == 0 {
			firstCommit = bscFirstCommit
		}
		time.Sleep(firstCommit)
		first := true
		for {
			observed := head()
			if tip+1 > observed {
				break
			}
			lag := observed - (tip + 1)
			c.f.scanner.step(time.Millisecond, lag)
			if _, _, failures := c.f.scanner.counts(); len(failures) > 0 {
				c.fail(failures[0])
				return
			}
			tip++
			if first {
				c.note(fmt.Sprintf("cycle %d first commit +%s lag %d", cycle,
					time.Since(c.grid.Add(time.Duration(cycle)*bscScanPoll)).Round(time.Millisecond), lag))
				first = false
			}
			time.Sleep(bscCommit)
		}
		// At the head, lag 0.
		if err := c.f.db.Exec(`
			UPDATE chain_sync_checkpoints
			   SET scanner_lag = 0, observed_position = next_position - 1, version = version + 1,
			       node_heads_observed_at = clock_timestamp(), last_successful_scan_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ?`, c.f.checkpointID).Error; err != nil {
			c.fail(err)
			return
		}
		c.note(fmt.Sprintf("cycle %d at the head +%s", cycle,
			time.Since(c.grid.Add(time.Duration(cycle)*bscScanPoll)).Round(time.Millisecond)))
	}
}

func (c *bscCadence) note(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.steps = append(c.steps, line)
}

func (c *bscCadence) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

func (c *bscCadence) halt() (string, error) {
	close(c.stop)
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.steps, "\n"), c.err
}

func (f *drainFixture) checkpointLag(t *testing.T) any {
	t.Helper()
	var lag *int64
	if err := f.db.Raw(`SELECT scanner_lag FROM chain_sync_checkpoints WHERE id = ?`,
		f.checkpointID).Scan(&lag).Error; err != nil {
		t.Fatal(err)
	}
	if lag == nil {
		return "NULL"
	}
	return *lag
}

func (f *drainFixture) bothReserved(t *testing.T) bool {
	t.Helper()
	return f.itemStatus(t, f.nativeWallet.ID, f.asset.NativeAssetID) == "reserved" &&
		f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID) == "reserved"
}

// Both funded wallets reserve on the reserve lane's ticks while the scanner drains on their grid: each tick waits out
// the drain's opening second, named, and back-pressure charges nothing. Without the wait neither ever reserved.
func TestBSCReserveTicksOnTheScannersGridReserve(t *testing.T) {
	testutil.Budget(t)
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	f.planAll(t)
	sweeps := newSweepWorkerWithConfig(t, f.db, f.asset, bscSlowNode{f.world}, &drainResolver{t: t, db: f.db},
		evmsweep.SweepTaskConfig{
			Owner: "bsc-cadence-lane", LeaseDuration: 2 * time.Minute, PlanningPageSize: 100,
			PollInterval: bscSweepPoll,
		}.WorkerConfig())
	_, reserveTick := tasks.Pace(bscSweepPoll)
	if reserveTick != bscScanPoll {
		t.Fatalf("the reserve lane ticks every %s, want the scanner's %s", reserveTick, bscScanPoll)
	}
	logs := captureSweepLaneLog(t)

	cadence := startBSCCadence(f, 0)
	var lines []string
	for tick := 0; tick < 4 && !f.bothReserved(t); tick++ {
		at := cadence.grid.Add(time.Duration(tick) * reserveTick)
		time.Sleep(time.Until(at))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := sweeps.ReserveNext(ctx)
		cancel()
		if err != nil {
			t.Fatalf("reserve tick %d: %v", tick, err)
		}
		lines = append(lines, fmt.Sprintf("reserve tick %d returned +%s scanner_lag_after=%v", tick,
			time.Since(at).Round(time.Millisecond), f.checkpointLag(t)))
	}
	scanner, scanErr := cadence.halt()
	report := fmt.Sprintf("%s\n%s\n%s\nlog:\n%s", strings.Join(lines, "\n"), scanner, f.sweepReport(t), logs.String())
	if scanErr != nil {
		t.Fatalf("the scanner did not drain as modelled: %v\n%s", scanErr, report)
	}
	if charged := f.scalar(t, drainChargedItems, f.asset.BlockchainID); charged != 0 {
		t.Fatalf("%d items were charged for the scanner's back-pressure:\n%s", charged, report)
	}
	if !f.bothReserved(t) {
		t.Fatalf("the wallets are not both reserved after %d reserve ticks on the scanner's grid:\n%s", len(lines), report)
	}
	if !waitedOnTheLag.MatchString(logs.String()) || strings.Contains(logs.String(), "gave up waiting") {
		t.Fatalf("the reserve ticks did not wait out the drain named as gate=scanner_lag past the count:\n%s", report)
	}
	t.Logf("reserved on the scanner's grid:\n%s", report)
}

// A payout queued before a broadcast tick on the scanner's grid is sent by that tick, on its one attempt, whether the
// drain's first commit lands before the claim (its gate held the payout, as on nile2 2026-10-14) or between the claim
// and the reservation guard (the guard refused it, as on 2026-10-13).
func TestBSCPayoutTicksOnTheScannersGridBroadcast(t *testing.T) {
	testutil.Budget(t)
	for _, firstCommit := range []time.Duration{bscFirstCommit, 500 * time.Millisecond} {
		t.Run("first-commit-"+firstCommit.String(), func(t *testing.T) { runBSCPayoutOnTheGrid(t, firstCommit) })
	}
}

func runBSCPayoutOnTheGrid(t *testing.T, firstCommit time.Duration) {
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	store, err := evmoutbound.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := evmoutbound.NewWorkerWithConfig(store, evmoutbound.WorkerConfig{
		Owner: "bsc-cadence-payouts", LeaseDuration: 2 * time.Minute, ObservationTimeout: 30 * time.Second,
		BroadcastTimeout: 30 * time.Second, RetryDelay: bscPayoutRetry, ReorgDepth: 64,
	}, map[uuid.UUID]evmoutbound.Network{f.asset.BlockchainID: {
		Provider: "drain-rpc", Node: bscSlowPayoutNode{bscSlowNode{f.world}}, Signer: sweepFixtureTreasurySigner(t),
		Policy: testSweepFeePolicy(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, broadcastTick := tasks.Pace(bscPayoutPoll)
	payout := f.queuePayout(t, "0.05")
	logs := captureSweepLaneLog(t)

	cadence := startBSCCadence(f, firstCommit)
	var lines []string
	sent := func() bool {
		return f.scalar(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND broadcast_at IS NOT NULL`, payout.ID) == 1
	}
	for tick := 0; tick < 3 && !sent(); tick++ {
		at := cadence.grid.Add(time.Duration(tick) * broadcastTick)
		time.Sleep(time.Until(at))
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := worker.ProcessNext(ctx)
		cancel()
		lines = append(lines, fmt.Sprintf("broadcast tick %d returned +%s err=%v scanner_lag_after=%v", tick,
			time.Since(at).Round(time.Millisecond), err, f.checkpointLag(t)))
	}
	scanner, scanErr := cadence.halt()
	report := strings.Join(lines, "\n") + "\n" + scanner + "\n" + f.payoutReport(t, payout.ID) + "\nlog:\n" +
		logs.String()
	if scanErr != nil {
		t.Fatalf("the scanner did not drain as modelled: %v\n%s", scanErr, report)
	}
	if !sent() || len(lines) != 1 {
		t.Fatalf("the payout was not sent by the first broadcast tick on the scanner's grid:\n%s", report)
	}
	if spent := f.scalar(t, `SELECT attempt_count FROM withdrawals WHERE id = ?`, payout.ID); spent != 1 {
		t.Fatalf("the payout spent %d attempts, want 1:\n%s", spent, report)
	}
	if !waitedOnTheLag.MatchString(logs.String()) {
		t.Fatalf("the tick did not wait out the drain named as gate=scanner_lag past the count:\n%s", report)
	}
	t.Logf("sent on the scanner's grid:\n%s", report)
}

// The planning lane checks the checkpoint before any node read, so it lands in the drain's window only when its own
// database work is slow: on nile2 three refusals in a row, 0.39-0.62 s after the tick, un-readied every replica for a
// minute. That back-pressure is named, not failed, and spends no claim: whether the claim runs before the drain's first
// commit (+300 ms) and its locked check after it, or a loaded host runs the claim itself after it.
func TestBSCPlanningCheckInsideTheDrainWindowIsNotAFailure(t *testing.T) {
	testutil.Budget(t)
	for _, claimAt := range []time.Duration{250 * time.Millisecond, 350 * time.Millisecond} {
		t.Run("claim-at-"+claimAt.String(), func(t *testing.T) { runBSCPlanningInTheDrain(t, claimAt) })
	}
}

func runBSCPlanningInTheDrain(t *testing.T, claimAt time.Duration) {
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	sweeps := newSweepWorkerWithConfig(t, f.db, f.asset, bscSlowNode{f.world}, &drainResolver{t: t, db: f.db},
		evmsweep.SweepTaskConfig{
			Owner: "bsc-cadence-planning", LeaseDuration: 2 * time.Minute, PlanningPageSize: 100,
			PollInterval: bscSweepPoll,
		}.WorkerConfig())
	if err := sweeps.QueueSessions(context.Background()); err != nil {
		t.Fatal(err)
	}
	logs := captureSweepLaneLog(t)

	cadence := startBSCCadence(f, 0)
	// nile2's database latency, made deterministic: the policy lock waits on the signer binding until 150 ms after
	// the drain's first commit (+300 ms), so a claim's gate passes at +250 ms and its locked check lands at +450; a
	// claim at +350 ms meets the drain at its own gate.
	time.Sleep(time.Until(cadence.grid.Add(200 * time.Millisecond)))
	slow := f.db.Begin()
	if err := slow.Exec(`SELECT 1 FROM chain_signer_bindings WHERE blockchain_id = ? FOR UPDATE`,
		f.asset.BlockchainID).Error; err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(time.Until(cadence.grid.Add(450 * time.Millisecond)))
		released <- slow.Commit().Error
	}()
	time.Sleep(time.Until(cadence.grid.Add(claimAt)))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	err := sweeps.PlanNext(ctx)
	cancel()
	if releaseErr := <-released; releaseErr != nil {
		t.Fatal(releaseErr)
	}
	returned, lag := time.Since(cadence.grid), f.checkpointLag(t)
	scanner, scanErr := cadence.halt()
	charged := f.scalar(t, `SELECT count(*) FROM evm_sweep_sessions WHERE blockchain_id = ? AND attempt_count > 0`,
		f.asset.BlockchainID)
	report := scanner + "\n" + f.sweepReport(t) + "\nlog:\n" + logs.String()
	if scanErr != nil {
		t.Fatalf("the scanner did not drain as modelled: %v\n%s", scanErr, report)
	}
	planningWaited := regexp.MustCompile(`EVM sweep planning waits for the scanner; the next tick plans" network_id=\S+ ` +
		`gate=scanner_lag required=12 scanner_lag=(1[2-9]|[2-9][0-9])`)
	if err != nil || charged != 0 || !planningWaited.MatchString(logs.String()) {
		t.Fatalf("a planning tick whose locked check landed in the drain returned %v at +%s (scanner_lag_after=%v), "+
			"%d sessions charged, want nil, none and the gate named:\n%s", err, returned.Round(time.Millisecond), lag,
			charged, report)
	}
}
