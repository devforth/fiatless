package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// Answers debug_traceBlockByNumber with an empty trace list and has no OP-stack predeploy.
type tracingNode struct{ *fakeNode }

type missingMethod struct{ method string }

func (e missingMethod) Error() string {
	return "the method " + e.method + " does not exist/is not available"
}
func (e missingMethod) ErrorCode() int { return -32601 }

func (n tracingNode) CallContext(_ context.Context, result any, method string, _ ...any) error {
	switch method {
	case "debug_traceBlockByNumber":
		return json.Unmarshal([]byte(`[]`), result)
	case "eth_getCode":
		return json.Unmarshal([]byte(`"0x"`), result)
	}
	return missingMethod{method}
}

// R7: the running process refuses such a block and asks again each cycle, so startup composes the network too.
func TestAMainnetNetworkWhoseNodeAnswersNoTraceMethodComposesAndCommitsNothing(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1)
	network := fixture.network
	network.RequireTraces = true

	bundle, err := evmruntime.NewBundle(ctx, db, []evmruntime.Network{network}, testRuntimeConfig())
	if err != nil {
		t.Fatalf("a mainnet node without traces was left out: %v", err)
	}
	if traceless := bundle.TracelessNetworks(); len(traceless) != 1 || traceless[0] != blockchainID {
		t.Fatalf("traceless networks = %v, want %s", traceless, blockchainID)
	}
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision: %v", err)
	}
	before := loadRuntimeCheckpoint(t, db, blockchainID)
	transaction, receipt := erc20Transfer(t, 1, common.HexToAddress("0xdac17f958d2ee523a2206206994597c13d831ec7"),
		common.HexToAddress("0x2000000000000000000000000000000000000002"), big.NewInt(1))
	fixture.node.exposeTransferBlock(t, uint64(before.NextPosition), transaction, receipt)
	err = errors.New("no live task")
	for _, task := range bundle.Tasks() {
		if task.Name == "canonical-evm-live-"+blockchainID.String() {
			err = task.Do(ctx)
		}
	}
	var named *scan.ReadFailure
	after := loadRuntimeCheckpoint(t, db, blockchainID)
	if !errors.As(err, &named) || named.Reason != chainevm.NodeNoTraceMethod || after.NextPosition != before.NextPosition ||
		after.LastError == nil || *after.LastError != chainevm.NodeNoTraceMethod {
		t.Fatalf("live task = %v, checkpoint next %d (was %d), last error %v; want the block refused as %s",
			err, after.NextPosition, before.NextPosition, after.LastError, chainevm.NodeNoTraceMethod)
	}

	network.Node = tracingNode{fixture.node}
	bundle, err = evmruntime.NewBundle(ctx, db, []evmruntime.Network{network}, testRuntimeConfig())
	if err != nil {
		t.Fatalf("a mainnet node that traces was refused: %v", err)
	}
	if traceless := bundle.TracelessNetworks(); len(traceless) != 0 {
		t.Fatalf("traceless networks = %v, want none", traceless)
	}
}

func TestATestnetNetworkWhoseNodeAnswersNoTraceMethodRunsAndIsNamed(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1)
	bundle, err := evmruntime.NewBundle(context.Background(), db, []evmruntime.Network{fixture.network}, testRuntimeConfig())
	if err != nil {
		t.Fatalf("a testnet node without traces was refused: %v", err)
	}
	if traceless := bundle.TracelessNetworks(); len(traceless) != 1 || traceless[0] != blockchainID {
		t.Fatalf("traceless networks = %v, want %s", traceless, blockchainID)
	}
}
