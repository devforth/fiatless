package evmsweep

import (
	"context"
	"errors"
	"math/big"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

var ErrTronTRC20ObservationNode = errors.New(
	"Tron TRC-20 sweep observation node identity is invalid",
)

// Both balances are read at head: Tron nodes serve no historical state.
func (s *Store) ObserveTronTRC20Balances(
	ctx context.Context,
	itemID uuid.UUID,
	network TronObservationNetwork,
) (models.EVMSweepERC20BalanceObservation, bool, error) {
	return observeReferenceTokenBalances(ctx, s, itemID, network,
		referenceTokenChain[TronSweepRPC]{
			profile: TronProfile,
			tokenBalanceAtHead: func(
				ctx context.Context, node TronSweepRPC, wallet, token string,
			) (*big.Int, error) {
				// The constant-call signature is (contract, holder).
				return node.TRC20BalanceAtHead(ctx, token, wallet)
			},
			nativeBalanceAtHead: TronSweepRPC.AccountBalanceAtHead,
			badRequest:          "invalid Tron TRC-20 balance observation request",
			nodeErr:             ErrTronTRC20ObservationNode,
			behindErr:           ErrTronBalanceBehindLedger,
		})
}
