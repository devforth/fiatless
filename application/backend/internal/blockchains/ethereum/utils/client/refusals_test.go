package client

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

func newInProcessClient(t *testing.T, service any) *EthereumClient {
	t.Helper()
	server := gethrpc.NewServer()
	if err := server.RegisterName("eth", service); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	rpcClient := gethrpc.DialInProc(server)
	t.Cleanup(rpcClient.Close)
	return &EthereumClient{rpcClient: rpcClient, ethClient: ethclient.NewClient(rpcClient)}
}

// Gives every state read the same answer or error, and counts the reads that reach it.
type sameAnswerNode struct {
	answer string
	err    error
	calls  atomic.Int32
}

func (n *sameAnswerNode) reply() (json.RawMessage, error) {
	n.calls.Add(1)
	return json.RawMessage(n.answer), n.err
}

func (n *sameAnswerNode) GetTransactionCount(_, _ json.RawMessage) (json.RawMessage, error) {
	return n.reply()
}
func (n *sameAnswerNode) GetBalance(_, _ json.RawMessage) (json.RawMessage, error)  { return n.reply() }
func (n *sameAnswerNode) GetCode(_, _ json.RawMessage) (json.RawMessage, error)     { return n.reply() }
func (n *sameAnswerNode) Call(_, _ json.RawMessage) (json.RawMessage, error)        { return n.reply() }
func (n *sameAnswerNode) EstimateGas(_, _ json.RawMessage) (json.RawMessage, error) { return n.reply() }
func (n *sameAnswerNode) GetBlockByNumber(_, _ json.RawMessage) (json.RawMessage, error) {
	return n.reply()
}

var (
	refusalFrom = common.HexToAddress("0x1000000000000000000000000000000000000001")
	refusalTo   = common.HexToAddress("0x2000000000000000000000000000000000000002")
	refusalHash = common.HexToHash("0x01")
)

// Every read of the state at a canonical block.
var canonicalReads = map[string]func(context.Context, *EthereumClient, common.Hash) error{
	"nonce": func(ctx context.Context, c *EthereumClient, hash common.Hash) error {
		_, err := c.NonceAtCanonicalHash(ctx, refusalFrom, hash)
		return err
	},
	"balance": func(ctx context.Context, c *EthereumClient, hash common.Hash) error {
		_, err := c.BalanceAtCanonicalHash(ctx, refusalFrom, hash)
		return err
	},
	"token balance": func(ctx context.Context, c *EthereumClient, hash common.Hash) error {
		_, err := c.ERC20BalanceAtCanonicalHash(ctx, refusalFrom, refusalTo, hash)
		return err
	},
	"code": func(ctx context.Context, c *EthereumClient, hash common.Hash) error {
		_, err := c.CodeAtCanonicalHash(ctx, refusalFrom, hash)
		return err
	},
	"call": func(ctx context.Context, c *EthereumClient, hash common.Hash) error {
		_, err := c.CallAtCanonicalHash(ctx, ethereum.CallMsg{From: refusalFrom, To: &refusalTo, Data: []byte{1}}, hash)
		return err
	},
	"gas": func(ctx context.Context, c *EthereumClient, hash common.Hash) error {
		_, err := c.EstimateGasAtCanonicalHash(ctx, ethereum.CallMsg{From: refusalFrom, To: &refusalTo}, hash)
		return err
	},
	"header": func(ctx context.Context, c *EthereumClient, hash common.Hash) error {
		_, _, err := c.CanonicalHeaderAtHash(ctx, hash, 1)
		return err
	},
}

