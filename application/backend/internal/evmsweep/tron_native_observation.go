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

var (
	// ErrTronObservationNode reports that the node is not the network this
	// deployment expects, or answered something unusable.
	ErrTronObservationNode = errors.New("Tron sweep observation node identity is invalid")
	// ErrTronBalanceBehindLedger reports the one-sided cross-check failing: the
	// node's head balance is BELOW the balance our own canonical ledger already
	// confirmed. See the comment on that check for why that is never benign.
	ErrTronBalanceBehindLedger = errors.New(
		"Tron node head balance is below the confirmed canonical balance",
	)
)

// TronObservationNetwork binds one admitted database network to one
// provider/node pair, mirroring NativeObservationNetwork.
//
// It carries a runtime REFERENCE rather than a chain id. Tron has no chain id,
// and the reference is what chain_runtime_identities stores and what the policy
// layer keys on, so this is the value that can actually be checked against both
// the database and the node.
type TronObservationNetwork struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         TronSweepRPC
}

func NewTronObservationNetwork(
	blockchainID uuid.UUID,
	reference string,
	provider string,
	node TronSweepRPC,
) (TronObservationNetwork, error) {
	provider = strings.TrimSpace(provider)
	if blockchainID == uuid.Nil || nilInterface(node) ||
		!validObservationProvider(provider) {
		return TronObservationNetwork{}, errors.New("invalid Tron sweep observation network")
	}
	if !matchesPOSIX(TronProfile.ReferencePattern, reference) {
		return TronObservationNetwork{}, fmt.Errorf(
			"%q is not a Tron runtime reference", reference,
		)
	}
	return TronObservationNetwork{
		blockchainID: blockchainID, reference: reference,
		provider: provider, node: node,
	}, nil
}

// ObserveTronNativeBalance persists immutable, hash-bound TRX balance evidence.
//
// # Why this is not ObserveNativeBalance with a different node
//
// The durable half is identical and is reused verbatim: prepareNativeObservation
// and persistNativeObservation do all the locking, revalidation and insertion.
// Two things differ, and both are about what a Tron node can actually answer.
//
// 1. IDENTITY. ObserveNativeBalance compares eth_chainId against the configured
// chain id. Tron has no chain id; the equivalent is its CAIP-2 reference, the
// genesis block's hash prefix, which the node is asked for directly. That is a
// stronger check than a chain id, because it distinguishes forks that chose the
// same id.
//
// 2. THE BALANCE READ. This is the substantive difference. TRON NODES SERVE NO
// HISTORICAL STATE: there is no balanceAt(hash), so the node cannot answer "what
// was this balance at the confirmed block". The EVM path's whole premise -- that
// the confirmed-effects balance and the node balance are comparable because both
// are read at the same hash -- does not hold.
//
// What replaces it:
//
//   - confirmed_effects_balance_atomic stays AUTHORITATIVE and is what the plan
//     is built from. We compute it from our own chain_effects at the confirmed
//     block, so it is hash-bound -- by us rather than by the node.
//   - node_balance_atomic becomes a ONE-SIDED cross-check at head. Because the
//     address lane mutex means nothing else spends from a deposit address, the
//     head balance can only be >= the confirmed balance: later deposits may have
//     arrived, nothing can have left. A head balance BELOW the confirmed balance
//     means the node is behind, on a fork, or funds left by a path we do not
//     control, and planning must refuse.
//
// The row that lands is therefore honest about what each number means. The
// alternative -- passing the reference hash to a node that ignores it -- would
// write an observation claiming a hash binding it does not have, and that row is
// immutable evidence a plan is then built on.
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
	// The family is checked as well as the network. Without it, a Tron worker
	// pointed at an EVM item would read an EVM address with a Tron node, which
	// returns "no such account" -- indistinguishable from an unfunded address, so
	// the sweep would silently skip a funded wallet.
	if claim.Session.BlockchainID != network.blockchainID ||
		claim.Namespace != TronProfile.Namespace {
		return models.EVMSweepBalanceObservation{}, false, ErrTronObservationNode
	}
	// And the item must carry no EIP-155 fence, which the schema also enforces.
	// Checking it here too means a mis-derived fence is caught before a node call
	// rather than at INSERT.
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
	// The one-sided cross-check. It is an inequality, not an equality, and that
	// asymmetry is the whole design: the two numbers are read at different
	// points in the chain's history, so requiring them equal would fail on every
	// deposit that arrived after the confirmed block.
	//
	// Refusing rather than clamping matters. A head balance below the confirmed
	// balance means our ledger believes in money the chain does not show, and
	// planning a sweep from that state would build a transfer the chain rejects
	// -- after a fee hold has already been taken against the project.
	if !tronHeadBalanceIsConsistent(headBalance, claim.ConfirmedAtomic) {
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

// tronHeadBalanceIsConsistent reports whether a head balance can legitimately
// coexist with a confirmed canonical balance.
//
// It is a named function rather than an inline Cmp because the rule is a
// one-sided inequality and that is easy to "tidy" into an equality by someone who
// expects the EVM path's semantics. An equality would fail on every deposit that
// arrived after the confirmed block, i.e. constantly, and the natural next fix
// would be to drop the check entirely.
//
// A nil confirmed balance is inconsistent, not "zero". Zero is a real balance the
// ledger can confirm; nil means it was never computed, and treating those the
// same would let an unprojected item pass the gate.
func tronHeadBalanceIsConsistent(head, confirmed *big.Int) bool {
	if head == nil || confirmed == nil {
		return false
	}
	if head.Sign() < 0 || confirmed.Sign() < 0 {
		return false
	}
	// Head may exceed confirmed -- later deposits -- but never fall short of it,
	// because the address lane mutex means nothing else spends from this address.
	return head.Cmp(confirmed) >= 0
}
