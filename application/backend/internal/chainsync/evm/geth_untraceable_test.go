//go:build gethnode

// Opt in: go-ethereum's own node, in process on a dev chain. Its node packages are not in go.mod (go mod tidy would
// add them), so run it against a copy:
//
//	cp go.mod /tmp/geth.mod && cp go.sum /tmp/geth.sum
//	GOFLAGS=-mod=mod GOPROXY=off go test -modfile=/tmp/geth.mod -tags gethnode,untested_go_version \
//	  -run TestGethTracesAnUntraceableBlockOneTransactionAtATime ./internal/chainsync/evm/
//
// FIATLESS_GETH_GAS sizes the transaction no node traces (default 1,000,000; 16,000,000 is the protocol's most).

package evm

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	evmclient "github.com/devforth/fiatless/application/backend/pkg/blockchains/ethereum/utils/client"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/catalyst"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/tracers"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/params"
)

// Pays paid wei to `to`; with memory > 0, expands memory once and CALLs target passing it until 50,000 gas is left.
func gethCallLoop(paid byte, to common.Address, memory int, target common.Address) []byte {
	code := []byte{0x60, 0x00, 0x60, 0x00, 0x60, 0x00, 0x60, 0x00, 0x60, paid, 0x73}
	code = append(append(code, to.Bytes()...), 0x5a, 0xf1, 0x50)
	if memory == 0 {
		return append(code, 0x00)
	}
	code = append(code, 0x60, 0x00, 0x62, byte((memory-1)>>16), byte((memory-1)>>8), byte(memory-1), 0x53)
	loop := byte(len(code))
	code = append(code, 0x5b, 0x62, 0x00, 0xc3, 0x50, 0x5a, 0x11, 0x15, 0x60, 0x00, 0x57)
	end := len(code) - 2
	code = append(code, 0x60, 0x00, 0x60, 0x00, 0x62, byte(memory>>16), byte(memory>>8), byte(memory), 0x60, 0x00,
		0x60, 0x00, 0x73)
	code = append(append(code, target.Bytes()...), 0x5a, 0xf1, 0x50, 0x60, loop, 0x56)
	code[end] = byte(len(code))
	return append(code, 0x5b, 0x00)
}

func freePort(t *testing.T) int {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// A node in front of geth that runs U's traces under a short deadline, as a node whose limit U exceeds.
func deadlineProxy(t *testing.T, nodeURL string, untraceable common.Hash) string {
	proxy := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var call map[string]any
		_ = json.Unmarshal(body, &call)
		if params, _ := call["params"].([]any); len(params) == 2 && (call["method"] == "debug_traceBlockByNumber" ||
			strings.EqualFold(fmt.Sprint(params[0]), untraceable.Hex())) {
			params[1].(map[string]any)["timeout"] = "1ms"
		}
		body, _ = json.Marshal(call)
		forward, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, nodeURL, bytes.NewReader(body))
		forward.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(forward)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	})}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = proxy.Serve(listener) }()
	t.Cleanup(func() { _ = proxy.Close() })
	return "http://" + listener.Addr().String()
}

