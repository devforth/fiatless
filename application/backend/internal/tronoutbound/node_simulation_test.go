package tronoutbound

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	tronaddress "fiatless/pkg/blockchains/tron/address"
	trongrpc "fiatless/pkg/blockchains/tron/client/grpc"
	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"
)

// A java-tron that answers TriggerConstantContract with a fixed extension, or fails the call.
type simulatingWallet struct {
	api.UnimplementedWalletServer
	answer *api.TransactionExtention
	fail   error
	asked  []*core.TriggerSmartContract
}

func (w *simulatingWallet) TriggerConstantContract(
	_ context.Context, call *core.TriggerSmartContract,
) (*api.TransactionExtention, error) {
	w.asked = append(w.asked, call)
	return w.answer, w.fail
}

func serveWallet(t *testing.T, wallet api.WalletServer) *NodeRPC {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	api.RegisterWalletServer(server, wallet)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := trongrpc.NewTronClient(listener.Addr().String(), 100, false, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return NewNodeRPC(client)
}

// Only a call that ran and reverted is the token's refusal; Tron USDT's false return moves its tokens.
func TestATransferSimulationRefusesOnlyARevert(t *testing.T) {
	const (
		treasury = "TKHuVq1oKVruCGLvqVexFs6dawKv6fQgFs"
		usdt     = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
		passes   = "passes"
		refused  = "refused"
		silent   = "no answer"
	)
	for _, test := range []struct {
		name   string
		answer *api.TransactionExtention
		fail   error
		want   string
	}{
		// What TronGrid answered on 2026-10-05 for a funded holder's transfer: false, with its Transfer logged.
		{"Tron USDT's success", &api.TransactionExtention{
			Result:         &api.Return{Result: true},
			Transaction:    &core.Transaction{Ret: []*core.Transaction_Result{{}}},
			ConstantResult: [][]byte{make([]byte, 32)}, EnergyUsed: 64285,
			Logs: []*core.TransactionInfo_Log{{Topics: [][]byte{make([]byte, 32)}}},
		}, nil, passes},
		{"a revert, as java-tron reports it", &api.TransactionExtention{
			Result:         &api.Return{Result: true, Message: []byte("REVERT opcode executed")},
			Transaction:    &core.Transaction{Ret: []*core.Transaction_Result{{Ret: core.Transaction_Result_FAILED}}},
			ConstantResult: [][]byte{{}},
		}, nil, refused},
		{"a failed run without a message", &api.TransactionExtention{
			Result:      &api.Return{Result: true},
			Transaction: &core.Transaction{Ret: []*core.Transaction_Result{{Ret: core.Transaction_Result_FAILED}}},
		}, nil, refused},
		{"a revert's message alone", &api.TransactionExtention{
			Result: &api.Return{Result: true, Message: []byte("REVERT opcode executed")},
		}, nil, refused},
		{"a call the node would not run", &api.TransactionExtention{
			Result: &api.Return{Result: false, Code: api.Return_CONTRACT_VALIDATE_ERROR, Message: []byte("validate")},
		}, nil, silent},
		{"no result", &api.TransactionExtention{}, nil, silent},
		{"a node that did not answer", nil, status.Error(codes.Unavailable, "connection refused"), silent},
	} {
		t.Run(test.name, func(t *testing.T) {
			wallet := &simulatingWallet{answer: test.answer, fail: test.fail}
			data, err := TRC20TransferData(usdt, big.NewInt(1))
			if err != nil {
				t.Fatal(err)
			}
			err = serveWallet(t, wallet).SimulateTRC20Transfer(context.Background(), treasury, usdt, data)
			got := passes
			switch {
			case errors.Is(err, ErrTransferRefused):
				got = refused
			case err != nil:
				got = silent
			}
			if got != test.want {
				t.Fatalf("the simulation %s (%v), want it %s", got, err, test.want)
			}
			owner, _ := tronaddress.NewTronAddressFromBase58(treasury)
			if len(wallet.asked) != 1 || !bytes.Equal(wallet.asked[0].OwnerAddress, owner.Bytes()) ||
				!bytes.Equal(wallet.asked[0].Data, data) {
				t.Fatalf("simulated %d call(s), want one transfer from the treasury with its calldata", len(wallet.asked))
			}
		})
	}
}
