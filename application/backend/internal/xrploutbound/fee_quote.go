package xrploutbound

import (
	"context"
	"errors"
	"math/big"
	"slices"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
)

var errNoPayoutLane = errors.New("no XRPL payout lane runs this network")

// A payout's network fee: the fixed fee in drops every payout of this lane signs. Nothing is signed, held or written.
func (w *Worker) EstimatePayoutFee(_ context.Context, question outbound.FeeQuestion) (*big.Int, error) {
	if w == nil || !slices.Contains(w.config.NetworkIDs, question.NetworkID) {
		return nil, errNoPayoutLane
	}
	return big.NewInt(w.config.FeeDrops), nil
}
