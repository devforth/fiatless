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

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	trongrpc "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/grpc"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/protobuf/proto"
)

// A java-tron that answers TriggerConstantContract with a fixed extension, or fails the call.
type simulatingWallet struct {
	api.UnimplementedWalletServer
	answer *api.TransactionExtention
	fail   error
	asked  []*core.TriggerSmartContract
	// GetContractInfo's answer.
	contract     *core.SmartContractDataWrapper
	contractsFor [][]byte
}

func (w *simulatingWallet) TriggerConstantContract(
	_ context.Context, call *core.TriggerSmartContract,
) (*api.TransactionExtention, error) {
	w.asked = append(w.asked, call)
	return w.answer, w.fail
}

func (w *simulatingWallet) GetContractInfo(
	_ context.Context, address *api.BytesMessage,
) (*core.SmartContractDataWrapper, error) {
	w.contractsFor = append(w.contractsFor, address.GetValue())
	return w.contract, w.fail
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
	client, err := trongrpc.NewTronClient(listener.Addr().String(), 100, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return NewNodeRPC(client)
}

// Mainnet answers: Tron USDT's transfer returns false when it moves and JST's true, so a false passes only on its log.
func TestATransferSimulationPassesOnlyTrueOrItsLoggedTransfer(t *testing.T) {
	t.Parallel()
	const (
		passes  = "passes"
		refused = "refused"
		silent  = "no answer"
		// The recording's holder, recipient and token all differ, as do its amount and 1.
		holder        = "TKHuVq1oKVruCGLvqVexFs6dawKv6fQgFs"
		recipient     = "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"
		usdt          = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
		toAnother     = "tron-mainnet-usdt-transfer-to-another-holder.json"
		jstReturnTrue = "tron-mainnet-jst-transfer-returns-true.json"
	)
	transfer := func(to string, amount int64) []byte {
		data, err := TRC20TransferData(to, big.NewInt(amount))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	moved := testutil.RecordedTronSimulation(t, toAnother)
	if moved.Owner != holder || moved.Contract != usdt || !bytes.Equal(moved.Data, transfer(recipient, 7_500_000)) ||
		len(moved.Answer.Logs) != 1 {
		t.Fatal("the recording is not one logged transfer of 7.5 USDT from the holder to the recipient")
	}
	type simulation struct {
		owner, contract string
		data            []byte
		answer          *api.TransactionExtention
		fail            error
	}
	recorded := func(name string) simulation {
		answered := testutil.RecordedTronSimulation(t, name)
		return simulation{answered.Owner, answered.Contract, answered.Data, answered.Answer, nil}
	}
	asked := func(owner, contract string, data []byte) simulation {
		return simulation{owner, contract, data, moved.Answer, nil}
	}
	edited := func(name string, edit func(*api.TransactionExtention)) simulation {
		answered := recorded(name)
		edit(answered.answer)
		return answered
	}
	answered := func(answer *api.TransactionExtention, fail error) simulation {
		return simulation{holder, usdt, moved.Data, answer, fail}
	}
	for _, test := range []struct {
		name string
		simulation
		want string
	}{
		{"Tron USDT's transfer to another holder", recorded(toAnother), passes},
		{"Tron USDT's transfer to its own contract", recorded("tron-mainnet-usdt-transfer-returns-false.json"), passes},
		{"the same transfer, recorded again", recorded("trongrid-usdt-transfer-simulation.json"), passes},
		// The payout's probe of its treasury.
		{"Tron USDT's transfer to its own holder", recorded("tron-mainnet-usdt-transfer-to-its-own-holder.json"), passes},
		{"JST's true", recorded(jstReturnTrue), passes},
		{"JST's true without its log", edited(jstReturnTrue, func(answer *api.TransactionExtention) {
			answer.Logs = nil
		}), passes},
		{"a word but ABI true, without its log", edited(jstReturnTrue, func(answer *api.TransactionExtention) {
			answer.ConstantResult[0][31], answer.Logs = 2, nil
		}), refused},
		{"a holder without the balance", recorded("tron-mainnet-usdt-transfer-reverts.json"), refused},
		{"a holder Tether blacklisted", recorded("tron-mainnet-usdt-transfer-from-blacklisted.json"), refused},
		{"its false without its log", edited(toAnother, func(answer *api.TransactionExtention) { answer.Logs = nil }), refused},
		{"nothing returned and nothing logged", edited(toAnother, func(answer *api.TransactionExtention) {
			answer.ConstantResult, answer.Logs = [][]byte{{}}, nil
		}), refused},
		{"its log under another event", edited(toAnother, func(answer *api.TransactionExtention) {
			answer.Logs[0].Topics[0] = crypto.Keccak256([]byte("Approval(address,address,uint256)"))
		}), refused},
		{"its log, asked for another amount", asked(holder, usdt, transfer(recipient, 1)), refused},
		{"its log, asked for another recipient", asked(holder, usdt, transfer(usdt, 7_500_000)), refused},
		{"its log, asked of another holder", asked(recipient, usdt, moved.Data), refused},
		{"its log, asked of another token", asked(holder, recipient, moved.Data), refused},
		{"its log, asked with a selector alone", asked(holder, usdt, bytes.Clone(moved.Data[:4])), refused},
		{"a failed run without a message", answered(&api.TransactionExtention{
			Result:      &api.Return{Result: true},
			Transaction: &core.Transaction{Ret: []*core.Transaction_Result{{Ret: core.Transaction_Result_FAILED}}},
		}, nil), refused},
		{"a revert's message alone", answered(&api.TransactionExtention{
			Result: &api.Return{Result: true, Message: []byte("REVERT opcode executed")},
		}, nil), refused},
		{"a call the node would not run", answered(&api.TransactionExtention{
			Result: &api.Return{Result: false, Code: api.Return_CONTRACT_VALIDATE_ERROR, Message: []byte("validate")},
		}, nil), silent},
		{"no result", answered(&api.TransactionExtention{}, nil), silent},
		{"a node that did not answer", answered(nil, status.Error(codes.Unavailable, "connection refused")), silent},
	} {
		t.Run(test.name, func(t *testing.T) {
			wallet := &simulatingWallet{answer: test.answer, fail: test.fail}
			energy, err := serveWallet(t, wallet).SimulateTRC20Transfer(context.Background(), test.owner, test.contract, test.data)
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
			// The fee limit is priced from these.
			if want := (Energy{Used: test.answer.GetEnergyUsed(), Penalty: test.answer.GetEnergyPenalty()}); got == passes &&
				(energy != want || energy.Used <= 0) {
				t.Fatalf("the passing simulation reports %+v, want the node's %+v", energy, want)
			}
			owner, _ := tronaddress.NewTronAddressFromBase58(test.owner)
			token, _ := tronaddress.NewTronAddressFromBase58(test.contract)
			if len(wallet.asked) != 1 || !bytes.Equal(wallet.asked[0].OwnerAddress, owner.Bytes()) ||
				!bytes.Equal(wallet.asked[0].ContractAddress, token.Bytes()) || !bytes.Equal(wallet.asked[0].Data, test.data) {
				t.Fatalf("simulated %d call(s), want one transfer from the owner on the token with its calldata", len(wallet.asked))
			}
		})
	}
}

// java-tron records every message call; a delegate call (USDC's and TUSD's transfers on mainnet, 2026-11-15) names
// the token itself as its target and runs at its factor, and a call elsewhere runs at that contract's own.
func TestATransferSimulationTellsACallElsewhereFromADelegateCall(t *testing.T) {
	t.Parallel()
	moved := testutil.RecordedTronSimulation(t, "tron-mainnet-usdt-transfer-to-another-holder.json")
	token, _ := tronaddress.NewTronAddressFromBase58(moved.Contract)
	elsewhere, _ := tronaddress.NewTronAddressFromBase58(moved.Owner)
	for name, test := range map[string]struct {
		targets [][]byte
		foreign bool
	}{
		"no call":                       {nil, false},
		"a delegate call":               {[][]byte{token.Bytes()}, false},
		"a delegate call, bare address": {[][]byte{token.Bytes()[1:]}, false},
		"a call elsewhere too":          {[][]byte{token.Bytes(), elsewhere.Bytes()}, true},
		"a call to no address":          {[][]byte{nil}, true},
	} {
		t.Run(name, func(t *testing.T) {
			answer := proto.Clone(moved.Answer).(*api.TransactionExtention)
			for _, target := range test.targets {
				answer.InternalTransactions = append(answer.InternalTransactions, &core.InternalTransaction{
					CallerAddress: token.Bytes(), TransferToAddress: target, Note: []byte("call"),
				})
			}
			energy, err := serveWallet(t, &simulatingWallet{answer: answer}).SimulateTRC20Transfer(
				context.Background(), moved.Owner, moved.Contract, moved.Data)
			if err != nil || energy.Foreign != test.foreign {
				t.Fatalf("the simulation reports %+v (%v), want foreign %t", energy, err, test.foreign)
			}
		})
	}
}

// getcontractinfo answers the factor beside the contract, left out at 0 (mainnet USDT and USDD, 2026-11-15).
func TestTheTokensEnergyFactorIsReadFromItsContractState(t *testing.T) {
	const usdt = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	token, _ := tronaddress.NewTronAddressFromBase58(usdt)
	found := &core.SmartContract{ContractAddress: token.Bytes()}
	for name, test := range map[string]struct {
		contract *core.SmartContractDataWrapper
		fail     error
		factor   int64
		refused  bool
	}{
		"at the highest": {&core.SmartContractDataWrapper{SmartContract: found, ContractState: &core.ContractState{
			EnergyUsage: 3_818_572_872, EnergyFactor: 34_000, UpdateCycle: 10_289}}, nil, 34_000, false},
		"at none": {&core.SmartContractDataWrapper{SmartContract: found, ContractState: &core.ContractState{
			EnergyUsage: 170_278, UpdateCycle: 10_289}}, nil, 0, false},
		"no contract": {&core.SmartContractDataWrapper{}, nil, 0, true},
		"no answer":   {nil, status.Error(codes.Unavailable, "connection refused"), 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			wallet := &simulatingWallet{contract: test.contract, fail: test.fail}
			factor, err := serveWallet(t, wallet).EnergyFactor(context.Background(), usdt)
			if (err != nil) != test.refused || factor != test.factor {
				t.Fatalf("read factor %d (%v), want %d, refused %t", factor, err, test.factor, test.refused)
			}
			if len(wallet.contractsFor) != 1 || !bytes.Equal(wallet.contractsFor[0], token.Bytes()) {
				t.Fatalf("asked for %x, want the token's address once", wallet.contractsFor)
			}
		})
	}
}
