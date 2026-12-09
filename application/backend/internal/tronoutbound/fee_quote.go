package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"slices"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
)

var errNoPayoutLane = errors.New("no Tron payout lane runs this network")

// A payout's network fee at today's prices, as its send pays it: the bandwidth its bytes burn and, for a TRC-20, the
// energy its simulation from the treasury uses (simulateTokenTransfer's call). Nothing is signed, held or written.
// shortcut: no staked bandwidth or energy is subtracted, and a TRX payout that activates its recipient pays 1 TRX more.
func (w *Worker) EstimatePayoutFee(ctx context.Context, question outbound.FeeQuestion) (*big.Int, error) {
	if w == nil || w.signer == nil || question.Amount == nil || !slices.Contains(w.config.NetworkIDs, question.NetworkID) {
		return nil, errNoPayoutLane
	}
	prices, err := w.node.FeePricesAtHead(ctx)
	if err != nil {
		return nil, err
	}
	if question.Standard != models.AssetStandardTronTRC20 {
		return bandwidth(NativeTransferBandwidthBytes, prices), nil
	}
	data, err := TRC20TransferData(question.Destination, question.Amount)
	if err != nil {
		return nil, err
	}
	energy, err := w.node.SimulateTRC20Transfer(ctx, w.signer.Address(),
		outbound.IdentityField(question.Identity, "contract_address"), data)
	if err != nil {
		return nil, err
	}
	fee := new(big.Int).Mul(big.NewInt(energy.Used), big.NewInt(prices.EnergyPerUnit))
	return fee.Add(fee, bandwidth(TRC20TransferBandwidthBytes, prices)), nil
}
