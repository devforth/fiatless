package evmoutbound

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Gas a transfer of each listed token took on real nodes, read-only under state overrides (round 26 GAS probe): the
// estimate into a holder and into the same recipient emptied, and the exact minimum of each.
var emptiedRecipientGas = []struct {
	token                                          string
	holder, emptied, holderMinimum, emptiedMinimum uint64
	// The token charges a new holder more than one storage write from zero.
	dearNewHolder bool
}{
	{token: "Ethereum USDT", holder: 46_479, emptied: 64_031, holderMinimum: 46_097, emptiedMinimum: 63_197},
	{token: "Ethereum USDC", holder: 45_528, emptied: 63_078, holderMinimum: 45_362, emptiedMinimum: 62_733},
	{token: "BSC-USD", holder: 34_826, emptied: 51_960, holderMinimum: 34_467, emptiedMinimum: 51_567},
	{token: "BSC USDC", holder: 42_108, emptied: 59_651, holderMinimum: 41_898, emptiedMinimum: 59_270},
	{token: "BSC testnet USDT", holder: 34_826, emptied: 51_960, holderMinimum: 34_467, emptiedMinimum: 51_567},
	{token: "Sepolia USDC", holder: 43_322, emptied: 142_008, holderMinimum: 42_946, emptiedMinimum: 140_866,
		dearNewHolder: true},
}

func TestTokenTransferGasCoversARecipientThatEmptiedItsBalance(t *testing.T) {
	t.Parallel()
	for _, measured := range emptiedRecipientGas {
		for _, headroom := range []uint64{10_000, 12_000} {
			policy := testOutboundPolicy()
			policy.GasHeadroomBPS = headroom
			// The headroom alone, as both lanes signed before: out of gas once the recipient empties.
			before, err := policy.gasLimit(measured.holder)
			if err != nil || before >= measured.emptiedMinimum {
				t.Fatalf("%s at %d bps: the headroom alone = %d, %v; want below %d", measured.token, headroom,
					before, err, measured.emptiedMinimum)
			}
			if gas, err := policy.ForTokenTransfer(measured.emptied).gasLimit(measured.holder); err != nil ||
				gas < measured.emptiedMinimum {
				t.Fatalf("%s at %d bps: gas = %d, %v; want at least %d", measured.token, headroom, gas, err,
					measured.emptiedMinimum)
			}
			if measured.dearNewHolder {
				continue
			}
			// Without a new holder's estimate, as for a token that refuses one, the allowance alone covers the write
			// from zero, even from an estimate as exact as one can be.
			for _, estimate := range []uint64{measured.holder, measured.holderMinimum} {
				if gas, err := policy.ForTokenTransfer(0).gasLimit(estimate); err != nil || gas < measured.emptiedMinimum {
					t.Fatalf("%s at %d bps: the allowance from %d = %d, %v; want at least %d", measured.token,
						headroom, estimate, gas, err, measured.emptiedMinimum)
				}
			}
		}
	}
}

func TestTokenTransferGasLimitKeepsTheLargestFloor(t *testing.T) {
	t.Parallel()
	policy := testOutboundPolicy()
	for _, test := range []struct {
		estimate, newHolder, native, token uint64
	}{
		{estimate: 46_479, native: 55_775, token: 68_579},
		// The new holder's estimate takes the headroom as the payout's own does.
		{estimate: 46_479, newHolder: 64_031, native: 55_775, token: 76_838},
		{estimate: 43_322, newHolder: 142_008, native: 51_987, token: 170_410},
		{estimate: 46_479, newHolder: 50_000, native: 55_775, token: 68_579},
		// Near 110,500 the headroom's 20% overtakes the allowance.
		{estimate: 110_495, native: 132_594, token: 132_595},
		{estimate: 110_505, native: 132_606, token: 132_606},
	} {
		native, err := policy.gasLimit(test.estimate)
		if err != nil || native != test.native {
			t.Fatalf("native gas for %d = %d, %v; want %d", test.estimate, native, err, test.native)
		}
		if gas, err := policy.ForTokenTransfer(test.newHolder).gasLimit(test.estimate); err != nil || gas != test.token {
			t.Fatalf("token gas for %d/%d = %d, %v; want %d", test.estimate, test.newHolder, gas, err, test.token)
		}
	}

	// Both floors answer to maximum_gas_limit as the headroom does.
	policy.MaximumGasLimit = 76_837
	for _, newHolder := range []uint64{0, 64_031} {
		_, err := policy.ForTokenTransfer(newHolder).gasLimit(46_479)
		if newHolder == 0 && err != nil {
			t.Fatalf("the allowance under the ceiling: %v", err)
		}
		if newHolder != 0 && (err == nil || !strings.Contains(err.Error(), "EVM gas limit exceeds configured ceiling")) {
			t.Fatalf("a new holder's gas past the ceiling: err = %v", err)
		}
	}
	policy.MaximumGasLimit = 68_578
	if _, err := policy.ForTokenTransfer(0).gasLimit(46_479); err == nil {
		t.Fatal("the allowance past the ceiling was signed")
	}
	if gas, err := policy.gasLimit(46_479); err != nil || gas != 55_775 {
		t.Fatalf("native gas under the same ceiling = %d, %v; want 55775", gas, err)
	}
	if policy.tokenTransfer || testOutboundPolicy().ForTokenTransfer(1).Validate() != nil {
		t.Fatal("ForTokenTransfer changed the policy it was called on, or made it invalid")
	}
}

