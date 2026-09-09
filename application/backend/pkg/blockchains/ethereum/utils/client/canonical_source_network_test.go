package client

import (
	"context"
	"errors"
	"math/big"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	chainsyncevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// The tests in this file read public RPC endpoints and run only with
// FIATLESS_NETWORK_TESTS=1 (and never under -short). They pin the observed
// behaviour the gzipped fixtures in internal/chainsync/evm/testdata were
// taken from, and measure what the fixtures cannot: latency.
func networkEndpoint(t *testing.T, variable, fallback string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("network test skipped under -short")
	}
	if os.Getenv("FIATLESS_NETWORK_TESTS") == "" {
		t.Skip("set FIATLESS_NETWORK_TESTS=1 to read public RPC endpoints")
	}
	if value := os.Getenv(variable); value != "" {
		return value
	}
	return fallback
}

func networkClient(t *testing.T, url string) *EthereumClient {
	t.Helper()
	client, err := NewRestrictedEthereumClient(url, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

func networkContext(t *testing.T, timeout time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	return ctx
}

// countingRPC counts the raw calls and the per-transaction receipt reads a
// block read costs.
type countingRPC struct {
	*EthereumClient
	raw      atomic.Int32
	receipts atomic.Int32
}

func (c *countingRPC) CallContext(ctx context.Context, result any, method string, args ...any) error {
	c.raw.Add(1)
	return c.EthereumClient.CallContext(ctx, result, method, args...)
}

func (c *countingRPC) TransactionReceipt(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
	c.receipts.Add(1)
	return c.EthereumClient.TransactionReceipt(ctx, hash)
}

// typedOnlyRPC hides CallContext, which is what a node double without RawRPC
// looks like to the source: typed blocks, receipts one per transaction. The
// client is a named field, not embedded, or CallContext would be promoted.
type typedOnlyRPC struct{ inner *countingRPC }

func (r typedOnlyRPC) BlockNumber(ctx context.Context) (uint64, error) {
	return r.inner.BlockNumber(ctx)
}
func (r typedOnlyRPC) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	return r.inner.HeaderByNumber(ctx, number)
}
func (r typedOnlyRPC) BlockByNumber(ctx context.Context, number *big.Int) (*types.Block, error) {
	return r.inner.BlockByNumber(ctx, number)
}
func (r typedOnlyRPC) TransactionReceipt(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
	return r.inner.TransactionReceipt(ctx, hash)
}

func networkSource(t *testing.T, rpc chainsyncevm.RPC, chainID int64) *chainsyncevm.RPCSource {
	t.Helper()
	source, err := chainsyncevm.NewRPCSource(rpc, chainsyncevm.RPCSourceConfig{ChainID: big.NewInt(chainID)})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// TestNetworkBlockReadCost measures item 9 of the simplification brief on
// Ethereum block 25894910 (0x18b1ffe, 339 transactions, 477,252 bytes of
// block, 941,072 bytes of receipts) through
// https://ethereum-rpc.publicnode.com, from this host on 2026-09-05:
//
//	raw path, eth_getBlockByNumber + eth_getBlockReceipts (+2 trace probes): 4 calls,   0.45 s
//	per-transaction receipts through the 8-worker pool:                      339 calls, 2.68 s
//	per-transaction receipts one after another (the code this replaces):     339 calls, 20.1 s
//
// The assertion is the drain budget the scanner gives one block read, 8 s
// (runtimeconfig.DefaultScannerDrainTimeout), which the previous code
// exceeded by a factor of 2.5 on this block.
func TestNetworkBlockReadCost(t *testing.T) {
	url := networkEndpoint(t, "FIATLESS_ETHEREUM_RPC_URL", "https://ethereum-rpc.publicnode.com")
	const position = uint64(25894910)
	ctx := networkContext(t, 3*time.Minute)

	counting := &countingRPC{EthereumClient: networkClient(t, url)}
	started := time.Now()
	envelope, err := networkSource(t, counting, 1).Block(ctx, position)
	rawElapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	if len(envelope.Observations) != 339 {
		t.Fatalf("observations = %d, want 339", len(envelope.Observations))
	}
	t.Logf("raw path: %d raw calls, %d per-transaction receipts, %s", counting.raw.Load(), counting.receipts.Load(), rawElapsed)
	if counting.receipts.Load() != 0 || counting.raw.Load() > 4 {
		t.Fatalf("raw path read %d receipts one at a time over %d raw calls; want none and at most 4 calls", counting.receipts.Load(), counting.raw.Load())
	}
	if rawElapsed > 8*time.Second {
		t.Fatalf("raw path took %s, over the 8 s drain budget", rawElapsed)
	}

	pooled := &countingRPC{EthereumClient: networkClient(t, url)}
	started = time.Now()
	fallback, err := networkSource(t, typedOnlyRPC{inner: pooled}, 1).Block(ctx, position)
	poolElapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("per-transaction pool: %d receipts, %s", pooled.receipts.Load(), poolElapsed)
	if pooled.receipts.Load() != 339 || pooled.raw.Load() != 0 {
		t.Fatalf("typed walk read %d receipts one at a time over %d raw calls; want 339 and none", pooled.receipts.Load(), pooled.raw.Load())
	}
	if !reflect.DeepEqual(fallback.Observations, envelope.Observations) {
		t.Fatal("the typed walk with pooled receipts differs from the raw walk")
	}
	if poolElapsed > 8*time.Second {
		t.Fatalf("pooled receipts took %s, over the 8 s drain budget", poolElapsed)
	}

	started = time.Now()
	for _, observation := range envelope.Observations {
		if _, err := pooled.EthereumClient.TransactionReceipt(ctx, common.HexToHash(observation.TxHash)); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("sequential receipts (previous code): %d receipts, %s", len(envelope.Observations), time.Since(started))
}

// TestNetworkBorStateSyncBlockReadsRawWhereTypedDecodingFails pins Polygon
// block 93117280 against https://polygon-bor-rpc.publicnode.com: go-ethereum's
// typed block read fails on bor's type-0x7f state-sync transaction and the
// raw source reads the block whole.
func TestNetworkBorStateSyncBlockReadsRawWhereTypedDecodingFails(t *testing.T) {
	url := networkEndpoint(t, "FIATLESS_POLYGON_RPC_URL", "https://polygon-bor-rpc.publicnode.com")
	const position = uint64(93117280)
	ctx := networkContext(t, time.Minute)
	client := networkClient(t, url)

	_, err := client.Client().BlockByNumber(ctx, new(big.Int).SetUint64(position))
	if !errors.Is(err, types.ErrTxTypeNotSupported) && (err == nil || !strings.Contains(err.Error(), "transaction type not supported")) {
		t.Fatalf("typed BlockByNumber = %v, want the unsupported transaction type", err)
	}

	envelope, err := networkSource(t, client, 137).Block(ctx, position)
	if err != nil {
		t.Fatal(err)
	}
	if len(envelope.Observations) != 55 || envelope.Hash != "0xc6f298a414275d3bfcf5f43c2dae9bc25315573f8621910304640036789b191d" {
		t.Fatalf("block = %s with %d observations", envelope.Hash, len(envelope.Observations))
	}
	stateSync := envelope.Observations[54]
	if stateSync.From != "0x0000000000000000000000000000000000000000" || stateSync.FeeAtomic != "0" || len(stateSync.Logs) != 4 {
		t.Fatalf("state-sync observation = %#v", stateSync)
	}
}

// noDebugRPC answers debug_ methods the way a node without them does, so the
// source takes the trace_block path against a node that has both.
type noDebugRPC struct{ *EthereumClient }

type methodMissingError struct{ method string }

func (e *methodMissingError) Error() string {
	return "the method " + e.method + " does not exist/is not available"
}
func (e *methodMissingError) ErrorCode() int { return -32601 }

func (r noDebugRPC) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if strings.HasPrefix(method, "debug_") {
		return &methodMissingError{method: method}
	}
	return r.EthereumClient.CallContext(ctx, result, method, args...)
}

// TestNetworkInternalTransfersFromATraceCapableNode reads Ethereum block
// 25894910 through https://eth.merkle.io, which serves both trace shapes
// (so does https://eth.drpc.org, whose free tier answered the callTracer
// call with HTTP 408 on one run: a retry, as the source classifies it), and
// expects the 91 internal transfers the fixtures pin from each of them.
func TestNetworkInternalTransfersFromATraceCapableNode(t *testing.T) {
	url := networkEndpoint(t, "FIATLESS_TRACE_RPC_URL", "https://eth.merkle.io")
	const position = uint64(25894910)
	ctx := networkContext(t, 3*time.Minute)
	client := networkClient(t, url)

	count := func(envelope scan.BlockEnvelope[chainsyncevm.Observation]) int {
		total := 0
		for _, observation := range envelope.Observations {
			total += len(observation.InternalTransfers)
		}
		return total
	}
	viaCallTracer, err := networkSource(t, client, 1).Block(ctx, position)
	if err != nil {
		// Free tiers throttle the trace call (drpc: HTTP 408 "timeout on the
		// free plan", merkle: Cloudflare 429). The source treats both as a
		// retry, and so does this test: that is the endpoint, not the source.
		if strings.Contains(err.Error(), "408") || strings.Contains(err.Error(), "429") {
			t.Skipf("endpoint throttled the trace call: %v", err)
		}
		t.Fatal(err)
	}
	if got := count(viaCallTracer); got != 91 {
		t.Fatalf("callTracer internal transfers = %d, want 91", got)
	}
	viaParity, err := networkSource(t, noDebugRPC{client}, 1).Block(ctx, position)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(viaParity.Observations, viaCallTracer.Observations) {
		t.Fatal("trace_block observations differ from callTracer observations")
	}
}
