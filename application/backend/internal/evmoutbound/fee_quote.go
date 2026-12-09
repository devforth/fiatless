package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/ethereum/go-ethereum"
)

var errNoPayoutLane = errors.New("no EVM payout lane runs this network")

// A payout's network fee as its send would price it (w.estimate): the node runs the transfer from the treasury at its
// head, and its gas pays the base fee plus the policy's tip; an OP-stack network adds its L1 fee's sizing. Nothing is
// signed, held or written.
func (w *Worker) EstimatePayoutFee(ctx context.Context, question outbound.FeeQuestion) (*big.Int, error) {
	network, ok := w.networks[question.NetworkID]
	if !ok || network.Signer == nil || network.Signer.GetAddress() == nil || question.Amount == nil {
		return nil, errNoPayoutLane
	}
	destination, err := canonicalDestination(question.Destination)
	if err != nil {
		return nil, err
	}
	call := ethereum.CallMsg{From: *network.Signer.GetAddress(), To: &destination, Value: question.Amount}
	policy := network.Policy
	if question.Standard == models.AssetStandardEVMERC20 {
		contract, err := canonicalContract(outbound.IdentityField(question.Identity, "contract_address"))
		if err != nil {
			return nil, err
		}
		call = ethereum.CallMsg{From: call.From, To: &contract, Value: new(big.Int),
			Data: erc20TransferData(destination, question.Amount)}
		policy = policy.ForTokenTransfer(0)
	}
	header, err := network.Node.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read the EVM head: %w", err)
	}
	gas, err := network.Node.EstimateGas(ctx, call)
	if err != nil {
		return nil, err
	}
	// It validates the head too.
	priced, err := PriceTransferFee(ctx, network.Node, policy, question.FeePolicy, gas, header)
	if err != nil {
		return nil, err
	}
	perGas := priced.LegacyGasPrice
	if perGas == nil {
		perGas = new(big.Int).Add(header.BaseFee, priced.MaxPriorityFeePerGas)
	}
	fee := new(big.Int).Mul(new(big.Int).SetUint64(gas), perGas)
	if network.OPStack {
		rollup, err := RollupFeeCeiling(ctx, LatestOracle(network.Node), network.Policy)
		if err != nil {
			return nil, err
		}
		fee.Add(fee, rollup)
	}
	return fee, nil
}
