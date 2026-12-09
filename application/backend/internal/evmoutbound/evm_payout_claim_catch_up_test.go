package evmoutbound_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Puts the checkpoint behind once, at the payout gate's pending-nonce read, after the treasury was read.
type behindAtNonceNode struct {
	*drainWorld
	once sync.Once
	hook func()
}

func (n *behindAtNonceNode) PendingNonceAt(ctx context.Context, account common.Address) (uint64, error) {
	n.once.Do(n.hook)
	return n.drainWorld.PendingNonceAt(ctx, account)
}

// Runs heal right after the nth payout claim statement, before the check that follows that claim.
type healAfterClaim struct {
	gormlogger.Interface
	claims *atomic.Int32
	nth    int32
	heal   func()
}

func (h healAfterClaim) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return healAfterClaim{Interface: h.Interface.LogMode(level), claims: h.claims, nth: h.nth, heal: h.heal}
}

func (h healAfterClaim) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if statement, _ := fc(); strings.Contains(statement, "FOR UPDATE OF withdrawal SKIP LOCKED") &&
		h.claims.Add(1) == h.nth {
		h.heal()
	}
	h.Interface.Trace(ctx, begin, fc, err)
}

// A claim the scanner refused, the scanner catching up before the check after it: the payout is still sent this tick.
func TestAPayoutClaimRefusedAsTheScannerCatchesUpIsSentInItsTick(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	payout := f.queuePayout(t, "0.05")
	fell, healed := make(chan error, 1), make(chan error, 1)
	var claims atomic.Int32
	session := f.db.Session(&gorm.Session{Logger: healAfterClaim{Interface: f.db.Logger, claims: &claims, nth: 2,
		heal: func() {
			healed <- f.db.Exec(`
				UPDATE chain_sync_checkpoints SET scanner_lag = 0, observed_position = next_position - 1
				 WHERE id = ?`, f.checkpointID).Error
		}}})
	store, err := evmoutbound.NewStore(session)
	if err != nil {
		t.Fatal(err)
	}
	node := &behindAtNonceNode{drainWorld: f.world, hook: func() {
		fell <- f.db.Exec(fallBehindSQL, testutil.DrainRequired, testutil.DrainRequired, f.checkpointID).Error
	}}
	worker, err := evmoutbound.NewWorkerWithConfig(store, evmoutbound.WorkerConfig{
		Owner: "claim-catch-up-payouts", LeaseDuration: 2 * time.Minute, ObservationTimeout: 30 * time.Second,
		BroadcastTimeout: 30 * time.Second, RetryDelay: bscPayoutRetry, ReorgDepth: 64,
	}, map[uuid.UUID]evmoutbound.Network{f.asset.BlockchainID: {
		Provider: "drain-rpc", Node: node, Signer: sweepFixtureTreasurySigner(t), Policy: testSweepFeePolicy(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	logs := testutil.CaptureNetworkLog(t, f.asset.BlockchainID)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err = worker.ProcessNext(ctx)
	cancel()
	for name, step := range map[string]chan error{"fell behind at the nonce read": fell, "caught up after the second claim": healed} {
		select {
		case stepErr := <-step:
			if stepErr != nil {
				t.Fatal(stepErr)
			}
		default:
			t.Fatalf("premise: the scanner never %s (%d claims, err %v):\n%s\nlog:\n%s", name, claims.Load(), err,
				f.payoutReport(t, payout.ID), logs)
		}
	}
	if !strings.Contains(logs.String(), "an EVM payout waits for the scanner inside its tick") {
		t.Fatalf("premise: the claim never waited for the scanner:\n%s", logs)
	}
	if sent := f.scalar(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND broadcast_at IS NOT NULL`,
		payout.ID); sent != 1 {
		t.Fatalf("the payout was not sent in the tick its scanner caught up in (err %v, %d claims):\n%s\nlog:\n%s",
			err, claims.Load(), f.payoutReport(t, payout.ID), logs)
	}
	if spent := f.scalar(t, `SELECT attempt_count FROM withdrawals WHERE id = ?`, payout.ID); spent != 1 {
		t.Fatalf("the payout spent %d attempts, want 1:\n%s", spent, f.payoutReport(t, payout.ID))
	}
	if strings.Contains(logs.String(), "gave up waiting for the scanner") {
		t.Fatalf("the claim gave up although the scanner caught up:\n%s", logs)
	}
}
