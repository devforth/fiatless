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

// XRPLObservationNetwork binds one admitted database network to one
// provider/node pair, mirroring TronObservationNetwork.
//
// It carries a runtime REFERENCE rather than a chain id, because XRPL has no
// chain id: its CAIP-2 reference is the network ordinal, which
// chain_runtime_identities stores and the policy layer keys on.
type XRPLObservationNetwork struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         XRPLSweepRPC
}

func NewXRPLObservationNetwork(
	blockchainID uuid.UUID,
	reference string,
	provider string,
	node XRPLSweepRPC,
) (XRPLObservationNetwork, error) {
	provider = strings.TrimSpace(provider)
	if blockchainID == uuid.Nil || nilInterface(node) ||
		!validObservationProvider(provider) {
		return XRPLObservationNetwork{}, errors.New(
			"invalid XRPL sweep observation network",
		)
	}
	if !matchesPOSIX(XRPLProfile.ReferencePattern, reference) {
		return XRPLObservationNetwork{}, fmt.Errorf(
			"%q is not an XRPL runtime reference", reference,
		)
	}
	return XRPLObservationNetwork{
		blockchainID: blockchainID, reference: reference,
		provider: provider, node: node,
	}, nil
}

// XRPLObservedAccount is one balance observation together with the reserve
// evidence recorded beside it.
//
// The two travel as one value because they are one reading. A caller that had
// the observation id and went looking for the reserve separately could get a
// reserve from a different moment, which is exactly the number this lane must
// not get wrong.
type XRPLObservedAccount struct {
	Observation models.EVMSweepBalanceObservation
	// ReserveDrops is what the ledger will not let this account spend below,
	// read back from the database's own GENERATED column rather than from the
	// value this process computed. If the two ever disagreed, the database's is
	// the one migration 103's guard compares a plan against.
	ReserveDrops int64
	// Sequence and ValidatedLedger are carried forward to signing. They are read
	// again there, under the lane lock, because a sequence read minutes earlier
	// may have been consumed; these are here so a caller can see what the
	// observation stood on.
	Sequence        uint32
	ValidatedLedger uint32
	Replayed        bool
}

