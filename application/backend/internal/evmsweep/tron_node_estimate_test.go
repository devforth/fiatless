package evmsweep

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"
	tronaddress "fiatless/pkg/blockchains/tron/address"
	trongrpc "fiatless/pkg/blockchains/tron/client/grpc"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"
)

// Like java-tron: TriggerContract only builds the transaction and reports no energy;
// TriggerConstantContract executes the call and reports the energy it used.
type simulatingTronNode struct {
	api_tronpb.UnimplementedWalletServer
	built, simulated int
}

func trueWord() []byte {
	word := make([]byte, 32)
	word[31] = 1
	return word
}

func (n *simulatingTronNode) TriggerContract(
	context.Context, *core_tronpb.TriggerSmartContract,
) (*api_tronpb.TransactionExtention, error) {
	n.built++
	return &api_tronpb.TransactionExtention{
		Transaction: &core_tronpb.Transaction{}, Result: &api_tronpb.Return{Result: true},
	}, nil
}

func (n *simulatingTronNode) TriggerConstantContract(
	context.Context, *core_tronpb.TriggerSmartContract,
) (*api_tronpb.TransactionExtention, error) {
	n.simulated++
	return &api_tronpb.TransactionExtention{
		Transaction: &core_tronpb.Transaction{}, Result: &api_tronpb.Return{Result: true},
		ConstantResult: [][]byte{trueWord()}, EnergyUsed: 13045,
	}, nil
}

