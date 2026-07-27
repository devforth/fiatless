package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const defaultExecutionMaxAttempts = 20

type preparationCandidateLocator struct {
	ItemID    uuid.UUID `gorm:"column:item_id"`
	SessionID uuid.UUID `gorm:"column:session_id"`
}

type lockedExecutionItem struct {
	ItemID          uuid.UUID `gorm:"column:item_id"`
	SessionID       uuid.UUID `gorm:"column:session_id"`
	ProjectID       uuid.UUID `gorm:"column:project_id"`
	BlockchainID    uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id"`
	DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
	SourceAddress   string    `gorm:"column:source_address"`
	DerivationPath  string    `gorm:"column:derivation_path"`
	Status          string    `gorm:"column:status"`
	// Namespace is the item's chain family, read from chain_runtime_identities
	// rather than inferred from the address. It travels with the item because
	// every address check downstream is family-dependent, and a check that
	// guesses the family from the string it is checking proves nothing.
	Namespace string `gorm:"-"`
}

type executionPlanEvidence struct {
	feeReservation EVMSweepFeeReservation
	nativePlan     *models.EVMSweepNativePlan
	erc20Plan      *models.EVMSweepERC20Plan
	// erc20Leg is the leg this preparation signs; erc20Legs is the plan's
	// complete persisted set. Both are needed because the fee rule spans the
	// set even when only one leg is being signed.
	erc20Leg  *models.EVMSweepERC20PlanLeg
	erc20Legs []models.EVMSweepERC20PlanLeg
}

func (e executionPlanEvidence) planID() uuid.UUID {
	if e.nativePlan != nil {
		return e.nativePlan.ID
	}
	return e.erc20Plan.ID
}

func (e executionPlanEvidence) planGeneration() int64 {
	if e.nativePlan != nil {
		return e.nativePlan.PlanGeneration
	}
	return e.erc20Plan.PlanGeneration
}

func (e executionPlanEvidence) legID() *uuid.UUID {
	if e.erc20Leg == nil {
		return nil
	}
	value := e.erc20Leg.ID
	return &value
}

// gasTopUp reports whether the selected leg funds the source wallet from the
// treasury rather than moving the customer's asset to it. It is the one place
// the direction of a sweep leg reverses, so every accessor below consults it.
func (e executionPlanEvidence) gasTopUp() bool {
	return e.erc20Leg != nil &&
		e.erc20Leg.Kind == models.EVMSweepERC20PlanLegKindGasTopUp
}

func (e executionPlanEvidence) kind() string {
	if e.nativePlan != nil {
		return "native_transfer"
	}
	if e.gasTopUp() {
		return "gas_top_up"
	}
	return "token_transfer"
}

// sourceAddress is the address that signs and pays. For a gas top-up that is
// the treasury, not the customer's deposit wallet.
func (e executionPlanEvidence) sourceAddress() string {
	if e.nativePlan != nil {
		return e.nativePlan.SourceAddress
	}
	if e.gasTopUp() {
		return e.erc20Plan.TreasuryAddress
	}
	return e.erc20Leg.FromAddress
}

// destinationAddress is the logical beneficiary. A gas top-up runs the opposite
// way to every other leg: the treasury funds the source wallet so it can pay
// for its own token transfer.
func (e executionPlanEvidence) destinationAddress() string {
	if e.nativePlan != nil {
		return e.nativePlan.DestinationAddress
	}
	if e.gasTopUp() {
		return e.erc20Plan.SourceAddress
	}
	return e.erc20Plan.TreasuryAddress
}

// legSet is the plan's complete persisted leg set. It falls back to the single
// signing leg when no set was captured, which is correct for a one-leg plan and
// fails closed for a two-leg one: a lone token leg's fee cannot equal a
// two-leg aggregate, so the signing boundary refuses it.
func (e executionPlanEvidence) legSet() []models.EVMSweepERC20PlanLeg {
	if len(e.erc20Legs) > 0 {
		return e.erc20Legs
	}
	if e.erc20Leg == nil {
		return nil
	}
	return []models.EVMSweepERC20PlanLeg{*e.erc20Leg}
}

// signerRole names the key that must sign this leg.
func (e executionPlanEvidence) signerRole() SignerRole {
	if e.gasTopUp() {
		return SignerRoleTreasury
	}
	return SignerRoleDepositWallet
}

// legOrdinal is pinned to the plan leg's own ordinal by the surviving
// fk_evm_sweep_leg_executions_erc20_leg, so it cannot be assumed to be zero:
// the token transfer of a two-leg plan sits at ordinal 1.
func (e executionPlanEvidence) legOrdinal() int16 {
	if e.erc20Leg == nil {
		return 0
	}
	return e.erc20Leg.Ordinal
}

