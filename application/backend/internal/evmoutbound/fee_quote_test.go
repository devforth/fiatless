package evmoutbound

import (
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

// PAYOUT-FEE-ESTIMATE: the node runs the transfer from the treasury, and its gas pays the head's base fee plus the
// policy's tip, as the send prices it; a token's transfer goes to its contract. A refusal is no figure, never zero.
func TestAnEVMPayoutFeeIsItsGasAtTheBaseFeeAndThePolicysTip(t *testing.T) {
	t.Parallel()
	network, destination := uuid.New(), "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	token := common.HexToAddress("0x" + strings.Repeat("7", 40))
	gwei := func(value int64) *big.Int { return new(big.Int).Mul(big.NewInt(value), big.NewInt(1_000_000_000)) }
	signer := testWallet(t, strings.Repeat("1", 64))
	quote := func(node *fakeOutboundNode, standard models.AssetStandard, identity string, policy models.WithdrawalFeePolicy) (*big.Int, error) {
		worker := &Worker{networks: map[uuid.UUID]Network{network: {Node: node, Signer: signer, Policy: testOutboundPolicy()}}}
		return worker.EstimatePayoutFee(t.Context(), outbound.FeeQuestion{
			NetworkID: network, Standard: standard, Identity: json.RawMessage(identity), Destination: destination,
			Amount: big.NewInt(7), FeePolicy: policy,
		})
	}
	london := &types.Header{Number: big.NewInt(9), BaseFee: gwei(10)}

	node := &fakeOutboundNode{header: london, gasTip: gwei(1)}
	fee, err := quote(node, models.AssetStandardNative, `{"kind":"native"}`, models.WithdrawalFeePolicyNormal)
	// 21,000 gas at 10 gwei of base fee and the normal multiplier's 1.25 gwei of tip.
	if err != nil || fee.Cmp(new(big.Int).Mul(big.NewInt(21_000), big.NewInt(11_250_000_000))) != 0 {
		t.Fatalf("a native payout's fee = %v, %v; want 21000 gas at 11.25 gwei", fee, err)
	}
	if call := node.calls[0]; call.From != *signer.GetAddress() || call.To == nil ||
		*call.To != common.HexToAddress(destination) || call.Value.Cmp(big.NewInt(7)) != 0 {
		t.Fatalf("the node ran %+v, want the treasury's transfer of 7 to the destination", call)
	}
	if fast, err := quote(&fakeOutboundNode{header: london, gasTip: gwei(1)}, models.AssetStandardNative,
		`{"kind":"native"}`, models.WithdrawalFeePolicyFast); err != nil ||
		fast.Cmp(new(big.Int).Mul(big.NewInt(21_000), big.NewInt(11_500_000_000))) != 0 {
		t.Fatalf("a fast payout's fee = %v, %v; want the 1.5 gwei tip", fast, err)
	}

	tokenNode := &fakeOutboundNode{header: london, gasTip: gwei(1), gasLimit: 52_000}
	fee, err = quote(tokenNode, models.AssetStandardEVMERC20, `{"contract_address":"`+token.Hex()+`"}`,
		models.WithdrawalFeePolicyNormal)
	if err != nil || fee.Cmp(new(big.Int).Mul(big.NewInt(52_000), big.NewInt(11_250_000_000))) != 0 {
		t.Fatalf("a token payout's fee = %v, %v; want its 52000 gas", fee, err)
	}
	if call := tokenNode.calls[0]; call.To == nil || *call.To != token || len(call.Data) != 4+32+32 ||
		call.Value.Sign() != 0 {
		t.Fatalf("the node ran %+v, want the transfer call to the token contract", call)
	}

	legacy := &fakeOutboundNode{header: &types.Header{Number: big.NewInt(9)}, gasPrice: gwei(3)}
	if fee, err := quote(legacy, models.AssetStandardNative, `{"kind":"native"}`,
		models.WithdrawalFeePolicyNormal); err != nil ||
		fee.Cmp(new(big.Int).Mul(big.NewInt(21_000), big.NewInt(3_750_000_000))) != 0 {
		t.Fatalf("a legacy network's fee = %v, %v; want its gas price at the normal multiplier", fee, err)
	}

	refusing := &fakeOutboundNode{header: london, estimateErr: errors.New("execution reverted")}
	if fee, err := quote(refusing, models.AssetStandardNative, `{"kind":"native"}`,
		models.WithdrawalFeePolicyNormal); err == nil || fee != nil {
		t.Fatalf("a transfer the node refuses = %v, %v; want no figure", fee, err)
	}
	if fee, err := (&Worker{}).EstimatePayoutFee(t.Context(), outbound.FeeQuestion{NetworkID: network}); err == nil ||
		fee != nil {
		t.Fatalf("a network no lane runs = %v, %v; want no figure", fee, err)
	}
}
