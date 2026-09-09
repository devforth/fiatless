package evmsweep

import (
	"context"
	"math/big"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// SolanaObservationNetwork binds one admitted database network to one
// provider/node pair. It carries a runtime reference rather than a chain id:
// Solana's CAIP-2 reference is the genesis hash prefix, which is what
// chain_runtime_identities stores. See sweepReferenceObservationNetwork.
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

// ObserveSolanaNativeBalance persists immutable SOL balance evidence. The body
// is observeReferenceNativeBalance, shared with Tron; identity is the CAIP-2
// genesis-hash prefix, and the balance is read at head because the RPC serves
// no historical state. The one-sided cross-check is sound here because the
// treasury pays every fee, so nothing this system does reduces a deposit
// address's SOL.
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

// ObserveSolanaSPLBalances persists the token and native ceilings an SPL
// consolidation plan is built from; the body is observeReferenceTokenBalances,
// shared with Tron TRC-20. The native balance funds nothing (the treasury pays
// fee and rent) and is recorded only because the observation row carries both
// figures; the planner subtracts nothing from it. SPLBalanceAtHead refuses a
// source token account this lane may not transfer from, frozen included, before
// a blockhash window and a fee are spent on it.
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
				// (owner, mint), not (mint, owner): reversed, it derives an
				// address that exists, holds nothing, and reads as an empty
				// wallet.
				return node.SPLBalanceAtHead(ctx, wallet, token)
			},
			nativeBalanceAtHead: SolanaSweepRPC.LamportBalanceAtHead,
			badRequest:          "invalid Solana SPL balance observation request",
			nodeErr:             ErrSolanaObservationNode,
			behindErr:           ErrSolanaBalanceBehindLedger,
		})
}
