package solanaoutbound

import (
	"context"
	"errors"
	"math/big"
	"slices"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
)

var errNoPayoutLane = errors.New("no Solana payout lane runs this network")

// A payout's network fee: the lane's fixed fee and, for a token whose destination has no associated token account,
// the rent of the one the payout opens, as the node answers it. Nothing is signed, held or written.
func (w *Worker) EstimatePayoutFee(ctx context.Context, question outbound.FeeQuestion) (*big.Int, error) {
	if w == nil || !slices.Contains(w.config.NetworkIDs, question.NetworkID) {
		return nil, errNoPayoutLane
	}
	fee := big.NewInt(w.config.FeeLamports)
	if question.Standard != models.AssetStandardSolanaSPL && question.Standard != models.AssetStandardSolanaToken2022 {
		return fee, nil
	}
	rent, missing, err := w.node.DestinationAccountRent(ctx, question.Destination,
		outbound.IdentityField(question.Identity, "mint"))
	if err != nil {
		return nil, err
	}
	if missing {
		fee.Add(fee, big.NewInt(rent))
	}
	return fee, nil
}