func serveTronNode(t *testing.T, node api_tronpb.WalletServer) *TronSweepNode {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the Tron node: %v", err)
	}
	server := grpc.NewServer()
	api_tronpb.RegisterWalletServer(server, node)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := trongrpc.NewTronClient(listener.Addr().String(), 100, false, "", "")
	if err != nil {
		t.Fatalf("dial the Tron node: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	sweepNode, err := NewTronSweepNode(client)
	if err != nil {
		t.Fatalf("build the sweep node: %v", err)
	}
	return sweepNode
}

func TestEnergyEstimateSimulatesTheCallInsteadOfBuildingIt(t *testing.T) {
	t.Parallel()
	node := &simulatingTronNode{}
	sweepNode := serveTronNode(t, node)
	energy, err := sweepNode.EstimateEnergyAtHead(context.Background(),
		"TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf", "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		[]byte{0xa9, 0x05, 0x9c, 0xbb})
	if err != nil {
		t.Fatalf("estimate: %v", err)
	}
	if energy != (tronoutbound.Energy{Used: 13045}) {
		t.Fatalf("energy = %+v, want the 13045 the simulation used", energy)
	}
	if node.simulated != 1 || node.built != 0 {
		t.Fatalf("the estimate simulated %d time(s) and built %d transaction(s); an estimate must only simulate",
			node.simulated, node.built)
	}
}

// A transfer simulation answering energy no transfer has.
type energyAnswerTronNode struct {
	api_tronpb.UnimplementedWalletServer
	used, penalty int64
}

func (n energyAnswerTronNode) TriggerConstantContract(
	context.Context, *core_tronpb.TriggerSmartContract,
) (*api_tronpb.TransactionExtention, error) {
	return &api_tronpb.TransactionExtention{
		Transaction: &core_tronpb.Transaction{}, Result: &api_tronpb.Return{Result: true},
		ConstantResult: [][]byte{trueWord()}, EnergyUsed: n.used, EnergyPenalty: n.penalty,
	}, nil
}

// Such an answer is the node's, as the payout lane reads it, so the item waits uncharged.
func TestAnUnusableEnergyAnswerIsTheNodesFailing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, node := range map[string]energyAnswerTronNode{
		"no energy":                 {},
		"a negative penalty":        {used: 13_045, penalty: -1},
		"a penalty past its energy": {used: 13_045, penalty: 13_045},
	} {
		energy, err := serveTronNode(t, node).EstimateEnergyAtHead(ctx, "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf",
			"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", []byte{0xa9, 0x05, 0x9c, 0xbb})
		if err == nil || !sweepBackPressure(ctx, err) {
			t.Fatalf("%s: priced at %+v (%v), want the node's failure", name, energy, err)
		}
	}
}

// What Nile's java-tron answered over gRPC for a TRC-20 transfer that reverts (a holder with no balance).
type revertingTronNode struct {
	api_tronpb.UnimplementedWalletServer
}

func (revertingTronNode) TriggerConstantContract(
	context.Context, *core_tronpb.TriggerSmartContract,
) (*api_tronpb.TransactionExtention, error) {
	return &api_tronpb.TransactionExtention{
		Transaction: &core_tronpb.Transaction{
			Ret: []*core_tronpb.Transaction_Result{{Ret: core_tronpb.Transaction_Result_FAILED}},
		},
		Result: &api_tronpb.Return{
			Result: true, Code: api_tronpb.Return_SUCCESS, Message: []byte("REVERT opcode executed"),
		},
		ConstantResult: [][]byte{{}}, EnergyUsed: 1984,
	}, nil
}

// Priced anyway, a transfer that reverts is signed and fails on chain; it must be refused as the item's fault.
func TestATransferThatRevertsIsRefusedAsTheItemsFault(t *testing.T) {
	t.Parallel()
	sweepNode := serveTronNode(t, revertingTronNode{})
	ctx := context.Background()
	energy, err := sweepNode.EstimateEnergyAtHead(ctx,
		"TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf", "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		[]byte{0xa9, 0x05, 0x9c, 0xbb})
	if err == nil || !strings.Contains(err.Error(), "REVERT opcode executed") {
		t.Fatalf("a reverting transfer was priced at %+v (err %v), want the revert refused", energy, err)
	}
	if sweepBackPressure(ctx, err) {
		t.Fatalf("a revert reads as the node's failure, so the item would never leave its session: %v", err)
	}
}

// Mainnet java-tron through TronGrid: the recorded answer to the recorded call, and no answer to any other.
type recordedTronNode struct {
	api_tronpb.UnimplementedWalletServer
	testutil.TronSimulation
}

func (n recordedTronNode) TriggerConstantContract(
	_ context.Context, call *core_tronpb.TriggerSmartContract,
) (*api_tronpb.TransactionExtention, error) {
	owner, _ := tronaddress.NewTronAddressFromBase58(n.Owner)
	token, _ := tronaddress.NewTronAddressFromBase58(n.Contract)
	if !bytes.Equal(call.OwnerAddress, owner.Bytes()) || !bytes.Equal(call.ContractAddress, token.Bytes()) ||
		!bytes.Equal(call.Data, n.Data) {
		return nil, status.Error(codes.InvalidArgument, "not the recorded call")
	}
	return n.Answer, nil
}

// Tron mainnet USDT's transfer returns false when it moves, JST's true; a false that moved nothing logs no Transfer.
func TestATRC20TransferIsPricedOnlyOnTrueOrItsLoggedTransfer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{
		"tron-mainnet-usdt-transfer-to-another-holder.json", "trongrid-usdt-transfer-simulation.json",
		"tron-mainnet-jst-transfer-returns-true.json",
	} {
		token := testutil.RecordedTronSimulation(t, name)
		energy, err := serveTronNode(t, recordedTronNode{TronSimulation: token}).EstimateEnergyAtHead(
			ctx, token.Owner, token.Contract, token.Data)
		// The penalty too: the base the token's factor raises is energy_used less it.
		if err != nil || energy.Used != token.Answer.EnergyUsed || energy.Penalty != token.Answer.EnergyPenalty ||
			energy.Foreign {
			t.Fatalf("%s: priced at %+v (%v), want the %d its simulation used with its %d penalty",
				name, energy, err, token.Answer.EnergyUsed, token.Answer.EnergyPenalty)
		}
	}

	frozen := testutil.RecordedTronSimulation(t, "tron-mainnet-usdt-transfer-to-another-holder.json")
	frozen.Answer.Logs = nil
	reverted := testutil.RecordedTronSimulation(t, "tron-mainnet-usdt-transfer-reverts.json")
	for name, simulation := range map[string]testutil.TronSimulation{
		"its false without its log": frozen, "a holder without the balance": reverted,
	} {
		energy, err := serveTronNode(t, recordedTronNode{TronSimulation: simulation}).EstimateEnergyAtHead(
			ctx, simulation.Owner, simulation.Contract, simulation.Data)
		if err == nil || sweepBackPressure(ctx, err) {
			t.Fatalf("%s: priced at %+v (%v), want the transfer refused as the item's fault", name, energy, err)
		}
	}
	if _, err := serveTronNode(t, recordedTronNode{TronSimulation: frozen}).EstimateEnergyAtHead(
		ctx, frozen.Owner, frozen.Contract, frozen.Data); !errors.Is(err, tronoutbound.ErrTransferRefused) {
		t.Fatalf("a false that moved nothing returned %v, want the token's refusal", err)
	}
}

// Either signal alone is a failed call; a successful one carries neither.
func TestConstantCallOutcomeReadsJavaTronsRevertSignals(t *testing.T) {
	t.Parallel()
	for name, extension := range map[string]*api_tronpb.TransactionExtention{
		"message only": {Result: &api_tronpb.Return{Result: true, Message: []byte("REVERT opcode executed")}},
		"FAILED ret only": {
			Result: &api_tronpb.Return{Result: true},
			Transaction: &core_tronpb.Transaction{
				Ret: []*core_tronpb.Transaction_Result{{Ret: core_tronpb.Transaction_Result_FAILED}},
			},
		},
	} {
		if err := tronConstantCallOutcome(extension); err == nil ||
			!strings.Contains(err.Error(), "Tron constant call failed") {
			t.Errorf("%s: a reverted call returned %v, want it refused as a failed call", name, err)
		}
	}
	succeeded := &api_tronpb.TransactionExtention{
		Result:      &api_tronpb.Return{Result: true, Code: api_tronpb.Return_SUCCESS},
		Transaction: &core_tronpb.Transaction{Ret: []*core_tronpb.Transaction_Result{{}}},
	}
	if err := tronConstantCallOutcome(succeeded); err != nil {
		t.Fatalf("a successful call was refused: %v", err)
	}
}

// A node whose chain parameters lack the energy price.
type pricelessTronNode struct {
	api_tronpb.UnimplementedWalletServer
}

func (pricelessTronNode) GetChainParameters(
	context.Context, *api_tronpb.EmptyMessage,
) (*core_tronpb.ChainParameters, error) {
	return &core_tronpb.ChainParameters{ChainParameter: []*core_tronpb.ChainParameters_ChainParameter{
		{Key: "getTransactionFee", Value: 1000},
	}}, nil
}

// What java-tron's GetContractInfo answers, or its failure.
type contractInfoTronNode struct {
	api_tronpb.UnimplementedWalletServer
	answer *core_tronpb.SmartContractDataWrapper
	fail   error
}

func (n contractInfoTronNode) GetContractInfo(
	context.Context, *api_tronpb.BytesMessage,
) (*core_tronpb.SmartContractDataWrapper, error) {
	return n.answer, n.fail
}

// The token's factor, as the payout lane reads it; no contract, a negative factor or no answer is the node's, so the
// item waits uncharged.
func TestTheSweepReadsTheTokensEnergyFactor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const usdt = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	at := func(factor int64) *core_tronpb.SmartContractDataWrapper {
		return &core_tronpb.SmartContractDataWrapper{SmartContract: &core_tronpb.SmartContract{},
			ContractState: &core_tronpb.ContractState{EnergyFactor: factor}}
	}
	if factor, err := serveTronNode(t, contractInfoTronNode{answer: at(34_000)}).EnergyFactorAtHead(ctx, usdt); err != nil ||
		factor != 34_000 {
		t.Fatalf("USDT's factor read %d (%v), want 34000", factor, err)
	}
	for name, node := range map[string]contractInfoTronNode{
		"no contract":       {answer: &core_tronpb.SmartContractDataWrapper{}},
		"a negative factor": {answer: at(-1)},
		"no answer":         {fail: status.Error(codes.Unavailable, "unavailable")},
	} {
		if factor, err := serveTronNode(t, node).EnergyFactorAtHead(ctx, usdt); err == nil || !sweepBackPressure(ctx, err) {
			t.Fatalf("%s: read %d (%v), want the node's failure", name, factor, err)
		}
	}
}

// A missing fee estimate says nothing about the item, so it must not spend the item's attempt.
func TestMissingTronFeePricesAreTheNodesFailing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, err := serveTronNode(t, pricelessTronNode{}).FeePricesAtHead(ctx)
	if err == nil || !sweepBackPressure(ctx, err) {
		t.Fatalf("prices without an energy price returned %v, want the node's failure", err)
	}
}

func TestTRC20BalanceReadsThroughTheConstantCallToo(t *testing.T) {
	t.Parallel()
	node := &simulatingTronNode{}
	sweepNode := serveTronNode(t, node)
	if _, err := sweepNode.TRC20BalanceAtHead(context.Background(),
		"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"); err != nil &&
		!strings.Contains(err.Error(), "word") {
		t.Fatalf("balance read: %v", err)
	}
	if node.built != 0 {
		t.Fatalf("the balance read built %d transaction(s)", node.built)
	}
}
