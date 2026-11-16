package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/quarantine"
	"fiatless/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const defaultExecutionMaxAttempts = 20

type preparationCandidateLocator struct {
	ItemID          uuid.UUID `gorm:"column:item_id"`
	SessionID       uuid.UUID `gorm:"column:session_id"`
	BlockchainID    uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id"`
	DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
}

type lockedExecutionItem struct {
	ItemID          uuid.UUID `gorm:"column:item_id"`
	SessionID       uuid.UUID `gorm:"column:session_id"`
	BlockchainID    uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id"`
	DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
	SourceAddress   string    `gorm:"column:source_address"`
	DerivationPath  string    `gorm:"column:derivation_path"`
	Status          string    `gorm:"column:status"`
	// From chain_runtime_identities, never inferred from the address shape.
	Namespace string `gorm:"-"`
}

type executionPlanEvidence struct {
	feeReservation EVMSweepFeeReservation
	nativePlan     *models.EVMSweepNativePlan
	erc20Plan      *models.EVMSweepERC20Plan
	// erc20Leg is the one being signed; erc20Legs is the whole set, because the fee rule spans every leg.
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

// For a gas top-up the signer is the treasury, not the deposit wallet.
func (e executionPlanEvidence) sourceAddress() string {
	if e.nativePlan != nil {
		return e.nativePlan.SourceAddress
	}
	if e.gasTopUp() {
		return e.erc20Plan.TreasuryAddress
	}
	return e.erc20Leg.FromAddress
}

// A gas top-up runs the other way: the treasury funds the source wallet.
func (e executionPlanEvidence) destinationAddress() string {
	if e.nativePlan != nil {
		return e.nativePlan.DestinationAddress
	}
	if e.gasTopUp() {
		return e.erc20Plan.SourceAddress
	}
	return e.erc20Plan.TreasuryAddress
}

// The single-leg fallback fails closed on a two-leg plan: one leg's fee cannot equal the aggregate.
func (e executionPlanEvidence) legSet() []models.EVMSweepERC20PlanLeg {
	if len(e.erc20Legs) > 0 {
		return e.erc20Legs
	}
	if e.erc20Leg == nil {
		return nil
	}
	return []models.EVMSweepERC20PlanLeg{*e.erc20Leg}
}

func (e executionPlanEvidence) signerRole() SignerRole {
	if e.gasTopUp() {
		return SignerRoleTreasury
	}
	return SignerRoleDepositWallet
}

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

// Expired signing work is reclaimable only with no nonce, intent, attempt or reconciliation evidence.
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
	policyKeys := s.policies.keyTuples()
	// No policy yet: nothing this replica may prepare.
	if len(policyKeys) == 0 {
		return nil, ErrNoPreparation
	}

	var lease PreparationLease
	var poisoned *preparationCandidateLocator
	refusedAlone := false
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) (err error) {
		// Under the head's locks a race's loser no longer finds it first; a head that refuses on its own still does.
		defer func() {
			if errors.Is(err, ErrNoPreparation) && poisoned != nil {
				head, found, findErr := findPreparationCandidate(tx, allowed, policyKeys)
				refusedAlone = findErr == nil && found && head.ItemID == poisoned.ItemID
			}
		}()
		locator, found, err := findPreparationCandidate(
			tx, allowed, policyKeys,
		)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return ErrNoPreparation
		}
		poisoned = &locator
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
		return quarantine.Clear(tx, quarantine.SweepItem, &locator.ChainAssetID, locator.DepositWalletID)
	})
	// A claim that rolled back spent no attempt and leaves the same item first in line, so it is counted apart.
	if err != nil && poisoned != nil && (refusedAlone || preparationItemSpecific(err)) {
		if failErr := quarantine.Fail(s.db.WithContext(ctx), quarantine.Item{
			Lane: quarantine.SweepItem, ID: poisoned.DepositWalletID,
			BlockchainID: poisoned.BlockchainID, ChainAssetID: &poisoned.ChainAssetID,
		}, quarantine.Code("preparation_claim_refused", err)); failErr != nil {
			return nil, errors.Join(normalizeExecutionError(err), normalizeExecutionError(failErr))
		}
	}
	if err != nil {
		return nil, normalizeExecutionError(err)
	}
	return &lease, nil
}