type preparationExecutionRow struct {
	ExecutionID        uuid.UUID  `gorm:"column:execution_id"`
	ItemID             uuid.UUID  `gorm:"column:item_id"`
	SessionID          uuid.UUID  `gorm:"column:session_id"`
	ProjectID          uuid.UUID  `gorm:"column:project_id"`
	BlockchainID       uuid.UUID  `gorm:"column:blockchain_id"`
	ChainAssetID       uuid.UUID  `gorm:"column:chain_asset_id"`
	FeeReservationID   uuid.UUID  `gorm:"column:fee_reservation_id"`
	NativePlanID       *uuid.UUID `gorm:"column:native_plan_id"`
	ERC20PlanID        *uuid.UUID `gorm:"column:erc20_plan_id"`
	ERC20PlanLegID     *uuid.UUID `gorm:"column:erc20_plan_leg_id"`
	PlanGeneration     int64      `gorm:"column:plan_generation"`
	LegOrdinal         int16      `gorm:"column:leg_ordinal"`
	Kind               string     `gorm:"column:kind"`
	SourceAddress      string     `gorm:"column:source_address"`
	DestinationAddress string     `gorm:"column:destination_address"`
	Status             string     `gorm:"column:status"`
	LeaseOwner         *string    `gorm:"column:lease_owner"`
	LeaseAcquiredAt    *time.Time `gorm:"column:lease_acquired_at"`
	LeaseExpiresAt     *time.Time `gorm:"column:lease_expires_at"`
	FencingToken       int64      `gorm:"column:lease_fencing_token"`
	AttemptCount       int        `gorm:"column:attempt_count"`
	MaxAttempts        int        `gorm:"column:max_attempts"`
}

// ClaimPreparation materializes and leases one exact reserved native or
// one-leg ERC-20 transfer. Expired signing work is reclaimable only when it
// has no nonce, intent, attempt, or reconciliation evidence.
func (s *ExecutionStore) ClaimPreparation(
	ctx context.Context,
	owner string,
	leaseDuration time.Duration,
	networkIDs []uuid.UUID,
) (*PreparationLease, error) {
	owner = strings.TrimSpace(owner)
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if err != nil || s == nil || s.db == nil || ctx == nil ||
		owner == "" || len(owner) > 255 ||
		leaseDuration < time.Microsecond ||
		leaseDuration > maxExecutionLeaseDuration {
		return nil, errors.New("invalid EVM sweep preparation claim")
	}
	policyDigests, err := s.policies.digests()
	if err != nil {
		return nil, err
	}
	if len(policyDigests) == 0 {
		return nil, ErrPolicyUnavailable
	}

	var lease PreparationLease
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locator, found, err := findPreparationCandidate(
			tx, allowed, policyDigests,
		)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return ErrNoPreparation
		}
		session, err := lockReservationSessionForItem(tx, locator.ItemID)
		if err != nil {
			return err
		}
		if session.SessionID != locator.SessionID ||
			session.Status != models.EVMSweepSessionStatusPlanned {
			return ErrNoPreparation
		}
		item, err := lockPreparationItem(tx, session, locator.ItemID)
		if err != nil {
			return err
		}
		existingRows, err := lockPreparationExecutions(tx, item.ItemID)
		if err != nil {
			return err
		}
		if _, err := lockExecutionAuthority(tx, s.policies, session); err != nil {
			return err
		}
		evidence, err := lockPreparationPlan(tx, session, item)
		if err != nil {
			return err
		}
		ids, ok := deriveExecutionIDs(
			item.ItemID, evidence.planID(), optionalUUIDValue(evidence.legID()),
		)
		if !ok {
			return ErrExecutionConflict
		}
		execution, err := materializePreparationExecution(
			tx, ids.ExecutionID, owner, session, item, evidence, existingRows,
		)
		if err != nil {
			return err
		}
		if err := lockOwnedPreparationLane(
			tx, execution.BlockchainID, execution.SourceAddress, execution.ItemID,
		); err != nil {
			return err
		}
		claimed, err := claimPreparationExecution(
			tx, execution, owner, leaseDuration.Microseconds(), item.Namespace,
		)
		if err != nil {
			return err
		}
		lease = claimed
		return nil
	})
	if err != nil {
		return nil, normalizeExecutionError(err)
	}
	return &lease, nil
}

