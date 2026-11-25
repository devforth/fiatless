package repositories_test

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestEVMSweepNativePlanningRejectsContractAndDelegatedAccounts(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		account   func(nativeObservationFixture) common.Address
		code      []byte
		wantCalls int
	}{
		{
			name: "contract source",
			account: func(fixture nativeObservationFixture) common.Address {
				return common.HexToAddress(*fixture.wallet.Address)
			},
			code: []byte{0x60, 0x00}, wantCalls: 1,
		},
		{
			name: "EIP-7702 delegated treasury",
			account: func(nativeObservationFixture) common.Address {
				return common.HexToAddress(sweepTreasuryAddress)
			},
			code: append(
				[]byte{0xef, 0x01, 0x00},
				common.HexToAddress("0x3000000000000000000000000000000000000003").Bytes()...,
			),
			wantCalls: 2,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newNativeObservationFixture(t, "1")
			observation := observeNativePlanningBalance(
				t, fixture, big.NewInt(1_000_000_000_000_000_000),
			)
			node := &fakeNativePlanningNode{
				chainID:     big.NewInt(8453),
				header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
				gasEstimate: 21_000, gasPrice: big.NewInt(2),
				accountCode: map[common.Address][]byte{test.account(fixture): test.code},
			}
			_, replayed, err := fixture.store.PlanNativeLeg(
				t.Context(), fixture.item.ID, observation.ID,
				nativePlanningNetwork(t, fixture, "account-policy-rpc", node),
			)
			if !errors.Is(err, evmsweep.ErrUnsupportedSweepAccount) || replayed {
				t.Fatalf("account policy = replayed:%t err:%T %v", replayed, err, err)
			}
			if len(node.codeAddresses) != test.wantCalls || node.estimateCalls != 0 ||
				node.gasPriceCalls != 0 || nativePlanningPlanCount(t, fixture) != 0 {
				t.Fatalf("rejected account RPC/evidence = %+v", node)
			}
			wantHash := common.HexToHash(observation.BlockHash)
			for _, hash := range node.codeHashes {
				if hash != wantHash {
					t.Fatalf("account code selector = %s, want %s", hash, wantHash)
				}
			}
		})
	}
}

func TestEVMSweepERC20PlanningRejectsUnsafeAccountAndTransferReturn(t *testing.T) {
	t.Parallel()
	t.Run("delegated source", func(t *testing.T) {
		fixture := newERC20ObservationFixture(t, "2", "1")
		observation := observeERC20PlanningBalances(
			t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000),
		)
		source := common.HexToAddress(*fixture.wallet.Address)
		node := &fakeERC20PlanningNode{
			chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
			gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
			accountCode: map[common.Address][]byte{
				source: append(
					[]byte{0xef, 0x01, 0x00},
					common.HexToAddress("0x3000000000000000000000000000000000000003").Bytes()...,
				),
			},
		}
		_, _, replayed, err := fixture.store.PlanERC20Legs(
			t.Context(), fixture.item.ID, observation.ID,
			erc20PlanningNetwork(t, fixture, "account-policy-rpc", node, erc20PlanningPolicy()),
		)
		if !errors.Is(err, evmsweep.ErrUnsupportedSweepAccount) || replayed ||
			len(node.callProbes) != 0 || node.estimateCalls != 0 {
			t.Fatalf("ERC-20 account policy = replayed:%t err:%T %v node:%+v", replayed, err, err, node)
		}
		assertERC20PlanningCounts(t, fixture, 0, 0)
	})

	for _, test := range []struct {
		name   string
		result []byte
	}{
		{name: "ABI false", result: make([]byte, 32)},
		{name: "noncanonical true", result: append(make([]byte, 31), 2)},
		{name: "short true", result: []byte{1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newERC20ObservationFixture(t, "2", "1")
			observation := observeERC20PlanningBalances(
				t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000),
			)
			node := &fakeERC20PlanningNode{
				chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
				gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
				callResult: test.result,
			}
			_, _, replayed, err := fixture.store.PlanERC20Legs(
				t.Context(), fixture.item.ID, observation.ID,
				erc20PlanningNetwork(t, fixture, "return-policy-rpc", node, erc20PlanningPolicy()),
			)
			if !errors.Is(err, evmsweep.ErrUnsupportedERC20TransferReturn) || replayed ||
				len(node.codeProbes) != 2 || len(node.callProbes) != 1 || node.estimateCalls != 0 ||
				node.gasPriceCalls != 0 {
				t.Fatalf("ERC-20 return policy = replayed:%t err:%T %v node:%+v", replayed, err, err, node)
			}
			wantHash := common.HexToHash(observation.BlockHash)
			if node.callProbes[0].hash != wantHash {
				t.Fatalf("ERC-20 call selector = %s, want %s", node.callProbes[0].hash, wantHash)
			}
			assertERC20PlanningCounts(t, fixture, 0, 0)
		})
	}
}

