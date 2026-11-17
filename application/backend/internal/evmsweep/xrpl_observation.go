package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"fiatless/internal/models"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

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

type XRPLObservedAccount struct {
	Observation  models.EVMSweepBalanceObservation
	ReserveDrops int64
	// Informational: signing re-reads both under the lane lock.
	Sequence        uint32
	ValidatedLedger uint32
	Replayed        bool
	// The network's, from the same read: the least a payment to an account that does not exist yet must carry.
	BaseReserveDrops int64
}

// On replay the persisted reserve wins, safe only while it falls; a grown reserve waits a round.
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
	// Family checked too: asked about a 0x address, rippled answers actNotFound, like an unfunded wallet.
	if claim.Session.BlockchainID != network.blockchainID ||
		claim.Namespace != XRPLProfile.Namespace {
		return XRPLObservedAccount{}, ErrXRPLObservationNode
	}
	if claim.ChainID != 0 {
		return XRPLObservedAccount{}, ErrXRPLObservationNode
	}
	if !XRPLProfile.canonicalStoredAddress(claim.SourceAddress) {
		return XRPLObservedAccount{}, ErrXRPLObservationNode
	}

	if err := onceABurst(ctx, network.blockchainID, func() error {
		observedReference, err := network.node.NetworkReference(ctx)
		if err != nil {
			return err
		}
		if observedReference != network.reference {
			return ErrXRPLObservationNode
		}
		return nil
	}); err != nil {
		return XRPLObservedAccount{}, err
	}

	reading, err := network.node.AccountAtValidatedLedger(ctx, claim.SourceAddress)
	if errors.Is(err, xrploutbound.ErrAccountNotFound) {
		return XRPLObservedAccount{}, s.skipUnfundedXRPLItem(ctx, claim)
	}
	if err != nil {
		return XRPLObservedAccount{}, err
	}
	headBalance := big.NewInt(reading.BalanceDrops)
	if !validObservedAtomic(headBalance) {
		return XRPLObservedAccount{}, ErrXRPLObservationNode
	}
	// One-sided: only this lane spends from a deposit address, so the node's balance may only be higher.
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
			Observation:      persisted,
			ReserveDrops:     reserveDrops,
			Sequence:         reading.Sequence,
			ValidatedLedger:  reading.ValidatedLedger,
			Replayed:         wasReplay,
			BaseReserveDrops: reading.ReserveBaseDrops,
		}
		return nil
	})
	if err != nil {
		return XRPLObservedAccount{}, err
	}
	return observed, nil
}

// An address nobody funded yet (actNotFound) holds nothing: skipped like any zero balance, never retried as an error.
func (s *Store) skipUnfundedXRPLItem(ctx context.Context, claim nativeObservationClaim) error {
	// One-sided like a reading: an account the ledger has credited cannot be missing.
	if claim.ConfirmedAtomic.Sign() != 0 {
		return ErrXRPLBalanceBehindLedger
	}
	result := s.db.WithContext(ctx).Exec(`
		UPDATE evm_sweep_items
		   SET status = 'skipped', skip_reason_code = ?, updated_at = clock_timestamp()
		 WHERE id = ? AND session_id = ? AND status = 'queued' AND skip_reason_code IS NULL
	`, models.EVMSweepNativePlanOutcomeZeroBalance, claim.ItemID, claim.Session.SessionID)
	if err := requireOneRow(result, "skip an unfunded XRPL sweep item", ErrNativeObservationStale); err != nil {
		return err
	}
	return ErrNoReservablePlan
}

// Returns the database's computed reserve, so the planner's retain and the trigger cannot disagree.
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
	// Immutable evidence: a replay reads the committed reserve instead of overwriting it.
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
	// A reserve that grew since the observation is the unsafe replay direction.
	if reading.ReserveDrops() > row.ReserveDrops {
		return 0, fmt.Errorf(
			"%w: %s now owes %d drops of reserve but its observation recorded %d",
			ErrXRPLReserveGrew, claim.SourceAddress,
			reading.ReserveDrops(), row.ReserveDrops,
		)
	}
	return row.ReserveDrops, nil
}

// No row is an error, not zero: "never observed" and "no reserve" are different facts.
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
