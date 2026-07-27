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
// sweep plan is built from.
//
// The durable half is reused verbatim -- prepareERC20Observation locks and
// revalidates, persistERC20Observation inserts -- so the two families cannot
// drift on what an observation row means. Two things differ, both forced by what
// a Tron node can answer, and both identical in shape to the native path:
//
//  1. IDENTITY is the CAIP-2 reference rather than eth_chainId, asked of the
//     node directly. Tron has no chain id.
//
//  2. BOTH BALANCES ARE READ AT HEAD, not at the confirmed hash, because Tron
//     nodes serve no historical state. confirmed_*_balance_atomic stays
//     authoritative and is computed from our own chain_effects at the confirmed
//     block; the node numbers are a one-sided cross-check.
//
// The one-sided rule is applied to the TOKEN balance and NOT to the native
// balance, and that asymmetry is deliberate. Nothing can move the token out of a
// deposit address except this lane, which holds the address lane lock -- so the
// head token balance can only be at or above the confirmed one. Native TRX is
// different: a gas top-up from the treasury RAISES it between the confirmed
// block and head, and a previous sweep attempt's fee LOWERS it. Requiring the
// native balance to be at or above the confirmed one would fail on exactly the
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
	// The family is checked as well as the network. A Tron worker pointed at an
	// EVM item would ask a Tron node about a 0x address, which answers "no such
	// account" -- indistinguishable from an empty wallet, so the sweep would
	// silently skip a funded one.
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

	// The signature is (contract, holder), NOT (holder, contract). These were
	// passed the wrong way round, so every observation asked the node for the
	// balance the token contract holds in a contract deployed at the deposit
	// address -- a question with no meaningful answer.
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
	// The token cross-check, one-sided. See the doc comment for why this applies
	// to the token and not to native TRX.
	if !tronHeadBalanceIsConsistent(tokenBalance, claim.ConfirmedTokenAtomic) {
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