func findPreparationCandidate(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
	policyDigests []string,
) (preparationCandidateLocator, bool, error) {
	var locator preparationCandidateLocator
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT item.id AS item_id, session.id AS session_id
		  FROM evm_sweep_sessions AS session
		  JOIN evm_sweep_items AS item ON item.session_id = session.id
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.evm_sweep_item_id = item.id
		 CROSS JOIN db_time
		 WHERE session.blockchain_id IN ?
		   AND session.sweep_policy_digest IN ?
		   AND session.status = 'planned'
		   AND item.status = 'reserved'
		   AND reservation.status = 'active'
		   AND reservation.plan_generation > 0
		   AND (
		       NOT EXISTS (
		           SELECT 1
		             FROM evm_sweep_leg_executions AS execution
		            WHERE execution.evm_sweep_item_id = item.id
		              AND execution.plan_generation = reservation.plan_generation
		       )
		       OR EXISTS (
		           SELECT 1
		             FROM evm_sweep_leg_executions AS execution
		            WHERE execution.evm_sweep_item_id = item.id
		              AND execution.plan_generation = reservation.plan_generation
		              AND execution.attempt_count < execution.max_attempts
		              AND (
		                  execution.status = 'queued'
		                  OR (
		                      execution.status = 'signing'
		                      AND execution.lease_expires_at <= db_time.now
		                      AND NOT EXISTS (
		                          SELECT 1
		                            FROM evm_sweep_nonce_allocations AS allocation
		                           WHERE allocation.evm_sweep_leg_execution_id = execution.id
		                      )
		                      AND NOT EXISTS (
		                          SELECT 1
		                            FROM evm_sweep_signed_transaction_intents AS intent
		                           WHERE intent.evm_sweep_leg_execution_id = execution.id
		                      )
		                      AND NOT EXISTS (
		                          SELECT 1
		                            FROM evm_sweep_broadcast_attempts AS attempt
		                           WHERE attempt.evm_sweep_leg_execution_id = execution.id
		                      )
		                      AND NOT EXISTS (
		                          SELECT 1
		                            FROM evm_sweep_reconciliation_cases AS reconciliation
		                           WHERE reconciliation.evm_sweep_leg_execution_id = execution.id
		                      )
		                  )
		              )
		       )
		       OR EXISTS (
		           -- The second leg of a two-leg plan. Its top-up has settled,
		           -- so the source wallet can now pay for its own transfer, and
		           -- no execution exists for the token leg yet. Without this arm
		           -- the item matches nothing after the top-up settles and the
		           -- sweep is abandoned with treasury funds already delivered.
		           SELECT 1
		             FROM evm_sweep_erc20_plan_legs AS top_up_leg
		             JOIN evm_sweep_leg_executions AS top_up
		               ON top_up.erc20_plan_leg_id = top_up_leg.id
		              AND top_up.fee_reservation_id = reservation.id
		              AND top_up.plan_generation = reservation.plan_generation
		              AND top_up.status = 'settled'
		            WHERE top_up_leg.erc20_plan_id = reservation.erc20_plan_id
		              AND top_up_leg.blockchain_id = reservation.blockchain_id
		              AND top_up_leg.kind = 'gas_top_up'
		              AND NOT EXISTS (
		                  SELECT 1
		                    FROM evm_sweep_erc20_plan_legs AS token_leg
		                    JOIN evm_sweep_leg_executions AS token_execution
		                      ON token_execution.erc20_plan_leg_id = token_leg.id
		                     AND token_execution.fee_reservation_id = reservation.id
		                   WHERE token_leg.erc20_plan_id = reservation.erc20_plan_id
		                     AND token_leg.blockchain_id = reservation.blockchain_id
		                     AND token_leg.kind = 'token_transfer'
		              )
		       )
		   )
		 -- Finish before you start. A two-leg plan whose top-up has settled has
		 -- treasury funds already sitting in a customer's deposit wallet; until
		 -- its token transfer runs, that money is neither swept nor recoverable.
		 -- FALSE sorts first, so the predicate is negated to put those items at
		 -- the head of the queue. (Before the top-up lane existed this ordering
		 -- did the opposite, deliberately: two-leg plans were refused, so trying
		 -- them first only wasted claim cycles.)
		 ORDER BY NOT EXISTS (
		           SELECT 1
		             FROM evm_sweep_erc20_plan_legs AS settled_top_up_leg
		             JOIN evm_sweep_leg_executions AS settled_top_up
		               ON settled_top_up.erc20_plan_leg_id = settled_top_up_leg.id
		              AND settled_top_up.fee_reservation_id = reservation.id
		              AND settled_top_up.status = 'settled'
		            WHERE settled_top_up_leg.erc20_plan_id = reservation.erc20_plan_id
		              AND settled_top_up_leg.blockchain_id = reservation.blockchain_id
		              AND settled_top_up_leg.kind = 'gas_top_up'
		       ),
		       reservation.created_at,
		       item.id
		 LIMIT 1
	`, networkIDs, policyDigests).Scan(&locator)
	if result.Error != nil {
		return preparationCandidateLocator{}, false,
			fmt.Errorf("select EVM sweep preparation candidate: %w", result.Error)
	}
	return locator, result.RowsAffected == 1 && locator.ItemID != uuid.Nil, nil
}

func lockPreparationItem(
	tx *gorm.DB,
	session reservationSessionRow,
	itemID uuid.UUID,
) (lockedExecutionItem, error) {
	var item lockedExecutionItem
	result := tx.Raw(`
		SELECT item.id AS item_id, item.session_id, item.project_id,
		       item.blockchain_id, item.chain_asset_id, item.deposit_wallet_id,
		       item.source_address, item.derivation_path, item.status
		  FROM evm_sweep_items AS item
		 WHERE item.id = ? AND item.session_id = ? AND item.project_id = ?
		   AND item.blockchain_id = ? AND item.chain_asset_id = ?
		 FOR UPDATE
	`, itemID, session.SessionID, session.ProjectID,
		session.BlockchainID, session.ChainAssetID).Scan(&item)
	if result.Error != nil {
		return lockedExecutionItem{}, fmt.Errorf("lock EVM sweep preparation item: %w", result.Error)
	}
	if result.RowsAffected != 1 || item.ItemID == uuid.Nil ||
		item.Status != string(models.EVMSweepItemStatusReserved) ||
		item.DepositWalletID == uuid.Nil ||
		strings.TrimSpace(item.DerivationPath) == "" {
		return lockedExecutionItem{}, ErrNoPreparation
	}
	// The address is checked against the item's own family, not against the EVM
	// shape. canonicalLowerSweepAddress -- which is what stood here -- rejects
	// every base58check address, so before this the whole Tron preparation lane
	// terminated at ErrNoPreparation: a lane that never claims work is
	// indistinguishable from a lane with no work to do, and reports nothing.
	profile, _, err := readNetworkProfile(tx, session.BlockchainID)
	if err != nil {
		return lockedExecutionItem{}, err
	}
	if !profile.canonicalStoredAddress(item.SourceAddress) {
		return lockedExecutionItem{}, ErrNoPreparation
	}
	item.Namespace = profile.Namespace
	return item, nil
}

func lockPreparationExecutions(
	tx *gorm.DB,
	itemID uuid.UUID,
) ([]preparationExecutionRow, error) {
	var rows []preparationExecutionRow
	result := tx.Raw(`
		SELECT id AS execution_id, evm_sweep_item_id AS item_id, session_id,
		       project_id, blockchain_id, chain_asset_id, fee_reservation_id,
		       native_plan_id, erc20_plan_id, erc20_plan_leg_id,
		       plan_generation, leg_ordinal, kind, source_address,
		       destination_address, status, lease_owner, lease_acquired_at,
		       lease_expires_at, lease_fencing_token, attempt_count, max_attempts
		  FROM evm_sweep_leg_executions
		 WHERE evm_sweep_item_id = ?
		 ORDER BY plan_generation, leg_ordinal, id
		 FOR UPDATE
	`, itemID).Scan(&rows)
	if result.Error != nil {
		return nil, fmt.Errorf("lock EVM sweep preparation executions: %w", result.Error)
	}
	return rows, nil
}

func lockExecutionAuthority(
	tx *gorm.DB,
	policies PolicySet,
	session reservationSessionRow,
) (AssetPolicy, error) {
	planning := session.planningSession()
	authority, profile, err := lockPlanningAuthority(tx, planning)
	if err != nil {
		return AssetPolicy{}, err
	}
	policy, digest, err := policies.resolve(
		profile.Namespace,
		authority.Reference,
		authority.AssetKey,
		authority.Standard,
		authority.Decimals,
	)
	if err != nil {
		// This replica cannot resolve the policy at all: retryable elsewhere.
		return AssetPolicy{}, ErrPolicyUnavailable
	}
	if digest != session.SweepPolicyDigest {
		// The authoritative deployment policy changed after the session was
		// planned. That invalidates the pinned plan and must not be retried,
		// otherwise every retry burns one execution attempt and eventually
		// wedges the item while its fee reservation still holds the lane.
		return AssetPolicy{}, ErrExecutionConflict
	}
	if err := lockPlanningCheckpoint(tx, planning); err != nil {
		return AssetPolicy{}, err
	}
	return policy, nil
}

func lockPreparationPlan(
	tx *gorm.DB,
	session reservationSessionRow,
	item lockedExecutionItem,
) (executionPlanEvidence, error) {
	var reservation EVMSweepFeeReservation
	result := tx.Raw(`
		SELECT *
		  FROM evm_sweep_fee_reservations
		 WHERE evm_sweep_item_id = ?
		 FOR UPDATE
	`, item.ItemID).Scan(&reservation)
	if result.Error != nil {
		return executionPlanEvidence{},
			fmt.Errorf("lock EVM sweep execution fee reservation: %w", result.Error)
	}
	if result.RowsAffected != 1 ||
		reservation.Status != EVMSweepFeeReservationStatusActive ||
		reservation.ProjectID != item.ProjectID ||
		reservation.BlockchainID != item.BlockchainID ||
		reservation.EVMSweepItemID != item.ItemID ||
		reservation.PlanGeneration <= 0 || reservation.TerminalAt != nil ||
		reservation.ReleaseReasonCode != nil || reservation.ReleasedBy != nil {
		return executionPlanEvidence{}, ErrExecutionConflict
	}
	if reservation.NativePlanID != nil {
		return lockPreparationNativePlan(tx, session, item, reservation)
	}
	if reservation.ERC20PlanID != nil {
		return lockPreparationERC20Plan(tx, session, item, reservation)
	}
	return executionPlanEvidence{}, ErrExecutionConflict
}

func lockPreparationNativePlan(
	tx *gorm.DB,
	session reservationSessionRow,
	item lockedExecutionItem,
	reservation EVMSweepFeeReservation,
) (executionPlanEvidence, error) {
	if reservation.NativePlanID == nil || reservation.ERC20PlanID != nil {
		return executionPlanEvidence{}, ErrExecutionConflict
	}
	var plan models.EVMSweepNativePlan
	result := tx.Raw(`
		SELECT *
		  FROM evm_sweep_native_plans AS plan
		 WHERE plan.id = ? AND plan.evm_sweep_item_id = ?
		   AND plan.blockchain_id = ? AND plan.chain_asset_id = ?
		   AND plan.plan_generation = ?
		   AND NOT EXISTS (
		       SELECT 1 FROM evm_sweep_native_plans AS newer
		        WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
		          AND newer.plan_generation > plan.plan_generation
		   )
		 FOR SHARE OF plan
	`, *reservation.NativePlanID, item.ItemID, item.BlockchainID,
		item.ChainAssetID, reservation.PlanGeneration).Scan(&plan)
	if result.Error != nil {
		return executionPlanEvidence{}, fmt.Errorf("lock reserved EVM native execution plan: %w", result.Error)
	}
	if result.RowsAffected != 1 || plan.ID != *reservation.NativePlanID ||
		plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer ||
		plan.SourceAddress != item.SourceAddress ||
		plan.DestinationAddress != session.TreasuryAddress ||
		plan.PlanGeneration != reservation.PlanGeneration {
		return executionPlanEvidence{}, ErrExecutionConflict
	}
	return executionPlanEvidence{
		feeReservation: reservation,
		nativePlan:     &plan,
	}, nil
}

func lockPreparationERC20Plan(
	tx *gorm.DB,
	session reservationSessionRow,
	item lockedExecutionItem,
	reservation EVMSweepFeeReservation,
) (executionPlanEvidence, error) {
	if reservation.NativePlanID != nil || reservation.ERC20PlanID == nil {
		return executionPlanEvidence{}, ErrExecutionConflict
	}
	var plan models.EVMSweepERC20Plan
	result := tx.Raw(`
		SELECT *
		  FROM evm_sweep_erc20_plans AS plan
		 WHERE plan.id = ? AND plan.evm_sweep_item_id = ?
		   AND plan.blockchain_id = ? AND plan.token_chain_asset_id = ?
		   AND plan.plan_generation = ?
		   AND NOT EXISTS (
		       SELECT 1 FROM evm_sweep_erc20_plans AS newer
		        WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
		          AND newer.plan_generation > plan.plan_generation
		   )
		 FOR SHARE OF plan
	`, *reservation.ERC20PlanID, item.ItemID, item.BlockchainID,
		item.ChainAssetID, reservation.PlanGeneration).Scan(&plan)
	if result.Error != nil {
		return executionPlanEvidence{}, fmt.Errorf("lock reserved EVM ERC-20 execution plan: %w", result.Error)
	}
	if result.RowsAffected != 1 || plan.ID != *reservation.ERC20PlanID ||
		plan.Outcome != models.EVMSweepERC20PlanOutcomeTransfer ||
		plan.SourceAddress != item.SourceAddress ||
		plan.TreasuryAddress != session.TreasuryAddress ||
		plan.PlanGeneration != reservation.PlanGeneration {
		return executionPlanEvidence{}, ErrExecutionConflict
	}
	var legs []models.EVMSweepERC20PlanLeg
	result = tx.Raw(`
		SELECT *
		  FROM evm_sweep_erc20_plan_legs
		 WHERE erc20_plan_id = ? AND blockchain_id = ?
		 ORDER BY ordinal, id
		 FOR SHARE
	`, plan.ID, plan.BlockchainID).Scan(&legs)
	if result.Error != nil {
		return executionPlanEvidence{}, fmt.Errorf("lock reserved EVM ERC-20 execution legs: %w", result.Error)
	}
	leg, err := selectPreparationERC20Leg(tx, plan, item, reservation, legs)
	if err != nil {
		return executionPlanEvidence{}, err
	}
	return executionPlanEvidence{
		feeReservation: reservation,
		erc20Plan:      &plan,
		erc20Leg:       &leg,
		erc20Legs:      legs,
	}, nil
}

// selectPreparationERC20Leg picks which leg of an ERC-20 plan this preparation
// is for, and proves the plan's legs are shaped exactly as the planner writes
// them before picking either.
//
// A one-leg plan is the ordinary case: the deposit wallet can pay for its own
// token transfer. A two-leg plan cannot, so the treasury funds it first. The
// order is not a preference — the token transfer spends the gas the top-up
// delivers, so running it first would send a transaction the source cannot pay
// for: it reverts, the fee is spent, and nothing is swept.
func selectPreparationERC20Leg(
	tx *gorm.DB,
	plan models.EVMSweepERC20Plan,
	item lockedExecutionItem,
	reservation EVMSweepFeeReservation,
	legs []models.EVMSweepERC20PlanLeg,
) (models.EVMSweepERC20PlanLeg, error) {
	switch len(legs) {
	case 1:
		if !validTokenTransferLeg(legs[0], plan, item, 0, nil) {
			return models.EVMSweepERC20PlanLeg{}, ErrExecutionConflict
		}
		return legs[0], nil
	case 2:
		topUp, token := legs[0], legs[1]
		if !validGasTopUpLeg(topUp, plan) ||
			!validTokenTransferLeg(token, plan, item, 1, &topUp.ID) {
			return models.EVMSweepERC20PlanLeg{}, ErrExecutionConflict
		}
		settled, err := gasTopUpLegSettled(tx, reservation, topUp)
		if err != nil {
			return models.EVMSweepERC20PlanLeg{}, err
		}
		if settled {
			return token, nil
		}
		// The top-up itself is claimable until it settles. Anything already in
		// flight on it is caught by the execution row's own lease, not here.
		return topUp, nil
	default:
		return models.EVMSweepERC20PlanLeg{}, ErrExecutionConflict
	}
}

// validGasTopUpLeg pins the shape the planner writes for a top-up: ordinal 0,
// no dependency, and the reversed direction — treasury pays the source wallet
// a positive native value with no calldata.
func validGasTopUpLeg(
	leg models.EVMSweepERC20PlanLeg,
	plan models.EVMSweepERC20Plan,
) bool {
	return leg.Ordinal == 0 &&
		leg.Kind == models.EVMSweepERC20PlanLegKindGasTopUp &&
		leg.DependsOnLegID == nil &&
		leg.ERC20PlanID == plan.ID &&
		leg.BlockchainID == plan.BlockchainID &&
		leg.FromAddress == plan.TreasuryAddress &&
		leg.ToAddress == plan.SourceAddress &&
		len(leg.Calldata) == 0 &&
		legValueIsPositiveAtomic(leg.ValueAtomic)
}

// legValueIsPositiveAtomic mirrors the signing boundary's own amount rule, so a
// leg this claim accepts cannot later be rejected as unsignable.
func legValueIsPositiveAtomic(amount ledger.ExactAmount) bool {
	_, ok := positiveAtomicAmount(amount)
	return ok
}

func validTokenTransferLeg(
	leg models.EVMSweepERC20PlanLeg,
	plan models.EVMSweepERC20Plan,
	item lockedExecutionItem,
	ordinal int16,
	dependsOn *uuid.UUID,
) bool {
	if leg.Ordinal != ordinal ||
		leg.Kind != models.EVMSweepERC20PlanLegKindTokenTransfer ||
		leg.ERC20PlanID != plan.ID ||
		leg.BlockchainID != plan.BlockchainID ||
		leg.FromAddress != item.SourceAddress ||
		leg.ToAddress != plan.TokenContractAddress {
		return false
	}
	if dependsOn == nil {
		return leg.DependsOnLegID == nil
	}
	return leg.DependsOnLegID != nil && *leg.DependsOnLegID == *dependsOn
}

// gasTopUpLegSettled reports whether the top-up has actually landed and been
// posted. Only 'settled' counts: a broadcast top-up may still be reorged out,
// and migration 33's insert guard applies the identical rule, so a Go answer
// that disagreed would simply be refused by the database.
func gasTopUpLegSettled(
	tx *gorm.DB,
	reservation EVMSweepFeeReservation,
	topUp models.EVMSweepERC20PlanLeg,
) (bool, error) {
	return gasTopUpLegSettledByID(tx, reservation, topUp.BlockchainID, topUp.ID)
}

func gasTopUpLegSettledByID(
	tx *gorm.DB,
	reservation EVMSweepFeeReservation,
	blockchainID uuid.UUID,
	topUpLegID uuid.UUID,
) (bool, error) {
	var settled int64
	result := tx.Raw(`
		SELECT count(*)
		  FROM evm_sweep_leg_executions AS execution
		 WHERE execution.erc20_plan_leg_id = ?
		   AND execution.fee_reservation_id = ?
		   AND execution.blockchain_id = ?
		   AND execution.status = 'settled'
	`, topUpLegID, reservation.ID, blockchainID).Scan(&settled)
	if result.Error != nil {
		return false, fmt.Errorf(
			"read EVM sweep gas top-up settlement: %w", result.Error)
	}
	return settled == 1, nil
}

func materializePreparationExecution(
	tx *gorm.DB,
	executionID uuid.UUID,
	owner string,
	session reservationSessionRow,
	item lockedExecutionItem,
	evidence executionPlanEvidence,
	existingRows []preparationExecutionRow,
) (preparationExecutionRow, error) {
	for _, existing := range existingRows {
		if existing.ExecutionID != executionID {
			// A different execution occupying this generation's same ordinal
			// is a conflict; the sibling leg of a two-leg plan is not, because
			// it lives at its own ordinal.
			if existing.PlanGeneration == evidence.planGeneration() &&
				existing.LegOrdinal == evidence.legOrdinal() {
				return preparationExecutionRow{}, ErrExecutionConflict
			}
			continue
		}
		if !samePreparationExecution(existing, session, item, evidence) {
			return preparationExecutionRow{}, ErrExecutionConflict
		}
		// Migration 33 orders the two legs at INSERT, which cannot help a row
		// that already exists. A token transfer materialized while its top-up
		// was settled can outlive that top-up: a reorg moves the top-up back
		// out of 'settled', and re-leasing this row would sign a transfer the
		// source can no longer pay for.
		if existing.Kind == "token_transfer" && evidence.erc20Leg != nil &&
			evidence.erc20Leg.DependsOnLegID != nil {
			settled, err := gasTopUpLegSettledByID(
				tx, evidence.feeReservation, item.BlockchainID,
				*evidence.erc20Leg.DependsOnLegID,
			)
			if err != nil {
				return preparationExecutionRow{}, err
			}
			if !settled {
				return preparationExecutionRow{}, ErrDependentTopUpDeferred
			}
		}
		return existing, nil
	}
	result := tx.Exec(`
		INSERT INTO evm_sweep_leg_executions (
			id, evm_sweep_item_id, session_id, project_id, blockchain_id,
			chain_asset_id, fee_reservation_id, native_plan_id, erc20_plan_id,
			erc20_plan_leg_id, plan_generation, leg_ordinal, kind,
			source_address, destination_address, status, lease_fencing_token,
			attempt_count, max_attempts, created_by, metadata
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', 0, 0, ?, ?,
			'{"materializer":"evm_sweep_execution_store_v1"}'::jsonb
		)
		ON CONFLICT (id) DO NOTHING
	`, executionID, item.ItemID, session.SessionID, item.ProjectID,
		item.BlockchainID, item.ChainAssetID, evidence.feeReservation.ID,
		evidence.feeReservation.NativePlanID, evidence.feeReservation.ERC20PlanID,
		evidence.legID(), evidence.planGeneration(), evidence.legOrdinal(),
		evidence.kind(), evidence.sourceAddress(), evidence.destinationAddress(),
		defaultExecutionMaxAttempts, owner)
	if result.Error != nil {
		return preparationExecutionRow{},
			fmt.Errorf("materialize EVM sweep preparation execution: %w", result.Error)
	}
	var execution preparationExecutionRow
	query := `
		SELECT id AS execution_id, evm_sweep_item_id AS item_id, session_id,
		       project_id, blockchain_id, chain_asset_id, fee_reservation_id,
		       native_plan_id, erc20_plan_id, erc20_plan_leg_id,
		       plan_generation, leg_ordinal, kind, source_address,
		       destination_address, status, lease_owner, lease_acquired_at,
		       lease_expires_at, lease_fencing_token, attempt_count, max_attempts
		  FROM evm_sweep_leg_executions
		 WHERE id = ?
		 FOR UPDATE`
	loaded := tx.Raw(query, executionID).Scan(&execution)
	if loaded.Error != nil {
		return preparationExecutionRow{},
			fmt.Errorf("load materialized EVM sweep preparation execution: %w", loaded.Error)
	}
	if loaded.RowsAffected != 1 ||
		!samePreparationExecution(execution, session, item, evidence) {
		return preparationExecutionRow{}, ErrExecutionConflict
	}
	return execution, nil
}

func samePreparationExecution(
	execution preparationExecutionRow,
	session reservationSessionRow,
	item lockedExecutionItem,
	evidence executionPlanEvidence,
) bool {
	legID := evidence.legID()
	return execution.ExecutionID != uuid.Nil &&
		execution.ItemID == item.ItemID &&
		execution.SessionID == session.SessionID &&
		execution.ProjectID == item.ProjectID &&
		execution.BlockchainID == item.BlockchainID &&
		execution.ChainAssetID == item.ChainAssetID &&
		execution.FeeReservationID == evidence.feeReservation.ID &&
		equalOptionalUUID(execution.NativePlanID, evidence.feeReservation.NativePlanID) &&
		equalOptionalUUID(execution.ERC20PlanID, evidence.feeReservation.ERC20PlanID) &&
		equalOptionalUUID(execution.ERC20PlanLegID, legID) &&
		execution.PlanGeneration == evidence.planGeneration() &&
		execution.LegOrdinal == evidence.legOrdinal() &&
		execution.Kind == evidence.kind() &&
		execution.SourceAddress == evidence.sourceAddress() &&
		execution.DestinationAddress == evidence.destinationAddress() &&
		execution.MaxAttempts > 0
}

func equalOptionalUUID(left, right *uuid.UUID) bool {
	if (left == nil) != (right == nil) {
		return false
	}
	return left == nil || *left == *right
}

func lockOwnedPreparationLane(
	tx *gorm.DB,
	blockchainID uuid.UUID,
	address string,
	itemID uuid.UUID,
) error {
	if err := tx.Exec(
		`SELECT acquire_evm_address_lane_lock(?, ?)`,
		blockchainID,
		address,
	).Error; err != nil {
		return fmt.Errorf("lock EVM sweep preparation address lane: %w", err)
	}
	var rows []struct {
		OwnerKind string    `gorm:"column:owner_kind"`
		OwnerID   uuid.UUID `gorm:"column:owner_id"`
	}
	result := tx.Raw(`
		SELECT owner_kind, owner_id
		  FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND address = ?
		 ORDER BY owner_kind, owner_id
	`, blockchainID, address).Scan(&rows)
	if result.Error != nil {
		return fmt.Errorf("verify EVM sweep preparation address lane: %w", result.Error)
	}
	owned := false
	for _, row := range rows {
		if row.OwnerKind == "sweep" && row.OwnerID == itemID {
			owned = true
			continue
		}
		return ErrExecutionLaneBusy
	}
	if !owned {
		return ErrExecutionLeaseLost
	}
	return nil
}

func claimPreparationExecution(
	tx *gorm.DB,
	execution preparationExecutionRow,
	owner string,
	leaseMicros int64,
	namespace string,
) (PreparationLease, error) {
	var claimed preparationExecutionRow
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_leg_executions AS execution
		   SET status = 'signing',
		       lease_owner = ?,
		       lease_acquired_at = db_time.now,
		       lease_expires_at = db_time.now + (? * INTERVAL '1 microsecond'),
		       lease_fencing_token = execution.lease_fencing_token + 1,
		       attempt_count = execution.attempt_count + 1,
		       last_attempt_at = db_time.now,
		       failure_code = NULL,
		       updated_at = db_time.now
		  FROM db_time
		 WHERE execution.id = ?
		   AND execution.attempt_count < execution.max_attempts
		   AND (
		       execution.status = 'queued'
		       OR (
		           execution.status = 'signing'
		           AND execution.lease_expires_at <= db_time.now
		           AND NOT EXISTS (
		               SELECT 1 FROM evm_sweep_nonce_allocations AS allocation
		                WHERE allocation.evm_sweep_leg_execution_id = execution.id
		           )
		           AND NOT EXISTS (
		               SELECT 1 FROM evm_sweep_signed_transaction_intents AS intent
		                WHERE intent.evm_sweep_leg_execution_id = execution.id
		           )
		           AND NOT EXISTS (
		               SELECT 1 FROM evm_sweep_broadcast_attempts AS attempt
		                WHERE attempt.evm_sweep_leg_execution_id = execution.id
		           )
		           AND NOT EXISTS (
		               SELECT 1 FROM evm_sweep_reconciliation_cases AS reconciliation
		                WHERE reconciliation.evm_sweep_leg_execution_id = execution.id
		           )
		       )
		   )
		 RETURNING execution.id AS execution_id,
		           execution.evm_sweep_item_id AS item_id,
		           execution.session_id, execution.project_id,
		           execution.blockchain_id, execution.chain_asset_id,
		           execution.fee_reservation_id, execution.native_plan_id,
		           execution.erc20_plan_id, execution.erc20_plan_leg_id,
		           execution.plan_generation, execution.leg_ordinal,
		           execution.kind, execution.source_address,
		           execution.destination_address, execution.status,
		           execution.lease_owner, execution.lease_acquired_at,
		           execution.lease_expires_at, execution.lease_fencing_token,
		           execution.attempt_count, execution.max_attempts
	`, owner, leaseMicros, execution.ExecutionID).Scan(&claimed)
	if result.Error != nil {
		return PreparationLease{}, fmt.Errorf("claim EVM sweep preparation execution: %w", result.Error)
	}
	if result.RowsAffected != 1 || claimed.LeaseOwner == nil ||
		claimed.LeaseAcquiredAt == nil || claimed.LeaseExpiresAt == nil ||
		*claimed.LeaseOwner != owner {
		return PreparationLease{}, ErrNoPreparation
	}
	lease := PreparationLease{
		ExecutionID:    claimed.ExecutionID,
		SessionID:      claimed.SessionID,
		ItemID:         claimed.ItemID,
		ProjectID:      claimed.ProjectID,
		BlockchainID:   claimed.BlockchainID,
		ChainAssetID:   claimed.ChainAssetID,
		PlanGeneration: claimed.PlanGeneration,
		PlanLegID:      optionalUUIDValue(claimed.ERC20PlanLegID),
		LegOrdinal:     claimed.LegOrdinal,
		Kind:           claimed.Kind,
		SourceAddress:  claimed.SourceAddress,
		Namespace:      namespace,
		Owner:          owner,
		FencingToken:   claimed.FencingToken,
		AttemptCount:   claimed.AttemptCount,
		MaxAttempts:    claimed.MaxAttempts,
		AcquiredAt:     claimed.LeaseAcquiredAt.UTC(),
		ExpiresAt:      claimed.LeaseExpiresAt.UTC(),
	}
	if claimed.NativePlanID != nil {
		lease.PlanID = *claimed.NativePlanID
	} else if claimed.ERC20PlanID != nil {
		lease.PlanID = *claimed.ERC20PlanID
	}
	if !validPreparationLease(lease) {
		return PreparationLease{}, ErrExecutionConflict
	}
	return lease, nil
}

func optionalUUIDValue(value *uuid.UUID) uuid.UUID {
	if value == nil {
		return uuid.Nil
	}
	return *value
}
