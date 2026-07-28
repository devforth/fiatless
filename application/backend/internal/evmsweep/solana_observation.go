package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SolanaObservationNetwork binds one admitted database network to one
// provider/node pair, mirroring TronObservationNetwork.
//
// It carries a runtime REFERENCE rather than a chain id, because Solana has no
// chain id: its CAIP-2 reference is the genesis hash prefix, which is what
// chain_runtime_identities stores and what the policy layer keys on.
type SolanaObservationNetwork struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         SolanaSweepRPC
}

func NewSolanaObservationNetwork(
	blockchainID uuid.UUID,
	reference string,
	provider string,
	node SolanaSweepRPC,
) (SolanaObservationNetwork, error) {
	provider = strings.TrimSpace(provider)
	if blockchainID == uuid.Nil || nilInterface(node) ||
		!validObservationProvider(provider) {
		return SolanaObservationNetwork{}, errors.New(
			"invalid Solana sweep observation network",
		)
	}
	if !matchesPOSIX(SolanaProfile.ReferencePattern, reference) {
		return SolanaObservationNetwork{}, fmt.Errorf(
			"%q is not a Solana runtime reference", reference,
		)
	}
	return SolanaObservationNetwork{
		blockchainID: blockchainID, reference: reference,
		provider: provider, node: node,
	}, nil
}

// ObserveSolanaNativeBalance persists immutable SOL balance evidence.
//
// # What is shared and what is not
//
// The durable half is reused verbatim — prepareNativeObservation locks and
// revalidates, persistNativeObservation inserts — so the three families cannot
// drift on what an observation row means. Two things differ, and both are forced
// by what this cluster can answer:
//
//  1. IDENTITY is the CAIP-2 genesis-hash prefix rather than eth_chainId, asked
//     of the node directly. Solana has no chain id.
//
//  2. THE BALANCE IS READ AT HEAD, not at the confirmed hash. The RPC this
//     deployment uses serves no historical account state, so the EVM premise —
//     that the confirmed-effects balance and the node balance are comparable
//     because both are read at one hash — does not hold. What replaces it is
//     Tron's model: confirmed_effects_balance_atomic stays AUTHORITATIVE and is
//     computed from our own chain_effects at the confirmed block, and the node
//     figure is a ONE-SIDED cross-check at head.
//
// The one-sided rule is if anything stronger here than on Tron. There, a native
// balance can legitimately FALL between the confirmed block and head, because a
// previous sweep attempt's fee came out of it. On Solana the fee payer is the
// treasury, so nothing this system does ever reduces a deposit address's SOL —
// a head balance below the confirmed one means the node is behind, on a fork, or
// money left by a path we do not control, and planning must refuse.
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
	// The FAMILY is checked as well as the network. Without it a Solana worker
	// pointed at an EVM item would ask a Solana node about a 0x address, which
	// answers "no such account" — indistinguishable from an unfunded wallet, so
	// the sweep would silently skip a funded one.
	if claim.Session.BlockchainID != network.blockchainID ||
		claim.Namespace != SolanaProfile.Namespace {
		return models.EVMSweepBalanceObservation{}, false, ErrSolanaObservationNode
	}
	// And the item must carry no EIP-155 fence, which the schema also enforces.
	// Checking it here means a mis-derived fence is caught before a node call
	// rather than at INSERT.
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
	if !solanaHeadBalanceIsConsistent(headBalance, claim.ConfirmedAtomic) {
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
// consolidation plan is built from.
//
// # Why the native balance is still read
//
// It is not used to fund anything: the treasury pays the fee and the rent, so an
// SPL consolidation never needs the deposit address to hold a lamport. It is
// read because evm_sweep_erc20_balance_observations records both figures and a
// row that invented one would be immutable evidence of a balance nobody
// observed. It is honest evidence and nothing more, and the planner deliberately
// does not subtract anything from it.
//
// # Why the source's token account is inspected
//
// SPLBalanceAtHead refuses a derived address occupied by something this lane may
// not transfer from — a Token-2022 account, a different mint, a different owner,
// an uninitialised or FROZEN one. A frozen source is the sharp case: the cluster
// refuses the transfer, so planning one would spend a blockhash window and a fee
// to learn what the node already said.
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
	// The mint goes through the SAME canonical-address gate as the wallet. A
	// mint is a pubkey like any other, and admitting a burn address or a
	// '1'-padded system constant there would derive a token account nobody owns.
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

	// (owner, mint), NOT (mint, owner). An SPL balance is held by an ACCOUNT
	// derived from the pair, and reversing the two derives an address that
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
	if !solanaHeadBalanceIsConsistent(tokenBalance, claim.ConfirmedTokenAtomic) {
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
