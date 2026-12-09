package bitcoinoutbound

import (
	"context"
	"errors"
	"math/big"
	"slices"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
)

var errNoPayoutLane = errors.New("no Bitcoin payout lane runs this network")

// A payout's network fee at the node's estimatesmartfee rate, as this cycle's gate prices it, times its size: the
// destination's output, one treasury coin and the change back. Nothing is signed, held or written.
// shortcut: one coin; a payout whose amount takes more coins pays one input's size more for each.
func (w *Worker) EstimatePayoutFee(ctx context.Context, question outbound.FeeQuestion) (*big.Int, error) {
	if w == nil || w.fees == nil || !slices.Contains(w.config.NetworkIDs, question.NetworkID) {
		return nil, errNoPayoutLane
	}
	rate, err := w.fees.FeeRate(ctx)
	if err != nil {
		return nil, err
	}
	return big.NewInt(rate * (fixedVBytes + w.inputVBytes + w.changeVBytes)), nil
}
