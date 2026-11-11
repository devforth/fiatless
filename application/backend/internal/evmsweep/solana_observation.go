package evmsweep

import (
	"context"
	"math/big"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

type SolanaObservationNetwork = sweepReferenceObservationNetwork[SolanaSweepRPC]

func NewSolanaObservationNetwork(
	blockchainID uuid.UUID,
	reference string,
	provider string,
	node SolanaSweepRPC,
) (SolanaObservationNetwork, error) {
	return newSweepReferenceObservationNetwork(
		blockchainID, SolanaProfile, reference, provider, node,
	)
}

// The one-sided behind-ledger check is sound only because the treasury pays every fee.
func (s *Store) ObserveSolanaNativeBalance(
	ctx context.Context,
	itemID uuid.UUID,
	network SolanaObservationNetwork,
) (models.EVMSweepBalanceObservation, bool, error) {
	return observeReferenceNativeBalance(ctx, s, itemID, network,
		referenceNativeChain[SolanaSweepRPC]{
			profile:       SolanaProfile,
			validSource:   SolanaProfile.canonicalStoredAddress,
			balanceAtHead: SolanaSweepRPC.LamportBalanceAtHead,
			badRequest:    "invalid Solana sweep native balance observation request",
			nodeErr:       ErrSolanaObservationNode,
			behindErr:     ErrSolanaBalanceBehindLedger,
		})
}

func (s *Store) ObserveSolanaSPLBalances(
	ctx context.Context,
	itemID uuid.UUID,
	network SolanaObservationNetwork,
) (models.EVMSweepERC20BalanceObservation, bool, error) {
	return observeReferenceTokenBalances(ctx, s, itemID, network,
		referenceTokenChain[SolanaSweepRPC]{
			profile: SolanaProfile,
			tokenBalanceAtHead: func(
				ctx context.Context, node SolanaSweepRPC, wallet, token string,
			) (*big.Int, error) {
				// (owner, mint): reversed, it derives an empty account and reads as a zero balance.
				return node.SPLBalanceAtHead(ctx, wallet, token)
			},
			// Ingestion credits every token account the wallet owns; the sweep moves the associated one only.
			tokenBalanceHeld: func(ctx context.Context, node SolanaSweepRPC, wallet, token string) (*big.Int, error) {
				return node.SPLBalanceHeld(ctx, wallet, token)
			},
			nativeBalanceAtHead: SolanaSweepRPC.LamportBalanceAtHead,
			badRequest:          "invalid Solana SPL balance observation request",
			nodeErr:             ErrSolanaObservationNode,
			behindErr:           ErrSolanaBalanceBehindLedger,
		})
}
