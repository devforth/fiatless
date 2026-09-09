package evmsweep

import (
	"context"
	"errors"
	"math/big"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// ErrTronTRC20ObservationNode reports a node that is not the expected network,
// or that answered something a plan cannot be built from.
var ErrTronTRC20ObservationNode = errors.New(
	"Tron TRC-20 sweep observation node identity is invalid",
)

// ObserveTronTRC20Balances persists the token and native-gas ceilings a TRC-20
// sweep plan is built from. The body is observeReferenceTokenBalances, shared
// with Solana SPL; identity is the CAIP-2 reference, and both balances are read
// at head because Tron nodes serve no historical state.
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