func TestARefusedRequestNeverReachesTheNode(t *testing.T) {
	ctx := t.Context()
	node := &sameAnswerNode{answer: `"0x1"`}
	connected := newInProcessClient(t, node)
	refused := func(name string, want error, call func() error) {
		t.Run(name, func(t *testing.T) {
			before := node.calls.Load()
			if err := call(); !errors.Is(err, want) {
				t.Fatalf("error = %T %v, want %v", err, err, want)
			}
			if calls := node.calls.Load() - before; calls != 0 {
				t.Fatalf("a refused request made %d calls, want none", calls)
			}
		})
	}

	for name, read := range canonicalReads {
		refused(name+"/zero hash", ErrInvalidCanonicalStateResponse, func() error {
			return read(ctx, connected, common.Hash{})
		})
		if name != "balance" { // the one read that takes any context
			refused(name+"/nil context", ErrInvalidCanonicalStateResponse, func() error {
				var noContext context.Context
				return read(noContext, connected, refusalHash)
			})
		}
	}

	gas := func(call ethereum.CallMsg) func() error {
		return func() error { _, err := connected.EstimateGasAtCanonicalHash(ctx, call, refusalHash); return err }
	}
	tokenBalance := func(account, contract common.Address) func() error {
		return func() error {
			_, err := connected.ERC20BalanceAtCanonicalHash(ctx, account, contract, refusalHash)
			return err
		}
	}
	for name, call := range map[string]func() error{
		"token balance/zero account":  tokenBalance(common.Address{}, refusalTo),
		"token balance/zero contract": tokenBalance(refusalFrom, common.Address{}),
		"gas/zero source":             gas(ethereum.CallMsg{To: &refusalTo}),
		"gas/nil destination":         gas(ethereum.CallMsg{From: refusalFrom}),
		"gas/negative value":          gas(ethereum.CallMsg{From: refusalFrom, To: &refusalTo, Value: big.NewInt(-1)}),
		"gas/explicit gas":            gas(ethereum.CallMsg{From: refusalFrom, To: &refusalTo, Gas: 21_000}),
		"gas/explicit fee":            gas(ethereum.CallMsg{From: refusalFrom, To: &refusalTo, GasFeeCap: big.NewInt(1)}),
		"call/empty input": func() error {
			_, err := connected.CallAtCanonicalHash(ctx, ethereum.CallMsg{From: refusalFrom, To: &refusalTo}, refusalHash)
			return err
		},
		"header/negative position": func() error {
			_, _, err := connected.CanonicalHeaderAtHash(ctx, refusalHash, -1)
			return err
		},
	} {
		refused(name, ErrInvalidCanonicalStateResponse, call)
	}

	for state, client := range map[string]*EthereumClient{"nil client": nil, "uninitialized client": {}} {
		for name, read := range canonicalReads {
			refused(name+"/"+state, ErrUninitialized, func() error { return read(ctx, client, refusalHash) })
		}
		for name, call := range map[string]func() error{
			"chain id":    func() error { _, err := client.ChainID(ctx); return err },
			"head":        func() error { _, err := client.HeaderByNumber(ctx, big.NewInt(1)); return err },
			"block":       func() error { _, err := client.BlockByNumber(ctx, big.NewInt(1)); return err },
			"receipt":     func() error { _, err := client.TransactionReceipt(ctx, refusalHash); return err },
			"transaction": func() error { _, _, err := client.TransactionByHash(ctx, refusalHash); return err },
			"next nonce":  func() error { _, err := client.PendingNonceAt(ctx, refusalFrom); return err },
			"latest gas":  func() error { _, err := client.EstimateGas(ctx, ethereum.CallMsg{}); return err },
			"gas price":   func() error { _, err := client.SuggestGasPrice(ctx); return err },
			"gas tip":     func() error { _, err := client.SuggestGasTipCap(ctx); return err },
			"send":        func() error { _, err := client.SendRawTransaction(ctx, []byte{1}); return err },
		} {
			refused(name+"/"+state, ErrUninitialized, call)
		}
	}
}

func TestAFailedCanonicalReadAsksOnceAndHidesTheNodesText(t *testing.T) {
	const nodeText = "provider-secret noncanonical block"
	for name, read := range canonicalReads {
		t.Run(name, func(t *testing.T) {
			node := &sameAnswerNode{err: errors.New(nodeText)}
			client := newInProcessClient(t, node)
			err := read(t.Context(), client, refusalHash)
			rpcErr, ok := errors.AsType[*CanonicalStateRPCError](err)
			if !ok || rpcErr.Unwrap() == nil {
				t.Fatalf("error = %T %v, want a CanonicalStateRPCError with its cause", err, err)
			}
			for word := range strings.FieldsSeq(nodeText) {
				if strings.Contains(err.Error(), word) {
					t.Fatalf("the error carries the node's text: %v", err)
				}
			}
			if calls := node.calls.Load(); calls != 1 {
				t.Fatalf("a failed read made %d calls, want one", calls)
			}

			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			err = read(canceled, client, refusalHash)
			if _, ok := errors.AsType[*CanonicalStateRPCError](err); !ok || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled read: %T %v, want a CanonicalStateRPCError that unwraps to context.Canceled", err, err)
			}

			silent := &sameAnswerNode{answer: "null"}
			want := ErrInvalidCanonicalStateResponse
			if name == "header" {
				want = ethereum.NotFound
			}
			if err := read(t.Context(), newInProcessClient(t, silent), refusalHash); !errors.Is(err, want) || silent.calls.Load() != 1 {
				t.Fatalf("null answer: %T %v after %d calls, want %v after one", err, err, silent.calls.Load(), want)
			}
		})
	}
	t.Run("balance over 256 bits", func(t *testing.T) {
		node := &sameAnswerNode{answer: `"0x1` + strings.Repeat("0", 64) + `"`}
		err := canonicalReads["balance"](t.Context(), newInProcessClient(t, node), refusalHash)
		if _, ok := errors.AsType[*CanonicalStateRPCError](err); !ok || node.calls.Load() != 1 {
			t.Fatalf("error = %T %v after %d calls, want a CanonicalStateRPCError after one", err, err, node.calls.Load())
		}
	})
}
