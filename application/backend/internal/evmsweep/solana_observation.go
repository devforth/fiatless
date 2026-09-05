package evmsweep

import (
	"context"
	"errors"
	"math/big"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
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

// ObserveSolanaNativeBalance persists immutable SOL balance evidence.
// prepareNativeObservation and persistNativeObservation are shared; identity is
// the CAIP-2 genesis-hash prefix, and the balance is read at head because the
// RPC serves no historical state. confirmed_effects_balance_atomic stays
// authoritative and the node figure is a one-sided cross-check: the treasury
// pays every fee, so nothing this system does reduces a deposit address's SOL,
// and a head balance below the confirmed one means a node behind, a fork, or
// money moved by a path we do not control.
func (s *Store) ObserveSolanaNativeBalance(
	ctx context.Context,
	itemID uuid.UUID,
	network SolanaObservationNetwork,
) (models.EVMSweepBalanceObservation, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		network.blockchainID == uuid.Nil || nilInterface(network.node) ||
		!validObservationProvider(network.provider) {
		return models.EVMSweepBalanceObservation{}, false,
			errors.New("invalid Solana sweep native balance observation request")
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
	// The family is checked too: a Solana node asked about a 0x address answers
	// "no such account", indistinguishable from an unfunded wallet.
	if claim.Session.BlockchainID != network.blockchainID ||
		claim.Namespace != SolanaProfile.Namespace {
		return models.EVMSweepBalanceObservation{}, false, ErrSolanaObservationNode
	}
	// No EIP-155 fence; caught here before a node call rather than at INSERT.
	if claim.ChainID != 0 {
		return models.EVMSweepBalanceObservation{}, false, ErrSolanaObservationNode
	}
	if !SolanaProfile.canonicalStoredAddress(claim.SourceAddress) {
		return models.EVMSweepBalanceObservation{}, false, ErrSolanaObservationNode
	}

	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	if observedReference != network.reference {
		return models.EVMSweepBalanceObservation{}, false, ErrSolanaObservationNode
	}

	headBalance, err := network.node.LamportBalanceAtHead(ctx, claim.SourceAddress)
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	if !validObservedAtomic(headBalance) {
		return models.EVMSweepBalanceObservation{}, false, ErrSolanaObservationNode
	}
	headBalance = new(big.Int).Set(headBalance)
	if !headBalanceIsConsistent(headBalance, claim.ConfirmedAtomic) {
		return models.EVMSweepBalanceObservation{}, false, ErrSolanaBalanceBehindLedger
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

// ObserveSolanaSPLBalances persists the token and native ceilings an SPL
// consolidation plan is built from. The native balance funds nothing (the
// treasury pays fee and rent) and is recorded only because the observation row
// carries both figures; the planner subtracts nothing from it. SPLBalanceAtHead
// refuses a source token account this lane may not transfer from, frozen
// included, before a blockhash window and a fee are spent on it.
func (s *Store) ObserveSolanaSPLBalances(
	ctx context.Context,
	itemID uuid.UUID,
	network SolanaObservationNetwork,
) (models.EVMSweepERC20BalanceObservation, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		network.blockchainID == uuid.Nil || nilInterface(network.node) ||
		!validObservationProvider(network.provider) {
		return models.EVMSweepERC20BalanceObservation{}, false,
			errors.New("invalid Solana SPL balance observation request")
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
	if claim.Session.BlockchainID != network.blockchainID || claim.ChainID != 0 {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrSolanaObservationNode
	}
	// The mint goes through the same canonical-address gate as the wallet.
	if !SolanaProfile.canonicalStoredAddress(claim.SourceAddress) ||
		!SolanaProfile.canonicalStoredAddress(claim.TokenContractAddress) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrSolanaObservationNode
	}

	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if observedReference != network.reference {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrSolanaObservationNode
	}

	// (owner, mint), not (mint, owner): reversed, it derives an address that
	// exists, holds nothing, and reads as an empty wallet.
	tokenBalance, err := network.node.SPLBalanceAtHead(
		ctx, claim.SourceAddress, claim.TokenContractAddress,
	)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if !validObservedAtomic(tokenBalance) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrSolanaObservationNode
	}
	tokenBalance = new(big.Int).Set(tokenBalance)
	if !headBalanceIsConsistent(tokenBalance, claim.ConfirmedTokenAtomic) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrSolanaBalanceBehindLedger
	}

	nativeBalance, err := network.node.LamportBalanceAtHead(ctx, claim.SourceAddress)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if !validObservedAtomic(nativeBalance) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrSolanaObservationNode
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
