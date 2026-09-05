package evmsweep

import (
	"context"
	"errors"
	"math/big"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrTronTRC20ObservationNode reports a node that is not the expected network,
// or that answered something a plan cannot be built from.
var ErrTronTRC20ObservationNode = errors.New(
	"Tron TRC-20 sweep observation node identity is invalid",
)

// ObserveTronTRC20Balances persists the token and native-gas ceilings a TRC-20
// sweep plan is built from. prepareERC20Observation and persistERC20Observation
// are shared; identity is the CAIP-2 reference, and both balances are read at
// head because Tron nodes serve no historical state, with the confirmed_*
// columns authoritative. The one-sided cross-check applies to the token balance
// only: nothing but this lane moves the token, but native TRX rises with a
// treasury top-up and falls with an earlier attempt's fee, which is exactly the
// case this plan exists to handle.
func (s *Store) ObserveTronTRC20Balances(
	ctx context.Context,
	itemID uuid.UUID,
	network TronObservationNetwork,
) (models.EVMSweepERC20BalanceObservation, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		network.blockchainID == uuid.Nil || nilInterface(network.node) ||
		!validObservationProvider(network.provider) {
		return models.EVMSweepERC20BalanceObservation{}, false,
			errors.New("invalid Tron TRC-20 balance observation request")
	}

	var claim erc20ObservationClaim
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		prepared, err := s.prepareERC20Observation(tx, itemID)
		if err != nil {
			return err
		}
		claim = prepared
		return nil
	})
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	// The family is checked too: a Tron node asked about a 0x address answers
	// "no such account", indistinguishable from an empty wallet.
	if claim.Session.BlockchainID != network.blockchainID || claim.ChainID != 0 {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrTronTRC20ObservationNode
	}
	if !TronProfile.canonicalStoredAddress(claim.SourceAddress) ||
		!TronProfile.canonicalStoredAddress(claim.TokenContractAddress) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrTronTRC20ObservationNode
	}

	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if observedReference != network.reference {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrTronTRC20ObservationNode
	}

	// The signature is (contract, holder).
	tokenBalance, err := network.node.TRC20BalanceAtHead(
		ctx, claim.TokenContractAddress, claim.SourceAddress,
	)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if !validObservedAtomic(tokenBalance) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrTronTRC20ObservationNode
	}
	tokenBalance = new(big.Int).Set(tokenBalance)
	// One-sided, token only; see the doc comment.
	if !headBalanceIsConsistent(tokenBalance, claim.ConfirmedTokenAtomic) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrTronBalanceBehindLedger
	}

	nativeBalance, err := network.node.AccountBalanceAtHead(ctx, claim.SourceAddress)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if !validObservedAtomic(nativeBalance) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrTronTRC20ObservationNode
	}
	nativeBalance = new(big.Int).Set(nativeBalance)

	var observation models.EVMSweepERC20BalanceObservation
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		persisted, wasReplay, err := s.persistERC20Observation(
			tx, claim, network.provider, tokenBalance, nativeBalance,
		)
		if err != nil {
			return err
		}
		observation, replayed = persisted, wasReplay
		return nil
	})
	return observation, replayed, err
}