// No work and races (ErrNoPreparation), a busy lane, a deferred top-up, policy, checkpoint and the database never count.
func preparationItemSpecific(err error) bool {
	for _, shared := range []error{
		ErrNoPreparation, ErrNoReservablePlan, ErrDependentTopUpDeferred, ErrExecutionLaneBusy,
		ErrExecutionLeaseLost, ErrExecutionUnavailable, ErrPolicyDrift, ErrPolicyUnavailable, ErrCheckpointUnavailable,
	} {
		// Normalised too: a lane's unique index or a serialization failure reaches here as a bare SQLSTATE.
		if errors.Is(err, shared) || errors.Is(normalizeExecutionError(err), shared) {
			return false
		}
	}
	return !quarantine.Transient(err)
}

// The preparation claim's scanner gate, over its item and session, with db_time in scope.
var preparationScannerReadySQL = `EXISTS (
		       SELECT 1
		         FROM chain_sync_checkpoints AS checkpoint
		         JOIN chain_runtime_identities AS stream_runtime
		           ON stream_runtime.blockchain_id = session.blockchain_id
		         ` + familyStreamJoinSQL("stream_family", "stream_runtime") + `
		        WHERE checkpoint.blockchain_id = session.blockchain_id
		          AND checkpoint.stream = stream_family.checkpoint_stream
		          AND checkpoint.allowlist_revision >= session.allowlist_revision
		          AND ` + sqlfrag.HealthyCheckpoint + `
		          -- Nor while a rewind leaves the item's evidence above the reference prepare reads (lockNativeObservationReference).
		          AND NOT ` + observedAbove("item.id", `(
		              SELECT CASE policy.mode
		                         WHEN 'count' THEN checkpoint.next_position - policy.required_confirmation_count
		                         WHEN 'safe_tag' THEN checkpoint.safe_position
		                         WHEN 'finalized_tag' THEN checkpoint.finalized_position
		                     END
		                FROM confirmation_policy_heads AS head
		                JOIN confirmation_policies AS policy
		                  ON policy.id = head.policy_id AND policy.version = head.policy_version
		                 AND policy.blockchain_id = head.blockchain_id
		               WHERE head.blockchain_id = checkpoint.blockchain_id
		                 AND head.activated_at <= db_time.now AND policy.activated_at <= db_time.now)`) + `
		   )`

