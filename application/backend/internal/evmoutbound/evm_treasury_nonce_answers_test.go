package evmoutbound_test

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// As ethrex answers a block hash it does not hold: the treasury's nonce at every block reads 0, behind a stale count.
type zeroNonceNode struct {
	*drainWorld
	pending uint64
}

func (n *zeroNonceNode) PendingNonceAt(ctx context.Context, account common.Address) (uint64, error) {
	if account == common.HexToAddress(sweepTreasuryAddress) {
		return n.pending, nil
	}
	return n.drainWorld.PendingNonceAt(ctx, account)
}

func (n *zeroNonceNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if len(args) > 0 && args[0] == common.HexToAddress(sweepTreasuryAddress) {
		zero := hexutil.Uint64(0)
		*(result.(**hexutil.Uint64)) = &zero
		return nil
	}
	return n.drainWorld.CallContext(ctx, result, method, args...)
}

// Integ2's A5: outside transactions took nonces 0-2, the next nonce is 2, the count is stale at 2 and the node answers 0.
// The lane warns its check went unread, fails open, and the refusals that follow are warned once, not once a resend.
func TestAZeroAnswerAtABlockTheNodeDoesNotHoldIsNoAnswer(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, 300*time.Millisecond, "FOR NO KEY UPDATE")
	f.outsideNonceAboveTheCursor(t)
	node := &zeroNonceNode{drainWorld: f.world, pending: 2}
	logs := testutil.CaptureNetworkLog(t, f.asset.BlockchainID)
	refusedTwice := func() bool { return len(f.world.Refused()) >= 2 }
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		f.queuePayout(t, "0.05")
		payouts := runtimePayoutWorker(t, runtime, f, node)
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline) && !refusedTwice(); {
			_ = payouts.ProcessNext(t.Context())
			_ = payouts.ReconcileNext(t.Context())
			time.Sleep(25 * time.Millisecond)
		}
	})
	refused := f.world.Refused()
	logged := logs.String()
	if len(refused) < 2 || !strings.Contains(refused[0].Error(), "nonce too low: address "+
		common.HexToAddress(sweepTreasuryAddress).Hex()+", tx: 2 state: 3") {
		t.Fatalf("refused %v, want the treasury's sends at the taken nonce 2 refused again and again", refused)
	}
	unread := "went unread, so payouts sign at the gateway's next nonce without that check"
	if count := strings.Count(logged, unread); count != 1 {
		t.Fatalf("warned %d times that the check went unread, want once:\n%s", count, logged)
	}
	if count := strings.Count(logged, "the node refused an EVM transaction as nonce too low"); count != 1 {
		t.Fatalf("warned %d times for %d refusals, want once:\n%s", count, len(refused), logged)
	}
	taken := 0
	for _, sent := range f.world.Sent() {
		sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(drainChainID)), sent)
		if err == nil && sender == common.HexToAddress(sweepTreasuryAddress) && sent.Nonce() < 3 {
			taken++
		}
	}
	if taken != 3 {
		t.Fatalf("%d treasury transactions at the nonces 0-2, want only the 3 sent outside the gateway", taken)
	}
}

// The payout lane as the runtime runs it, over node.
func runtimePayoutWorker(t *testing.T, runtime *gorm.DB, f *drainFixture, node evmoutbound.NodeRPC) *evmoutbound.Worker {
	t.Helper()
	store, err := evmoutbound.NewStore(runtime)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := evmoutbound.NewWorkerWithConfig(store, evmoutbound.WorkerConfig{
		Owner: "drain-payouts", LeaseDuration: 2 * time.Minute, ObservationTimeout: 15 * time.Second,
		BroadcastTimeout: 15 * time.Second, RetryDelay: 20 * time.Millisecond, ReorgDepth: 4,
	}, map[uuid.UUID]evmoutbound.Network{f.asset.BlockchainID: {
		Provider: "drain-rpc", Node: node, Signer: sweepFixtureTreasurySigner(t), Policy: testSweepFeePolicy(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}