// ObserveXRPLNativeBalance persists immutable XRP balance evidence and the
// account reserve that bounds what may be swept from it.
//
// # What is shared and what is not
//
// The durable half is reused verbatim -- prepareNativeObservation locks and
// revalidates, persistNativeObservation inserts -- so the four families cannot
// drift on what an observation row means. Three things differ:
//
//  1. IDENTITY is the network ordinal server_info reports, asked of the node
//     directly. XRPL has no chain id.
//
//  2. THE BALANCE IS READ AT THE VALIDATED LEDGER, not at the observation's own
//     canonical hash. rippled serves no historical account state through
//     account_info here, so the EVM premise -- that the two figures are
//     comparable because both are read at one hash -- does not hold. What
//     replaces it is Tron's model: confirmed_effects_balance_atomic stays
//     AUTHORITATIVE and hash-bound by us, and the node figure is a ONE-SIDED
//     cross-check.
//
//  3. THE RESERVE IS RECORDED, in the same transaction, pinned to this exact
//     observation. It is the number the planner turns into retain and the
//     database refuses a plan without. It is immutable for the same reason the
//     observation is: a plan replay that recomputed it from a moving per-account
//     table would derive a different retain than the plan it is replaying and
//     refuse its own committed evidence as a conflict.
//
// # Why a growing reserve is a refusal rather than an update
//
// On a replay the persisted reserve wins, because the plan built against it is
// immutable. That is safe while the reserve only ever falls -- a released trust
// line, a lowered network parameter -- and unsafe in the other direction: an
// account that acquired an object since has a HIGHER reserve than the plan
// retains, and honouring the plan would breach it. So a fresh reading above the
// persisted one is ErrXRPLReserveGrew and the item is left for the next round,
// which observes afresh.
func (s *Store) ObserveXRPLNativeBalance(
	ctx context.Context,
	itemID uuid.UUID,
	network XRPLObservationNetwork,
) (XRPLObservedAccount, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		network.blockchainID == uuid.Nil || nilInterface(network.node) ||
		!validObservationProvider(network.provider) {
		return XRPLObservedAccount{},
			errors.New("invalid XRPL sweep native balance observation request")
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
		return XRPLObservedAccount{}, err
	}
	// The FAMILY is checked as well as the network. Without it an XRPL worker
	// pointed at an EVM item would ask an XRPL node about a 0x address, which
	// answers "actNotFound" -- indistinguishable from an unfunded wallet, so the
	// sweep would silently skip a funded one.
	if claim.Session.BlockchainID != network.blockchainID ||
		claim.Namespace != XRPLProfile.Namespace {
		return XRPLObservedAccount{}, ErrXRPLObservationNode
	}
	// And the item must carry no EIP-155 fence, which the schema also enforces.
	// Checking it here means a mis-derived fence is caught before a node call
	// rather than at INSERT.
	if claim.ChainID != 0 {
		return XRPLObservedAccount{}, ErrXRPLObservationNode
	}
	if !XRPLProfile.canonicalStoredAddress(claim.SourceAddress) {
		return XRPLObservedAccount{}, ErrXRPLObservationNode
	}

	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return XRPLObservedAccount{}, err
	}
	if observedReference != network.reference {
		return XRPLObservedAccount{}, ErrXRPLObservationNode
	}

	reading, err := network.node.AccountAtValidatedLedger(ctx, claim.SourceAddress)
	if err != nil {
		return XRPLObservedAccount{}, err
	}
	headBalance := big.NewInt(reading.BalanceDrops)
	if !validObservedAtomic(headBalance) {
		return XRPLObservedAccount{}, ErrXRPLObservationNode
	}
	// The one-sided cross-check, in the same direction Tron uses and for the same
	// reason: the address lane mutex means nothing but this lane spends from a
	// deposit address, so the validated balance may only be at or above the
	// confirmed one. Later deposits may have arrived; nothing can have left.
	if !xrplHeadBalanceIsConsistent(headBalance, claim.ConfirmedAtomic) {
		return XRPLObservedAccount{}, ErrXRPLBalanceBehindLedger
	}

	var observed XRPLObservedAccount
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		persisted, wasReplay, err := s.persistNativeObservation(
			tx, claim, network.provider, headBalance,
		)
		if err != nil {
			return err
		}
		reserveDrops, err := persistXRPLObservedReserve(
			tx, persisted, claim, reading,
		)
		if err != nil {
			return err
		}
		observed = XRPLObservedAccount{
			Observation:     persisted,
			ReserveDrops:    reserveDrops,
			Sequence:        reading.Sequence,
			ValidatedLedger: reading.ValidatedLedger,
			Replayed:        wasReplay,
		}
		return nil
	})
	if err != nil {
		return XRPLObservedAccount{}, err
	}
	return observed, nil
}