// The networks where the scanner's gate holds back a reserved item of the claim's window: back-pressure to name.
func (s *ExecutionStore) preparationHeldByTheScanner(ctx context.Context, networkIDs []uuid.UUID) ([]uuid.UUID, error) {
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if err != nil || s == nil || s.db == nil {
		return nil, errors.New("invalid EVM sweep preparation scanner read")
	}
	var held []uuid.UUID
	if err := s.db.WithContext(ctx).Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT network.id FROM unnest(?::uuid[]) AS network(id)
		 WHERE EXISTS (
		       SELECT 1
		         FROM (SELECT item.* FROM evm_sweep_items AS item
		                WHERE item.blockchain_id = network.id AND item.status = 'reserved'
		                ORDER BY item.id LIMIT ?) AS item
		         JOIN evm_sweep_sessions AS session ON session.id = item.session_id AND session.status = 'planned'
		         JOIN evm_sweep_fee_reservations AS reservation
		           ON reservation.evm_sweep_item_id = item.id AND reservation.status = 'active'
		          AND reservation.plan_generation > 0
		        CROSS JOIN db_time
		        WHERE NOT `+preparationScannerReadySQL+`)
		 ORDER BY network.id`, uuidArray(allowed), sweepReservationCandidateWindow).Scan(&held).Error; err != nil {
		return nil, fmt.Errorf("read whether the scanner holds a sweep execution back: %w", err)
	}
	return held, nil
}

func findPreparationCandidate(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
	policyKeys [][]any,
) (preparationCandidateLocator, bool, error) {
	var locator preparationCandidateLocator
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT item.id AS item_id, session.id AS session_id,
		       item.blockchain_id, item.chain_asset_id, item.deposit_wallet_id
		  FROM evm_sweep_sessions AS session
		  JOIN chain_assets AS asset
		    ON asset.id = session.chain_asset_id AND asset.blockchain_id = session.blockchain_id
		  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = session.blockchain_id
		  JOIN evm_sweep_items AS item ON item.session_id = session.id
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.evm_sweep_item_id = item.id
		 CROSS JOIN db_time
		 WHERE session.blockchain_id IN ?
		   -- The asset's policy, not the session's digest: a plan reserved before a policy change still finishes.
		   AND (runtime.namespace, runtime.reference, asset.asset_key) IN ?
		   AND session.status = 'planned'
		   AND item.status = 'reserved'
		   AND reservation.status = 'active'
		   AND reservation.plan_generation > 0
		   AND `+quarantine.Filter("item.deposit_wallet_id", "item.chain_asset_id", quarantine.SweepItem)+`
		   AND `+sqlfrag.NoRecoveryHold+`
		   -- lockPlanningCheckpoint's gate: a network the claim would refuse never heads every network's queue.
		   AND `+preparationScannerReadySQL+`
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
		              -- The leg the claim selects: a token leg only behind its settled top-up.
		              AND (
		                  execution.leg_ordinal = 0
		                  OR EXISTS (
		                      SELECT 1
		                        FROM evm_sweep_leg_executions AS top_up
		                       WHERE top_up.fee_reservation_id = reservation.id
		                         AND top_up.plan_generation = reservation.plan_generation
		                         AND top_up.kind = 'gas_top_up'
		                         AND top_up.status = 'settled'
		                  )
		              )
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
	`, networkIDs, policyKeys).Scan(&locator)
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
		SELECT item.id AS item_id, item.session_id,
		       item.blockchain_id, item.chain_asset_id, item.deposit_wallet_id,
		       item.source_address, item.derivation_path, item.status
		  FROM evm_sweep_items AS item
		 WHERE item.id = ? AND item.session_id = ?
		   AND item.blockchain_id = ? AND item.chain_asset_id = ?
		 FOR UPDATE
	`, itemID, session.SessionID,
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
	// Per the item's family: the EVM shape would refuse every base58 address and the lane would look idle.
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
		       blockchain_id, chain_asset_id, fee_reservation_id,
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
	policy, _, err := policies.resolve(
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
	// No digest check: the amounts were fixed at reservation; only the freshness limits are read from it.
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
		// Claimable until settled; an in-flight top-up is fenced by its execution row's lease, not here.
		return topUp, nil
	default:
		return models.EVMSweepERC20PlanLeg{}, ErrExecutionConflict
	}
}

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

// Mirrors the signing boundary's amount rule, so a claimed leg cannot later prove unsignable.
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

// Only 'settled' counts: a broadcast top-up may still be reorged out.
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
			if existing.PlanGeneration == evidence.planGeneration() &&
				existing.LegOrdinal == evidence.legOrdinal() {
				return preparationExecutionRow{}, ErrExecutionConflict
			}
			continue
		}
		if !samePreparationExecution(existing, session, item, evidence) {
			return preparationExecutionRow{}, ErrExecutionConflict
		}
		// Re-check: a reorg can unsettle the top-up after the token leg was materialized.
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
			id, evm_sweep_item_id, session_id, blockchain_id,
			chain_asset_id, fee_reservation_id, native_plan_id, erc20_plan_id,
			erc20_plan_leg_id, plan_generation, leg_ordinal, kind,
			source_address, destination_address, status, lease_fencing_token,
			attempt_count, max_attempts, created_by, metadata
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', 0, 0, ?, ?,
			'{"materializer":"evm_sweep_execution_store_v1"}'::jsonb
		)
		ON CONFLICT (id) DO NOTHING
	`, executionID, item.ItemID, session.SessionID,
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
		       blockchain_id, chain_asset_id, fee_reservation_id,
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
		           execution.session_id,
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