// Ethereum mainnet USDT's transfer returns nothing; so does any call to an account without code.
func TestEVMSweepERC20PlanningAcceptsNothingReturnedOnlyByAContract(t *testing.T) {
	t.Parallel()
	nothing := testutil.RecordedEthCallOutput(t, "ethereum-mainnet-usdt-transfer-returns-nothing.json")
	if nothing == nil || len(nothing) != 0 {
		t.Fatalf("the recorded USDT transfer returned %x, not nothing", nothing)
	}
	token := common.HexToAddress(erc20ObservationContract)
	for _, test := range []struct {
		name string
		code []byte
		want error
	}{
		{name: "from the token's contract", code: []byte{0x60, 0x80}},
		{name: "from an account without code", want: evmsweep.ErrUnsupportedERC20TransferReturn},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newERC20ObservationFixture(t, "2", "1")
			observation := observeERC20PlanningBalances(
				t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
			)
			node := &fakeERC20PlanningNode{
				chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
				gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
				callResult: nothing, accountCode: map[common.Address][]byte{token: test.code},
			}
			_, _, replayed, err := fixture.store.PlanERC20Legs(
				t.Context(), fixture.item.ID, observation.ID,
				erc20PlanningNetwork(t, fixture, "nothing-returned-rpc", node, erc20PlanningPolicy()),
			)
			if !errors.Is(err, test.want) || replayed || len(node.codeProbes) != 3 ||
				node.codeProbes[2] != (erc20PlanningCodeProbe{address: token, hash: common.HexToHash(observation.BlockHash)}) {
				t.Fatalf("nothing returned = replayed:%t err:%v code probes:%+v", replayed, err, node.codeProbes)
			}
			if test.want != nil {
				assertERC20PlanningCounts(t, fixture, 0, 0)
				return
			}
			assertERC20PlanningCounts(t, fixture, 1, 1)
			// The replay re-proves the transfer the same way.
			replayNode := &fakeERC20PlanningNode{
				chainID: big.NewInt(8453), callResult: nothing, accountCode: map[common.Address][]byte{token: test.code},
			}
			_, _, replayed, err = fixture.store.PlanERC20Legs(
				t.Context(), fixture.item.ID, observation.ID,
				erc20PlanningNetwork(t, fixture, "nothing-returned-replay-rpc", replayNode, erc20PlanningPolicy()),
			)
			if err != nil || !replayed || len(replayNode.codeProbes) != 3 {
				t.Fatalf("nothing returned on replay = replayed:%t err:%v node:%+v", replayed, err, replayNode)
			}
		})
	}
}

func TestEVMSweepNativeReplayRevalidatesAccountAdmission(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	firstNode := &fakeNativePlanningNode{
		chainID:     big.NewInt(8453),
		header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
		gasEstimate: 21_000, gasPrice: big.NewInt(2),
	}
	if _, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "initial-account-rpc", firstNode),
	); err != nil || replayed {
		t.Fatalf("initial native plan = replayed:%t err:%v", replayed, err)
	}

	source := common.HexToAddress(*fixture.wallet.Address)
	replayNode := &fakeNativePlanningNode{
		chainID:     big.NewInt(8453),
		accountCode: map[common.Address][]byte{source: {0x60, 0x00}},
	}
	_, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "replay-account-rpc", replayNode),
	)
	if !errors.Is(err, evmsweep.ErrUnsupportedSweepAccount) || replayed ||
		len(replayNode.codeAddresses) != 1 || nativePlanningPlanCount(t, fixture) != 1 {
		t.Fatalf("native replay account admission = replayed:%t err:%T %v node:%+v",
			replayed, err, err, replayNode)
	}
}