// persistXRPLObservedReserve writes the reserve evidence for one observation and
// returns the total the DATABASE computed.
//
// The total is read back rather than returned from the input, and that is the
// point of the generated column: the planner's retain is built from this number
// and migration 103's trigger compares a plan against the same number, so a Go
// arithmetic slip cannot make the two disagree.
func persistXRPLObservedReserve(
	tx *gorm.DB,
	observation models.EVMSweepBalanceObservation,
	claim nativeObservationClaim,
	reading XRPLAccountReading,
) (int64, error) {
	if observation.ID == uuid.Nil || observation.EVMSweepItemID != claim.ItemID {
		return 0, ErrXRPLObservationNode
	}
	if err := reading.valid(); err != nil {
		return 0, err
	}
	if int64(reading.ValidatedLedger) > xrplMaxLedgerIndex {
		return 0, ErrXRPLObservationNode
	}
	// ON CONFLICT DO NOTHING, never DO UPDATE. The row is immutable evidence and
	// the table's own trigger would refuse an UPDATE anyway; making the intent
	// explicit here means a replay reads the committed reserve instead of racing
	// to overwrite it.
	insert := tx.Exec(`
		INSERT INTO xrpl_sweep_account_reserves (
			balance_observation_id, evm_sweep_item_id, blockchain_id, account_address,
			xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops,
			observed_ledger, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, clock_timestamp())
		ON CONFLICT (balance_observation_id) DO NOTHING
	`, observation.ID, claim.ItemID, claim.Session.BlockchainID, claim.SourceAddress,
		reading.BalanceDrops, reading.OwnerCount,
		reading.ReserveBaseDrops, reading.ReserveIncrementDrops,
		int64(reading.ValidatedLedger))
	if insert.Error != nil {
		return 0, fmt.Errorf("persist the XRPL sweep account reserve: %w", insert.Error)
	}

	var row struct {
		Account      string `gorm:"column:account_address"`
		ReserveDrops int64  `gorm:"column:reserve_drops"`
	}
	result := tx.Raw(`
		SELECT account_address, reserve_drops
		  FROM xrpl_sweep_account_reserves
		 WHERE balance_observation_id = ?
		   AND evm_sweep_item_id = ?
		   AND blockchain_id = ?
		 FOR SHARE
	`, observation.ID, claim.ItemID, claim.Session.BlockchainID).Scan(&row)
	if result.Error != nil {
		return 0, fmt.Errorf("load the XRPL sweep account reserve: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.ReserveDrops <= 0 {
		return 0, ErrXRPLReserveUnobserved
	}
	// Compared EXACTLY: base58check is case-significant, so folding either side
	// would let a reserve recorded for one account bound a sweep of another.
	if row.Account != claim.SourceAddress {
		return 0, ErrXRPLObservationNode
	}
	// The replay direction that is unsafe. See ObserveXRPLNativeBalance.
	if reading.ReserveDrops() > row.ReserveDrops {
		return 0, fmt.Errorf(
			"%w: %s now owes %d drops of reserve but its observation recorded %d",
			ErrXRPLReserveGrew, claim.SourceAddress,
			reading.ReserveDrops(), row.ReserveDrops,
		)
	}
	return row.ReserveDrops, nil
}

// loadXRPLObservedReserve reads the committed reserve evidence for one
// observation.
//
// It fails closed when there is no row. "We never observed a reserve" and "this
// account has no reserve" are different facts and only one of them is a reason
// to sweep, which is why this returns an error rather than zero -- a zero would
// flow into xrplRetainDrops and be refused there too, but one layer later and
// naming the wrong thing.
func loadXRPLObservedReserve(
	tx *gorm.DB,
	observationID uuid.UUID,
	itemID uuid.UUID,
	blockchainID uuid.UUID,
	sourceAddress string,
) (int64, error) {
	var row struct {
		Account      string `gorm:"column:account_address"`
		ReserveDrops int64  `gorm:"column:reserve_drops"`
	}
	result := tx.Raw(`
		SELECT account_address, reserve_drops
		  FROM xrpl_sweep_account_reserves
		 WHERE balance_observation_id = ?
		   AND evm_sweep_item_id = ?
		   AND blockchain_id = ?
		 FOR SHARE
	`, observationID, itemID, blockchainID).Scan(&row)
	if result.Error != nil {
		return 0, fmt.Errorf("load the XRPL sweep account reserve: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.ReserveDrops <= 0 {
		return 0, fmt.Errorf(
			"%w: no reserve evidence for XRPL sweep observation %s",
			ErrXRPLReserveUnobserved, observationID,
		)
	}
	if row.Account != sourceAddress {
		return 0, fmt.Errorf(
			"%w: the reserve for observation %s belongs to %s, not %s",
			ErrXRPLObservationNode, observationID, row.Account, sourceAddress,
		)
	}
	return row.ReserveDrops, nil
}

// xrplHeadBalanceIsConsistent reports whether a validated balance can
// legitimately coexist with a confirmed canonical balance.
//
// It is the same one-sided rule tronHeadBalanceIsConsistent states, and it is
// written separately rather than shared so the reasoning travels with the chain
// it applies to. On XRPL the deposit account pays its own fee, so a previous
// attempt's burn CAN legitimately reduce it -- but only against a confirmed
// balance our own ledger has already reduced too, because the fee is a
// chain_effect like any other. The inequality therefore still holds in the same
// direction, and a validated balance below the confirmed one means the node is
// behind, on a fork, or money left by a path we do not control.
//
// A nil confirmed balance is inconsistent, not "zero". Zero is a real balance
// the ledger can confirm; nil means it was never computed.
func xrplHeadBalanceIsConsistent(head, confirmed *big.Int) bool {
	if head == nil || confirmed == nil {
		return false
	}
	if head.Sign() < 0 || confirmed.Sign() < 0 {
		return false
	}
	return head.Cmp(confirmed) >= 0
}
