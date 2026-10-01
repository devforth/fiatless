package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	chainevm "fiatless/internal/chainsync/evm"
	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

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

func TestAMainnetNetworkWhoseNodeAnswersNoTraceMethodIsLeftOut(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1, models.ConfirmationPolicyModeCount)
	network := fixture.network
	network.RequireTraces = true

	_, err := evmruntime.NewBundle(context.Background(), db, []evmruntime.Network{network}, testRuntimeConfig())
	if !errors.Is(err, evmruntime.ErrInvalidConfiguration) || !strings.Contains(err.Error(), chainevm.NodeNoTraceMethod) {
		t.Fatalf("err = %v, want the network refused as %s", err, chainevm.NodeNoTraceMethod)
	}
	requirePinnedOn(t, err, blockchainID)

	network.Node = tracingNode{fixture.node}
	bundle, err := evmruntime.NewBundle(context.Background(), db, []evmruntime.Network{network}, testRuntimeConfig())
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
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1, models.ConfirmationPolicyModeCount)
	bundle, err := evmruntime.NewBundle(context.Background(), db, []evmruntime.Network{fixture.network}, testRuntimeConfig())
	if err != nil {
		t.Fatalf("a testnet node without traces was refused: %v", err)
	}
	if traceless := bundle.TracelessNetworks(); len(traceless) != 1 || traceless[0] != blockchainID {
		t.Fatalf("traceless networks = %v, want %s", traceless, blockchainID)
	}
}
