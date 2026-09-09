package evmsweep

import (
	"context"
	"errors"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

var (
	// ErrTronObservationNode reports that the node is not the network this
	// deployment expects, or answered something unusable.
	ErrTronObservationNode = errors.New("Tron sweep observation node identity is invalid")
	// ErrTronBalanceBehindLedger reports the node's head balance below what the
	// canonical ledger already confirmed; see headBalanceIsConsistent.
	ErrTronBalanceBehindLedger = errors.New(
		"Tron node head balance is below the confirmed canonical balance",
	)
)

// TronObservationNetwork binds one admitted database network to one
// provider/node pair. It carries a runtime reference rather than a chain id:
// Tron has none, and the reference is what chain_runtime_identities stores.
// See sweepReferenceObservationNetwork.
type TronObservationNetwork = sweepReferenceObservationNetwork[TronSweepRPC]

func NewTronObservationNetwork(
	blockchainID uuid.UUID,
	reference string,
	provider string,
	node TronSweepRPC,
) (TronObservationNetwork, error) {
	return newSweepReferenceObservationNetwork(blockchainID, TronProfile, reference, provider, node)
}

// ObserveTronNativeBalance persists immutable, hash-bound TRX balance evidence.
// The body is observeReferenceNativeBalance, shared with Solana; identity is
// the CAIP-2 genesis-hash prefix, and the balance is read at head because Tron
// nodes serve no historical state.
func (s *Store) ObserveTronNativeBalance(
	ctx context.Context,
	itemID uuid.UUID,
	network TronObservationNetwork,
) (models.EVMSweepBalanceObservation, bool, error) {
	return observeReferenceNativeBalance(ctx, s, itemID, network,
		referenceNativeChain[TronSweepRPC]{
			profile: TronProfile,
			// validAddress, not canonicalStoredAddress: see the field's comment.
			validSource:   TronProfile.validAddress,
			balanceAtHead: TronSweepRPC.AccountBalanceAtHead,
			badRequest:    "invalid Tron sweep native balance observation request",
			nodeErr:       ErrTronObservationNode,
			behindErr:     ErrTronBalanceBehindLedger,
		})
}