func TestNewHolderTransferDataChangesOnlyTheRecipient(t *testing.T) {
	t.Parallel()
	data := erc20TransferData(common.HexToAddress("0x2200000000000000000000000000000000000022"), big.NewInt(1_250_000))
	fresh := NewHolderTransferData(data)
	again := NewHolderTransferData(data)
	if len(fresh) != 68 || !bytes.Equal(fresh[:16], data[:16]) || !bytes.Equal(fresh[36:], data[36:]) ||
		bytes.Contains(fresh[16:36], []byte{0}) || bytes.Equal(fresh[16:36], again[16:36]) ||
		data[16] != 0x22 || data[35] != 0x22 {
		t.Fatalf("new holder data = %x from %x, want a fresh recipient with no zero byte and the call's own bytes", fresh,
			data)
	}
	if other := NewHolderTransferData(data[:36]); !bytes.Equal(other, data[:36]) {
		t.Fatalf("data that is no transfer was changed to %x", other)
	}
}

// A JSON-RPC answer that is no refusal, as a provider's rate limit is.
type limitAnswer struct{}

func (limitAnswer) Error() string  { return "limit exceeded" }
func (limitAnswer) ErrorCode() int { return -32005 }

// Any other JSON-RPC answer, as geth gives a call its gas cannot cover.
type rpcAnswer struct {
	code    int
	message string
}

func (a rpcAnswer) Error() string  { return a.message }
func (a rpcAnswer) ErrorCode() int { return a.code }

func TestERC20PayoutIsPricedForARecipientThatHoldsNone(t *testing.T) {
	t.Parallel()
	destination := common.HexToAddress("0x2222222222222222222222222222222222222222")
	contract := storeContract
	token := &Execution{
		MainAddress: "0x3333333333333333333333333333333333333333", DestinationAddress: destination.Hex(),
		AmountAtomic: "1250000", AssetStandard: models.AssetStandardEVMERC20, AssetContract: &contract,
		FeePolicy: models.WithdrawalFeePolicyNormal,
	}
	native := *token
	native.AssetStandard, native.AssetContract = models.AssetStandardNative, nil
	transport := errors.New("dial tcp: i/o timeout")
	for _, test := range []struct {
		name               string
		execution          *Execution
		holder             uint64
		newHolder          uint64
		newHolderErr       error
		wantGas, wantCalls int
		wantErr            error
		wantRefused        bool
	}{
		{name: "a new holder costs more than the allowance", execution: token, holder: 43_322,
			newHolder: 142_008, wantGas: 170_410, wantCalls: 2},
		{name: "a new holder's estimate takes the headroom", execution: token, holder: 46_479, newHolder: 64_031,
			wantGas: 76_838, wantCalls: 2},
		{name: "a token that refuses a new holder keeps the allowance", execution: token, holder: 43_322,
			newHolderErr: revertedCall{}, wantGas: 65_422, wantCalls: 2},
		{name: "a rate limit waits", execution: token, holder: 43_322,
			newHolderErr: limitAnswer{}, wantCalls: 2, wantErr: limitAnswer{}},
		{name: "another answer spends an attempt as the payout's own would", execution: token, holder: 43_322,
			newHolderErr: rpcAnswer{-32000, "gas required exceeds allowance (40000)"}, wantCalls: 2,
			wantErr: rpcAnswer{-32000, "gas required exceeds allowance (40000)"}, wantRefused: true},
		{name: "an unanswered estimate waits", execution: token, holder: 43_322, newHolderErr: transport,
			wantCalls: 2, wantErr: transport},
		{name: "a native payout has no token write", execution: &native, holder: 21_000, wantGas: 25_200,
			wantCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := &newHolderNode{
				fakeOutboundNode: &fakeOutboundNode{gasLimit: test.holder, gasTip: big.NewInt(1_000_000_000),
					header: &types.Header{Number: big.NewInt(100), BaseFee: big.NewInt(2_000_000_000)}},
				destination: destination, newHolder: test.newHolder, newHolderErr: test.newHolderErr,
			}
			estimate, err := (&Worker{}).estimate(t.Context(), Network{Provider: preparationProviderID, Node: node,
				Policy: testOutboundPolicy()}, test.execution, nil, treasuryNonce{})
			if len(node.calls) != test.wantCalls {
				t.Fatalf("estimates = %d, want %d", len(node.calls), test.wantCalls)
			}
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) || errors.Is(err, ErrTransferRefused) != test.wantRefused ||
					IsTokenRefusal(err) {
					t.Fatalf("err = %v, want %v, refused %t", err, test.wantErr, test.wantRefused)
				}
				return
			}
			if err != nil || estimate.GasLimit != uint64(test.wantGas) {
				t.Fatalf("gas = %d, %v; want %d", estimate.GasLimit, err, test.wantGas)
			}
			if test.wantCalls == 2 {
				asked, fresh := node.calls[0], node.calls[1]
				if len(fresh.Data) != 68 || !bytes.Equal(fresh.Data[:16], asked.Data[:16]) ||
					!bytes.Equal(fresh.Data[36:], asked.Data[36:]) || bytes.Contains(fresh.Data[16:36], []byte{0}) ||
					*fresh.To != *asked.To || fresh.From != asked.From {
					t.Fatalf("new holder estimate = %x, want the payout's transfer into a fresh address", fresh.Data)
				}
			}
		})
	}
}

// Answers a transfer into any recipient but the payout's own as a new holder's.
type newHolderNode struct {
	*fakeOutboundNode
	destination  common.Address
	newHolder    uint64
	newHolderErr error
}

func (n *newHolderNode) EstimateGas(ctx context.Context, call ethereum.CallMsg) (uint64, error) {
	if len(call.Data) == 68 && common.BytesToAddress(call.Data[16:36]) != n.destination {
		n.calls = append(n.calls, call)
		return n.newHolder, n.newHolderErr
	}
	return n.fakeOutboundNode.EstimateGas(ctx, call)
}