func TestEVMSweepERC20ReplayRevalidatesTransferCall(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "2", "1")
	observation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
	)
	firstNode := &fakeERC20PlanningNode{
		chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
		gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
	}
	if _, _, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(
			t, fixture, "initial-account-rpc", firstNode, erc20PlanningPolicy(),
		),
	); err != nil || replayed {
		t.Fatalf("initial ERC-20 plan = replayed:%t err:%v", replayed, err)
	}

	replayNode := &fakeERC20PlanningNode{
		chainID: big.NewInt(8453), callResult: make([]byte, 32),
	}
	_, _, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(
			t, fixture, "replay-account-rpc", replayNode, erc20PlanningPolicy(),
		),
	)
	if !errors.Is(err, evmsweep.ErrUnsupportedERC20TransferReturn) || replayed ||
		len(replayNode.codeProbes) != 2 || len(replayNode.callProbes) != 1 {
		t.Fatalf("ERC-20 replay transfer admission = replayed:%t err:%T %v node:%+v",
			replayed, err, err, replayNode)
	}
	assertERC20PlanningCounts(t, fixture, 1, 1)
}

func TestEVMSweepAccountAdmissionRedactsRPCFailures(t *testing.T) {
	t.Parallel()
	t.Run("native code", func(t *testing.T) {
		fixture := newNativeObservationFixture(t, "1")
		observation := observeNativePlanningBalance(
			t, fixture, big.NewInt(1_000_000_000_000_000_000),
		)
		cause := errors.New("provider-secret native account failure")
		node := &fakeNativePlanningNode{
			chainID:     big.NewInt(8453),
			header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2), codeErr: cause,
		}
		_, _, err := fixture.store.PlanNativeLeg(
			t.Context(), fixture.item.ID, observation.ID,
			nativePlanningNetwork(t, fixture, "redacted-account-rpc", node),
		)
		var rpcError *evmsweep.NativePlanningRPCError
		if !errors.As(err, &rpcError) || !errors.Is(err, cause) ||
			strings.Contains(err.Error(), "provider-secret") ||
			nativePlanningPlanCount(t, fixture) != 0 {
			t.Fatalf("native account RPC error = %T %v", err, err)
		}
	})

	for _, stage := range []string{"code", "call", "token code"} {
		t.Run("ERC-20 "+stage, func(t *testing.T) {
			fixture := newERC20ObservationFixture(t, "2", "1")
			observation := observeERC20PlanningBalances(
				t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000),
			)
			cause := errors.New("provider-secret ERC-20 account failure")
			node := &fakeERC20PlanningNode{
				chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
				gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
			}
			switch stage {
			case "code":
				node.codeErr = cause
			case "call":
				node.callErr = cause
			default:
				// Only a transfer that returns nothing reads the token's code.
				node.callResult = testutil.RecordedEthCallOutput(t, "ethereum-mainnet-usdt-transfer-returns-nothing.json")
				node.codeErrFor = map[common.Address]error{common.HexToAddress(erc20ObservationContract): cause}
			}
			_, _, _, err := fixture.store.PlanERC20Legs(
				t.Context(), fixture.item.ID, observation.ID,
				erc20PlanningNetwork(
					t, fixture, "redacted-account-rpc", node, erc20PlanningPolicy(),
				),
			)
			var rpcError *evmsweep.ERC20PlanningRPCError
			if !errors.As(err, &rpcError) || !errors.Is(err, cause) ||
				strings.Contains(err.Error(), "provider-secret") {
				t.Fatalf("ERC-20 %s RPC error = %T %v", stage, err, err)
			}
			assertERC20PlanningCounts(t, fixture, 0, 0)
		})
	}
}