// R25-SCALE-1 against geth's own tracers: T0 pays a tracked address 42 wei from a contract; U pays it 1 wei, then
// loops calls passing 64 KiB of memory. U's prestate replay stays small and names the 1 wei; the scanner names the
// block's failing trace; the door's one-at-a-time read keeps T0's transfer, and the pass reads the block back.
func TestGethTracesAnUntraceableBlockOneTransactionAtATime(t *testing.T) {
	gas := uint64(1_000_000)
	if value, err := strconv.ParseUint(os.Getenv("FIATLESS_GETH_GAS"), 10, 64); err == nil {
		gas = value
	}
	sender, _ := crypto.GenerateKey()
	attacker, _ := crypto.GenerateKey()
	tracked := common.HexToAddress("0x00000000000000000000000000000000000d3b05")
	paying := common.HexToAddress("0x000000000000000000000000000000000000ba1d")
	attack := common.HexToAddress("0x00000000000000000000000000000000000a77ac")
	target := common.HexToAddress("0x000000000000000000000000000000000000dead")
	ether := new(big.Int).Mul(big.NewInt(1000), big.NewInt(params.Ether))
	port := freePort(t)
	nodeConfig := node.DefaultConfig
	nodeConfig.DataDir, nodeConfig.P2P = "", p2p.Config{NoDiscovery: true, MaxPeers: 0}
	nodeConfig.HTTPHost, nodeConfig.HTTPPort, nodeConfig.HTTPModules = "127.0.0.1", port, []string{"eth", "debug"}
	nodeConfig.WSHost, nodeConfig.AuthPort = "", freePort(t)
	ethConfig := ethconfig.Defaults
	ethConfig.Genesis = &core.Genesis{Config: params.AllDevChainProtocolChanges, GasLimit: 60_000_000,
		Alloc: types.GenesisAlloc{
			crypto.PubkeyToAddress(sender.PublicKey): {Balance: ether}, crypto.PubkeyToAddress(attacker.PublicKey): {Balance: ether},
			paying: {Code: gethCallLoop(42, tracked, 0, target), Balance: big.NewInt(1000)},
			attack: {Code: gethCallLoop(1, tracked, 64<<10, target), Balance: big.NewInt(1000)},
		}}
	ethConfig.Miner.GasCeil, ethConfig.SyncMode, ethConfig.TxPool.NoLocals = 60_000_000, ethconfig.FullSync, true
	stack, err := node.New(&nodeConfig)
	if err != nil {
		t.Fatal(err)
	}
	backend, err := eth.New(stack, &ethConfig)
	if err != nil {
		t.Fatal(err)
	}
	stack.RegisterAPIs(tracers.APIs(backend.APIBackend))
	if err := stack.Start(); err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	beacon, err := catalyst.NewSimulatedBeacon(0, common.Address{}, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer beacon.Stop()
	if err := beacon.Fork(backend.BlockChain().GetCanonicalHash(0)); err != nil {
		t.Fatal(err)
	}
	client := ethclient.NewClient(stack.Attach())
	chainID := params.AllDevChainProtocolChanges.ChainID
	beacon.Commit()
	head, err := client.HeaderByNumber(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tip := big.NewInt(params.GWei)
	feeCap := new(big.Int).Add(new(big.Int).Mul(head.BaseFee, big.NewInt(2)), tip)
	var sent []*types.Transaction
	for _, send := range []struct {
		key *ecdsa.PrivateKey
		to  common.Address
		gas uint64
	}{{sender, paying, 1_000_000}, {attacker, attack, gas}} {
		signed, err := types.SignTx(types.NewTx(&types.DynamicFeeTx{ChainID: chainID, GasTipCap: tip, GasFeeCap: feeCap,
			Gas: send.gas, To: &send.to, Value: new(big.Int)}), types.LatestSignerForChainID(chainID), send.key)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.SendTransaction(context.Background(), signed); err != nil {
			t.Fatalf("send: %v", err)
		}
		sent = append(sent, signed)
	}
	beacon.Commit()
	untraceable := sent[1].Hash()
	receipt, err := client.TransactionReceipt(context.Background(), untraceable)
	if err != nil || receipt.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("U's receipt %+v, %v", receipt, err)
	}
	block, err := client.BlockByNumber(context.Background(), receipt.BlockNumber)
	if err != nil || len(block.Transactions()) != 2 || block.Transactions()[1].Hash() != untraceable {
		t.Fatalf("block %v, %v; want T0 then U", block, err)
	}

	// The archive's replay of U: small whatever U's frames copy, and it names the tracked 1 wei.
	started := time.Now()
	var replay json.RawMessage
	if err := stack.Attach().CallContext(context.Background(), &replay, "debug_traceTransaction", untraceable,
		map[string]any{"tracer": "prestateTracer",
			"tracerConfig": map[string]any{"diffMode": true, "disableCode": true, "disableStorage": true}}); err != nil {
		t.Fatal(err)
	}
	took := time.Since(started)
	var diff struct {
		Pre  map[common.Address]struct{ Balance *hexutil.Big } `json:"pre"`
		Post map[common.Address]struct{ Balance *hexutil.Big } `json:"post"`
	}
	if err := json.Unmarshal(replay, &diff); err != nil {
		t.Fatal(err)
	}
	moved := new(big.Int).Sub(diff.Post[tracked].Balance.ToInt(), diff.Pre[tracked].Balance.ToInt())
	t.Logf("U used %d gas; its prestate replay took %s and %d bytes", receipt.GasUsed, took, len(replay))
	if moved.Cmp(big.NewInt(1)) != 0 || len(replay) > 64<<10 || took > 5*time.Second {
		t.Fatalf("replay moved the tracked address %s wei in %s and %d bytes; want 1, small and quick", moved, took,
			len(replay))
	}

	nodeClient, err := evmclient.NewRestrictedEthereumClient(deadlineProxy(t, fmt.Sprintf("http://127.0.0.1:%d", port),
		untraceable), 0, true)
	if err != nil {
		t.Fatal(err)
	}
	source, err := NewRPCSource(nodeClient, RPCSourceConfig{ChainID: chainID, RequireTraces: true,
		TraceMethod: "debug_traceBlockByNumber"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = source.Block(context.Background(), block.NumberU64())
	var failure *scan.ReadFailure
	if !errors.As(err, &failure) || failure.Reason != NodeTraceFailed || !strings.Contains(err.Error(), "execution timeout") {
		t.Fatalf("the block's trace past geth's deadline: %v; want %s", err, NodeTraceFailed)
	}

	envelopes, passes, err := source.TraceEachTransaction(context.Background(), block.NumberU64(), 1,
		[]common.Hash{untraceable},
		func(ctx context.Context, _ bool, trace func(context.Context) error) error { return trace(ctx) })
	want := []InternalTransfer{{TracePath: "0", From: strings.ToLower(paying.Hex()), To: strings.ToLower(tracked.Hex()),
		ValueAtomic: "42"}}
	if err != nil || !reflect.DeepEqual(envelopes[0].Observations[0].InternalTransfers, want) ||
		!strings.Contains(passes[0].Transactions[1].Failure, "execution timeout") {
		t.Fatalf("one at a time: %+v, %v; want T0's 42 wei and U's own trace failing", passes, err)
	}
	source.PassUntraceable(&passes[0])
	passed, err := source.Block(context.Background(), block.NumberU64())
	if err != nil || !reflect.DeepEqual(passed.Observations, envelopes[0].Observations) {
		t.Fatalf("the passed block %+v, %v; want what the door read", passed.Observations, err)
	}
}
