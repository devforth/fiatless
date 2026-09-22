package evmsweep

import (
	"context"
	"errors"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

var (
	ErrTronObservationNode     = errors.New("Tron sweep observation node identity is invalid")
	ErrTronBalanceBehindLedger = errors.New(
		"Tron node head balance is below the confirmed canonical balance",
	)
)

type TronObservationNetwork = sweepReferenceObservationNetwork[TronSweepRPC]

func NewTronObservationNetwork(
	blockchainID uuid.UUID,
	reference string,
	provider string,
	node TronSweepRPC,
) (TronObservationNetwork, error) {
	return newSweepReferenceObservationNetwork(blockchainID, TronProfile, reference, provider, node)
}

// Read at head: Tron nodes serve no historical state.
func (s *Store) ObserveTronNativeBalance(
	ctx context.Context,
	itemID uuid.UUID,
	network TronObservationNetwork,
) (models.EVMSweepBalanceObservation, bool, error) {
	return observeReferenceNativeBalance(ctx, s, itemID, network,
		referenceNativeChain[TronSweepRPC]{
			profile:       TronProfile,
			validSource:   TronProfile.validAddress,
			balanceAtHead: TronSweepRPC.AccountBalanceAtHead,
			badRequest:    "invalid Tron sweep native balance observation request",
			nodeErr:       ErrTronObservationNode,
			behindErr:     ErrTronBalanceBehindLedger,
		})
}
