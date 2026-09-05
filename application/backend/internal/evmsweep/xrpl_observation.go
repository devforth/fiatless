package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// XRPLObservationNetwork binds one admitted database network to one
// provider/node pair. It carries a runtime reference (the network ordinal)
// rather than a chain id; see sweepReferenceObservationNetwork.
type XRPLObservationNetwork = sweepReferenceObservationNetwork[XRPLSweepRPC]

func NewXRPLObservationNetwork(
	blockchainID uuid.UUID,
	reference string,
	provider string,
	node XRPLSweepRPC,
) (XRPLObservationNetwork, error) {
	return newSweepReferenceObservationNetwork(
		blockchainID, XRPLProfile, reference, provider, node,
	)
}

// XRPLObservedAccount is one balance observation with the reserve evidence
// recorded beside it; the two are one reading and travel as one value.
type XRPLObservedAccount struct {
	Observation models.EVMSweepBalanceObservation
	// ReserveDrops is the database's generated reserve_drops for this
	// observation, which is what enforce_xrpl_sweep_native_plan_reserve compares.
	ReserveDrops int64
	// Sequence and ValidatedLedger show what the observation stood on; signing
	// reads them again under the lane lock.
	Sequence        uint32
	ValidatedLedger uint32
	Replayed        bool
}

// ObserveXRPLNativeBalance persists immutable XRP balance evidence and the
// account reserve that bounds what may be swept from it. The durable half is
// shared (prepareNativeObservation, persistNativeObservation). Identity is the
// network ordinal asked of the node. The balance is read at the validated
// ledger, not the observation's canonical hash, so
// confirmed_effects_balance_atomic stays authoritative and the node figure is
// a one-sided cross-check. The reserve is recorded in the same transaction,
// pinned to this observation and immutable. On a replay the persisted reserve
// wins, which is safe only while the reserve falls; a fresh reading above it
// is ErrXRPLReserveGrew and the item waits for the next round.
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
	// The family is checked too: an XRPL node asked about a 0x address answers
	// actNotFound, indistinguishable from an unfunded wallet.
	if claim.Session.BlockchainID != network.blockchainID ||
		claim.Namespace != XRPLProfile.Namespace {
		return XRPLObservedAccount{}, ErrXRPLObservationNode
	}
	// No EIP-155 fence, caught here before a node call rather than at INSERT.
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
	// One-sided cross-check: only this lane spends from a deposit address, so
	// the validated balance may only be at or above the confirmed one.
	if !headBalanceIsConsistent(headBalance, claim.ConfirmedAtomic) {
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

// persistXRPLObservedReserve writes the reserve evidence for one observation
// and returns the total the database computed, so the planner's retain and the
// trigger's comparison cannot disagree.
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
	// ON CONFLICT DO NOTHING: the row is immutable evidence, and a replay reads
	// the committed reserve instead of racing to overwrite it.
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
	// Compared exactly: base58check is case-significant.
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
// observation. No row is an error, not zero: "never observed" and "no
// reserve" are different facts.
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
