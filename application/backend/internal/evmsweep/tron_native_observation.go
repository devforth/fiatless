package evmsweep

import (
	"context"
	"errors"
	"math/big"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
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
// prepareNativeObservation and persistNativeObservation are shared with EVM;
// identity is the CAIP-2 genesis-hash prefix, and the balance is read at head
// because Tron nodes serve no historical state. confirmed_effects_balance_atomic
// stays authoritative, computed from our own chain_effects at the confirmed
// block; node_balance_atomic is a one-sided cross-check, because the address
// lane mutex means nothing else spends from a deposit address. A head balance
// below the confirmed one means a node behind, a fork, or money moved by a path
// we do not control, and planning must refuse.
func (s *Store) ObserveTronNativeBalance(
	ctx context.Context,
	itemID uuid.UUID,
	network TronObservationNetwork,
) (models.EVMSweepBalanceObservation, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		network.blockchainID == uuid.Nil || nilInterface(network.node) ||
		!validObservationProvider(network.provider) {
		return models.EVMSweepBalanceObservation{}, false,
			errors.New("invalid Tron sweep native balance observation request")
	}

	var claim nativeObservationClaim
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		prepared, err := s.prepareNativeObservation(tx, itemID)
		if err != nil {
			return err
		}
		claim = prepared
		return nil
	})
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	// The family is checked too: a Tron node asked about an EVM address answers
	// "no such account", indistinguishable from an unfunded wallet.
	if claim.Session.BlockchainID != network.blockchainID ||
		claim.Namespace != TronProfile.Namespace {
		return models.EVMSweepBalanceObservation{}, false, ErrTronObservationNode
	}
	// No EIP-155 fence; caught here before a node call rather than at INSERT.
	if claim.ChainID != 0 {
		return models.EVMSweepBalanceObservation{}, false, ErrTronObservationNode
	}
	if !TronProfile.validAddress(claim.SourceAddress) {
		return models.EVMSweepBalanceObservation{}, false, ErrTronObservationNode
	}

	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	if observedReference != network.reference {
		return models.EVMSweepBalanceObservation{}, false, ErrTronObservationNode
	}

	headBalance, err := network.node.AccountBalanceAtHead(ctx, claim.SourceAddress)
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	if headBalance == nil || headBalance.Sign() < 0 || headBalance.BitLen() > 256 {
		return models.EVMSweepBalanceObservation{}, false, ErrTronObservationNode
	}
	headBalance = new(big.Int).Set(headBalance)
	// One-sided: the two numbers are read at different points in the chain's
	// history, so equality would fail on every deposit after the confirmed
	// block. Refusing, not clamping: a lower head balance means our ledger
	// believes in money the chain does not show.
	if !headBalanceIsConsistent(headBalance, claim.ConfirmedAtomic) {
		return models.EVMSweepBalanceObservation{}, false, ErrTronBalanceBehindLedger
	}

	var observation models.EVMSweepBalanceObservation
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		persisted, wasReplay, err := s.persistNativeObservation(
			tx, claim, network.provider, headBalance,
		)
		if err != nil {
			return err
		}
		observation, replayed = persisted, wasReplay
		return nil
	})
	return observation, replayed, err
}
