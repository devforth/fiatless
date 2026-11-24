package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/outbound"
	"fiatless/internal/quarantine"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	EVMSweepFeeReservationStatusActive   EVMSweepFeeReservationStatus = "active"
	EVMSweepFeeReservationStatusReleased EVMSweepFeeReservationStatus = "released"

	evmSweepFeeHoldCancellationCode = "session_cancelled"
)

var (
	ErrNoReservablePlan    = errors.New("no actionable EVM sweep plan to reserve")
	ErrReservationStale    = errors.New("EVM sweep reservation plan became stale")
	ErrReservationConflict = errors.New(
		"EVM sweep fee reservation conflicts with persisted evidence",
	)
	ErrInvalidReservationNetwork = errors.New(
		"EVM sweep native reservation network is invalid",
	)
	ErrAddressLaneBusy = errors.New("EVM address lane is already active")
	ErrTreasuryHold    = errors.New("the token refuses the treasury's own transfer: its sweeps wait")
)

// Idempotent command identity; ReservedBy is audit evidence, not a lease owner.
type ReservePlanRequest struct {
	ItemID           uuid.UUID
	ObservationID    uuid.UUID
	ReservationToken uuid.UUID
	ReservedBy       string
	// Solana: what the network's payout and sweep holds may total, in lamports, under the native account lock.
	FeePayerRoom *big.Int
}

type EVMSweepFeeReservationStatus string

func (status EVMSweepFeeReservationStatus) valid() bool {
	return status == EVMSweepFeeReservationStatusActive ||
		status == EVMSweepFeeReservationStatusReleased
}

type EVMSweepFeeReservation struct {
	ID                    uuid.UUID                    `gorm:"column:id"`
	EVMSweepItemID        uuid.UUID                    `gorm:"column:evm_sweep_item_id"`
	BlockchainID          uuid.UUID                    `gorm:"column:blockchain_id"`
	NativeChainAssetID    uuid.UUID                    `gorm:"column:native_chain_asset_id"`
	ProjectAssetAccountID uuid.UUID                    `gorm:"column:project_asset_account_id"`
	NativePlanID          *uuid.UUID                   `gorm:"column:native_plan_id"`
	ERC20PlanID           *uuid.UUID                   `gorm:"column:erc20_plan_id"`
	PlanGeneration        int64                        `gorm:"column:plan_generation"`
	Amount                ledger.ExactAmount           `gorm:"column:amount"`
	RawAmount             string                       `gorm:"column:raw_amount"`
	ReservationToken      uuid.UUID                    `gorm:"column:reservation_token"`
	ReservedBy            string                       `gorm:"column:reserved_by"`
	Status                EVMSweepFeeReservationStatus `gorm:"column:status"`
	ReleaseReasonCode     *string                      `gorm:"column:release_reason_code"`
	ReleasedBy            *string                      `gorm:"column:released_by"`
	TerminalAt            *time.Time                   `gorm:"column:terminal_at"`
	CreatedAt             time.Time                    `gorm:"column:created_at"`
	UpdatedAt             time.Time                    `gorm:"column:updated_at"`
}

type reservationSessionRow struct {
	SessionID         uuid.UUID                    `gorm:"column:session_id"`
	BlockchainID      uuid.UUID                    `gorm:"column:blockchain_id"`
	ChainAssetID      uuid.UUID                    `gorm:"column:chain_asset_id"`
	AllowlistRevision int64                        `gorm:"column:allowlist_revision"`
	SweepPolicyDigest string                       `gorm:"column:sweep_policy_digest"`
	TreasuryAddress   string                       `gorm:"column:treasury_address"`
	PlanningCutoffAt  time.Time                    `gorm:"column:planning_cutoff_at"`
	PlanningCursor    *uuid.UUID                   `gorm:"column:planning_cursor"`
	Status            models.EVMSweepSessionStatus `gorm:"column:status"`
	LeaseOwner        *string                      `gorm:"column:lease_owner"`
	LeaseAcquiredAt   *time.Time                   `gorm:"column:lease_acquired_at"`
	LeaseExpiresAt    *time.Time                   `gorm:"column:lease_expires_at"`
	CancelledBy       *string                      `gorm:"column:cancelled_by"`
	CancelReasonCode  *string                      `gorm:"column:cancel_reason_code"`
	CancelledAt       *time.Time                   `gorm:"column:cancelled_at"`
}

func (row reservationSessionRow) planningSession() planningSessionRow {
	return planningSessionRow{
		SessionID:         row.SessionID,
		BlockchainID:      row.BlockchainID,
		ChainAssetID:      row.ChainAssetID,
		AllowlistRevision: row.AllowlistRevision,
		SweepPolicyDigest: row.SweepPolicyDigest,
		TreasuryAddress:   row.TreasuryAddress,
		PlanningCutoffAt:  row.PlanningCutoffAt,
		PlanningCursor:    row.PlanningCursor,
	}
}

type reservationAccountRow struct {
	ID       uuid.UUID `gorm:"column:id"`
	Decimals int       `gorm:"column:decimals"`
}

// An exact durable replay succeeds without the node being reachable.
func (s *Store) ReserveLatestNativePlan(
	ctx context.Context,
	request ReservePlanRequest,
	network NativePlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	return reserveLatestNativePlan[nativePlanClaim](
		s, ctx, request, network.blockchainID, network.chainID, EIP155Profile,
		func() bool { return validNativeReservationNetwork(network) },
		func(
			ctx context.Context, itemID, observationID uuid.UUID,
		) (models.EVMSweepNativePlan, bool, error) {
			return s.PlanNativeLeg(ctx, itemID, observationID, network)
		},
		s.prepareNativePlan,
		func(plan models.EVMSweepNativePlan, claim nativePlanClaim) bool {
			return validNativePlan(plan, claim, network)
		},
	)
}

// A gas top-up adds the treasury address to the locked lanes.
func (s *Store) ReserveLatestERC20Plan(
	ctx context.Context,
	request ReservePlanRequest,
	network ERC20PlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	return reserveLatestERC20Plan(
		s, ctx, request, network.blockchainID, network.chainID, EIP155Profile,
		func() bool { return validERC20ReservationNetwork(network) },
		func(
			ctx context.Context, itemID, observationID uuid.UUID,
		) (models.EVMSweepERC20Plan, []models.EVMSweepERC20PlanLeg, error) {
			plan, legs, _, err := s.PlanERC20Legs(ctx, itemID, observationID, network)
			return plan, legs, err
		},
		func(persisted erc20PlanEvidence, claim erc20PlanClaim) bool {
			return validERC20Plan(persisted, claim, network)
		},
	)
}

type nativePlanClaimant interface {
	baseNativePlanClaim() nativePlanClaim
}

func (c nativePlanClaim) baseNativePlanClaim() nativePlanClaim { return c }

type nativePlanPreparer[C nativePlanClaimant] func(
	tx *gorm.DB, itemID, observationID uuid.UUID, update bool,
) (C, *models.EVMSweepNativePlan, error)

func reserveLatestNativePlan[C nativePlanClaimant](
	s *Store,
	ctx context.Context,
	request ReservePlanRequest,
	blockchainID uuid.UUID,
	chainID int64,
	profile ProtocolProfile,
	validNetwork func() bool,
	buildPlan func(
		ctx context.Context, itemID, observationID uuid.UUID,
	) (models.EVMSweepNativePlan, bool, error),
	prepare nativePlanPreparer[C],
	validate func(models.EVMSweepNativePlan, C) bool,
) (EVMSweepFeeReservation, bool, error) {
	request, err := normalizeReservePlanRequest(request)
	if err != nil || s == nil || s.db == nil || ctx == nil {
		return EVMSweepFeeReservation{}, false, fmt.Errorf(
			"invalid %s native sweep reservation request", profile.Namespace,
		)
	}
	if !validNetwork() {
		return EVMSweepFeeReservation{}, false, ErrInvalidReservationNetwork
	}

	reservation, found, err := s.findNativeReservation(ctx, request, blockchainID, chainID)
	if err != nil || found {
		return reservation, found, err
	}

	plan, _, err := buildPlan(ctx, request.ItemID, request.ObservationID)
	if err != nil {
		// The plan may have committed before the error: report a reservation that already exists.
		if reservation, found, replayErr := s.findNativeReservation(
			ctx, request, blockchainID, chainID,
		); replayErr != nil || found {
			return reservation, found, replayErr
		}
		return EVMSweepFeeReservation{}, false, normalizeReservationError(err)
	}
	if plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		return EVMSweepFeeReservation{}, false, ErrNoReservablePlan
	}

	var reserved EVMSweepFeeReservation
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		session, err := lockReservationSessionForItem(tx, request.ItemID)
		if err != nil {
			return err
		}
		if existing, exists, replayErr := loadNativeReservation(
			tx, request, blockchainID, chainID, true,
		); replayErr != nil || exists {
			reserved, replayed = existing, exists
			return replayErr
		}
		if session.Status != models.EVMSweepSessionStatusPlanned {
			return ErrNoReservablePlan
		}

		claim, persisted, err := prepare(tx, request.ItemID, request.ObservationID, true)
		if err != nil {
			return err
		}
		base := claim.baseNativePlanClaim()
		if !sameNativeObservationSession(session.planningSession(), base.Session) ||
			persisted == nil ||
			persisted.Outcome != models.EVMSweepNativePlanOutcomeTransfer ||
			!sameNativePlanEvidence(*persisted, plan) ||
			!samePlanningEvidenceTimes(
				persisted.FeeQuoteStartedAt, plan.FeeQuoteStartedAt,
				persisted.PlannedAt, plan.PlannedAt,
			) {
			return ErrReservationConflict
		}
		if err := nativePlanQuoteFreshness(*persisted, base); err != nil {
			return err
		}
		if !validate(*persisted, claim) {
			return ErrReservationConflict
		}

		addresses, err := reservationAddresses(
			tx, plan.BlockchainID, []string{plan.SourceAddress},
		)
		if err != nil {
			return err
		}
		// Never change acquire_evm_address_lane_lock's key: a changed key splits the mutex across a rolling deploy.
		if err := lockAndRequireFreeEVMLanes(tx, plan.BlockchainID, addresses); err != nil {
			return err
		}
		account, err := lockNativeReservationAccount(tx, session, plan.ChainAssetID)
		if err != nil {
			return err
		}
		if err := requireFeePayerRoom(tx, session.BlockchainID, request.FeePayerRoom); err != nil {
			return err
		}
		amount, err := reservationDisplayAmount(plan.MaximumFeeAtomic, account.Decimals)
		if err != nil {
			return ErrReservationConflict
		}
		if err := revalidateNativeReservationFreshness(tx, &base, *persisted); err != nil {
			return err
		}
		if err := markSweepItemReserved(tx, request.ItemID, session.SessionID); err != nil {
			return err
		}
		if err := insertNativeFeeReservation(
			tx, request, session, account.ID, plan, amount,
		); err != nil {
			return err
		}
		persistedReservation, exists, err := loadNativeReservation(
			tx, request, blockchainID, chainID, false,
		)
		if err != nil {
			return err
		}
		if !exists || persistedReservation.Amount.Cmp(amount) != 0 {
			return ErrReservationConflict
		}
		// Again after the write: the quote predates every lock, so only its age at commit counts.
		if err := revalidateNativeReservationFreshness(tx, &base, *persisted); err != nil {
			return err
		}
		reserved = persistedReservation
		return nil
	})
	return reserved, replayed, normalizeReservationError(err)
}

// Locks every leg's source (the treasury too on a two-leg plan); the hold is always in the native asset.
func reserveLatestERC20Plan(
	s *Store,
	ctx context.Context,
	request ReservePlanRequest,
	blockchainID uuid.UUID,
	chainID int64,
	profile ProtocolProfile,
	validNetwork func() bool,
	buildPlan func(
		ctx context.Context, itemID, observationID uuid.UUID,
	) (models.EVMSweepERC20Plan, []models.EVMSweepERC20PlanLeg, error),
	validate func(erc20PlanEvidence, erc20PlanClaim) bool,
) (EVMSweepFeeReservation, bool, error) {
	request, err := normalizeReservePlanRequest(request)
	if err != nil || s == nil || s.db == nil || ctx == nil || !validNetwork() {
		return EVMSweepFeeReservation{}, false, fmt.Errorf(
			"invalid %s token sweep reservation request", profile.Namespace,
		)
	}

	reservation, found, err := s.findERC20Reservation(ctx, request, blockchainID, chainID)
	if err != nil || found {
		return reservation, found, err
	}

	plan, legs, err := buildPlan(ctx, request.ItemID, request.ObservationID)
	if err != nil {
		if reservation, found, replayErr := s.findERC20Reservation(
			ctx, request, blockchainID, chainID,
		); replayErr != nil || found {
			return reservation, found, replayErr
		}
		return EVMSweepFeeReservation{}, false, normalizeReservationError(err)
	}
	if plan.Outcome != models.EVMSweepERC20PlanOutcomeTransfer {
		return EVMSweepFeeReservation{}, false, ErrNoReservablePlan
	}
	preflight := erc20PlanEvidence{plan: plan, legs: legs}

	var reserved EVMSweepFeeReservation
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		session, err := lockReservationSessionForItem(tx, request.ItemID)
		if err != nil {
			return err
		}
		if existing, exists, replayErr := loadERC20Reservation(
			tx, request, blockchainID, chainID, true,
		); replayErr != nil || exists {
			reserved, replayed = existing, exists
			return replayErr
		}
		if session.Status != models.EVMSweepSessionStatusPlanned {
			return ErrNoReservablePlan
		}

		claim, persisted, err := s.prepareERC20Plan(
			tx, request.ItemID, request.ObservationID, true,
		)
		if err != nil {
			return err
		}
		if !sameNativeObservationSession(session.planningSession(), claim.Session) ||
			persisted == nil ||
			persisted.plan.Outcome != models.EVMSweepERC20PlanOutcomeTransfer ||
			!sameERC20PlanEvidence(*persisted, preflight) ||
			!samePlanningEvidenceTimes(
				persisted.plan.FeeQuoteStartedAt, plan.FeeQuoteStartedAt,
				persisted.plan.PlannedAt, plan.PlannedAt,
			) {
			return ErrReservationConflict
		}
		if err := erc20PlanQuoteFreshness(*persisted, claim); err != nil {
			return err
		}
		if !validate(*persisted, claim) {
			return ErrReservationConflict
		}

		from := make([]string, 0, len(persisted.legs))
		for _, leg := range persisted.legs {
			from = append(from, leg.FromAddress)
		}
		addresses, err := reservationAddresses(tx, plan.BlockchainID, from)
		if err != nil {
			return err
		}
		if err := lockAndRequireFreeEVMLanes(tx, plan.BlockchainID, addresses); err != nil {
			return err
		}
		account, err := lockNativeReservationAccount(
			tx, session, plan.NativeChainAssetID,
		)
		if err != nil {
			return err
		}
		if err := requireFeePayerRoom(tx, session.BlockchainID, request.FeePayerRoom); err != nil {
			return err
		}
		amount, err := reservationDisplayAmount(
			plan.AggregateMaximumFeeAtomic, account.Decimals,
		)
		if err != nil {
			return ErrReservationConflict
		}
		if err := revalidateERC20ReservationFreshness(tx, &claim, *persisted); err != nil {
			return err
		}
		if err := requireNoTreasuryHold(tx, session.BlockchainID, session.ChainAssetID); err != nil {
			return err
		}
		if err := markSweepItemReserved(tx, request.ItemID, session.SessionID); err != nil {
			return err
		}
		if err := insertERC20FeeReservation(
			tx, request, session, account.ID, plan, amount,
		); err != nil {
			return err
		}
		persistedReservation, exists, err := loadERC20Reservation(
			tx, request, blockchainID, chainID, false,
		)
		if err != nil {
			return err
		}
		if !exists || persistedReservation.Amount.Cmp(amount) != 0 {
			return ErrReservationConflict
		}
		if err := revalidateERC20ReservationFreshness(tx, &claim, *persisted); err != nil {
			return err
		}
		reserved = persistedReservation
		return nil
	})
	return reserved, replayed, normalizeReservationError(err)
}

// The candidate query's hold, read again as the item is reserved: a refusal recorded since holds it too.
func requireNoTreasuryHold(tx *gorm.DB, blockchainID, assetID uuid.UUID) error {
	var held bool
	if err := tx.Raw(`
		SELECT EXISTS (
		    SELECT 1
		      FROM treasury_transfer_refusals AS refusal
		      JOIN chain_assets AS asset
		        ON asset.id = refusal.chain_asset_id AND asset.blockchain_id = refusal.blockchain_id
		     WHERE refusal.blockchain_id = ? AND refusal.chain_asset_id = ?
		       AND asset.standard IN ('evm_erc20', 'tron_trc20'))`, blockchainID, assetID).Scan(&held).Error; err != nil {
		return fmt.Errorf("read the token's treasury hold: %w", err)
	}
	if held {
		return ErrTreasuryHold
	}
	return nil
}

func normalizeReservationError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrNativePlanStale) || errors.Is(err, ErrERC20PlanStale) ||
		errors.Is(err, ErrPlanningEvidenceExpired) {
		return fmt.Errorf("%w: %w", ErrReservationStale, err)
	}
	if errors.Is(err, ErrNoPlanningSession) ||
		errors.Is(err, ErrNoNativeObservationItem) ||
		errors.Is(err, ErrNoNativePlanItem) ||
		errors.Is(err, ErrNoERC20ObservationItem) ||
		errors.Is(err, ErrNoERC20PlanItem) {
		return ErrNoReservablePlan
	}
	if errors.Is(err, ErrNativePlanConflict) ||
		errors.Is(err, ErrERC20PlanConflict) {
		return fmt.Errorf("%w: %w", ErrReservationConflict, err)
	}
	var databaseError *pgconn.PgError
	if errors.As(err, &databaseError) {
		if databaseError.Code == "23514" && databaseError.ConstraintName == outbound.PostedBalanceConstraint {
			return evmoutbound.ErrInsufficientBalance
		}
		if databaseError.Code == "23505" {
			return fmt.Errorf("%w: %w", ErrReservationConflict, err)
		}
	}
	return err
}

func normalizeReservePlanRequest(request ReservePlanRequest) (ReservePlanRequest, error) {
	request.ReservedBy = strings.TrimSpace(request.ReservedBy)
	if request.ItemID == uuid.Nil || request.ObservationID == uuid.Nil ||
		request.ReservationToken == uuid.Nil || request.ReservedBy == "" ||
		len(request.ReservedBy) > 255 {
		return ReservePlanRequest{}, errors.New("invalid EVM sweep reservation command")
	}
	return request, nil
}

func validNativeReservationNetwork(network NativePlanningNetwork) bool {
	digest, err := evmoutbound.NetworkPolicyDigest(network.policy, network.feePolicy)
	return network.blockchainID != uuid.Nil && network.chainID > 0 && network.node != nil &&
		validObservationProvider(network.provider) && err == nil && network.policyDigest == digest
}

func validERC20ReservationNetwork(network ERC20PlanningNetwork) bool {
	digest, err := evmoutbound.NetworkPolicyDigest(network.policy, network.feePolicy)
	return network.blockchainID != uuid.Nil && network.chainID > 0 && network.node != nil &&
		validObservationProvider(network.provider) && err == nil && network.policyDigest == digest
}

func (s *Store) findNativeReservation(
	ctx context.Context,
	request ReservePlanRequest,
	blockchainID uuid.UUID,
	replayFence int64,
) (EVMSweepFeeReservation, bool, error) {
	var reservation EVMSweepFeeReservation
	var found bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockReservationReplayScope(tx, request.ItemID); err != nil {
			return err
		}
		var err error
		reservation, found, err = loadNativeReservation(
			tx, request, blockchainID, replayFence, true,
		)
		return err
	})
	return reservation, found, err
}

func (s *Store) findERC20Reservation(
	ctx context.Context,
	request ReservePlanRequest,
	blockchainID uuid.UUID,
	replayFence int64,
) (EVMSweepFeeReservation, bool, error) {
	var reservation EVMSweepFeeReservation
	var found bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockReservationReplayScope(tx, request.ItemID); err != nil {
			return err
		}
		var err error
		reservation, found, err = loadERC20Reservation(
			tx, request, blockchainID, replayFence, true,
		)
		return err
	})
	return reservation, found, err
}

func loadFeeReservation(
	tx *gorm.DB,
	itemID uuid.UUID,
	share bool,
) (EVMSweepFeeReservation, bool, error) {
	lock := ""
	if share {
		lock = " FOR SHARE"
	}
	var reservation EVMSweepFeeReservation
	result := tx.Raw(`
		SELECT * FROM evm_sweep_fee_reservations
		 WHERE evm_sweep_item_id = ?`+lock, itemID).Scan(&reservation)
	if result.Error != nil {
		return EVMSweepFeeReservation{}, false,
			fmt.Errorf("load EVM sweep fee reservation: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return EVMSweepFeeReservation{}, false, nil
	}
	if result.RowsAffected != 1 || reservation.ID == uuid.Nil {
		return EVMSweepFeeReservation{}, false, ErrReservationConflict
	}
	return reservation, true, nil
}

type nativeReservationPlanRow struct {
	PlanID             uuid.UUID `gorm:"column:plan_id"`
	ItemID             uuid.UUID `gorm:"column:item_id"`
	ObservationID      uuid.UUID `gorm:"column:observation_id"`
	BlockchainID       uuid.UUID `gorm:"column:blockchain_id"`
	NativeChainAssetID uuid.UUID `gorm:"column:native_chain_asset_id"`
	// A pointer: NULL off EIP-155, and database/sql refuses NULL into a bare int64.
	EIP155ChainID       *int64             `gorm:"column:eip155_chain_id"`
	PlanGeneration      int64              `gorm:"column:plan_generation"`
	MaximumFeeAtomic    ledger.ExactAmount `gorm:"column:maximum_fee_atomic"`
	NativeAssetDecimals int                `gorm:"column:native_asset_decimals"`
}

func loadNativeReservation(
	tx *gorm.DB,
	request ReservePlanRequest,
	blockchainID uuid.UUID,
	replayFence int64,
	share bool,
) (EVMSweepFeeReservation, bool, error) {
	reservation, found, err := loadFeeReservation(tx, request.ItemID, share)
	if err != nil || !found {
		return reservation, found, err
	}
	if reservation.NativePlanID == nil || reservation.ERC20PlanID != nil {
		return EVMSweepFeeReservation{}, false, ErrReservationConflict
	}
	lock := ""
	if share {
		lock = " FOR SHARE OF plan, item, session, asset"
	}
	var plan nativeReservationPlanRow
	result := tx.Raw(`
		SELECT plan.id AS plan_id, plan.evm_sweep_item_id AS item_id,
		       plan.balance_observation_id AS observation_id,
		       plan.blockchain_id,
		       plan.chain_asset_id AS native_chain_asset_id,
		       plan.eip155_chain_id, plan.plan_generation,
		       plan.maximum_fee_atomic, asset.decimals AS native_asset_decimals
		  FROM evm_sweep_native_plans AS plan
		  JOIN evm_sweep_items AS item ON item.id = plan.evm_sweep_item_id
		  JOIN evm_sweep_sessions AS session ON session.id = item.session_id
		  JOIN chain_assets AS asset
		    ON asset.id = plan.chain_asset_id
		   AND asset.blockchain_id = plan.blockchain_id
		 WHERE plan.id = ? AND plan.evm_sweep_item_id = ?`+lock,
		*reservation.NativePlanID, request.ItemID).Scan(&plan)
	if result.Error != nil {
		return EVMSweepFeeReservation{}, false,
			fmt.Errorf("load reserved EVM native plan: %w", result.Error)
	}
	if result.RowsAffected != 1 ||
		!validNativeReservationReplay(
			reservation, request, blockchainID, replayFence, plan,
		) {
		return EVMSweepFeeReservation{}, false, ErrReservationConflict
	}
	return reservation, true, nil
}

func validNativeReservationReplay(
	reservation EVMSweepFeeReservation,
	request ReservePlanRequest,
	blockchainID uuid.UUID,
	replayFence int64,
	plan nativeReservationPlanRow,
) bool {
	expected, err := reservationDisplayAmount(
		plan.MaximumFeeAtomic, plan.NativeAssetDecimals,
	)
	return err == nil && validFeeReservation(reservation, request) &&
		plan.PlanID == nativePlanID(request.ItemID, request.ObservationID) &&
		plan.PlanID == *reservation.NativePlanID && plan.ItemID == request.ItemID &&
		plan.ObservationID == request.ObservationID &&
		plan.BlockchainID == blockchainID &&
		sameReplayFence(plan.EIP155ChainID, replayFence) &&
		plan.BlockchainID == reservation.BlockchainID &&
		plan.NativeChainAssetID == reservation.NativeChainAssetID &&
		plan.PlanGeneration == reservation.PlanGeneration &&
		reservation.Amount.Cmp(expected) == 0
}

type erc20ReservationPlanRow struct {
	PlanID             uuid.UUID `gorm:"column:plan_id"`
	ItemID             uuid.UUID `gorm:"column:item_id"`
	ObservationID      uuid.UUID `gorm:"column:observation_id"`
	BlockchainID       uuid.UUID `gorm:"column:blockchain_id"`
	NativeChainAssetID uuid.UUID `gorm:"column:native_chain_asset_id"`
	// A pointer: NULL off EIP-155, and database/sql refuses NULL into a bare int64.
	EIP155ChainID       *int64             `gorm:"column:eip155_chain_id"`
	PlanGeneration      int64              `gorm:"column:plan_generation"`
	MaximumFeeAtomic    ledger.ExactAmount `gorm:"column:maximum_fee_atomic"`
	NativeAssetDecimals int                `gorm:"column:native_asset_decimals"`
}

func loadERC20Reservation(
	tx *gorm.DB,
	request ReservePlanRequest,
	blockchainID uuid.UUID,
	replayFence int64,
	share bool,
) (EVMSweepFeeReservation, bool, error) {
	reservation, found, err := loadFeeReservation(tx, request.ItemID, share)
	if err != nil || !found {
		return reservation, found, err
	}
	if reservation.NativePlanID != nil || reservation.ERC20PlanID == nil {
		return EVMSweepFeeReservation{}, false, ErrReservationConflict
	}
	lock := ""
	if share {
		lock = " FOR SHARE OF plan, item, session, asset"
	}
	var plan erc20ReservationPlanRow
	result := tx.Raw(`
		SELECT plan.id AS plan_id, plan.evm_sweep_item_id AS item_id,
		       plan.erc20_balance_observation_id AS observation_id,
		       plan.blockchain_id, plan.native_chain_asset_id,
		       plan.eip155_chain_id, plan.plan_generation,
		       plan.aggregate_maximum_fee_atomic AS maximum_fee_atomic,
		       asset.decimals AS native_asset_decimals
		  FROM evm_sweep_erc20_plans AS plan
		  JOIN evm_sweep_items AS item ON item.id = plan.evm_sweep_item_id
		  JOIN evm_sweep_sessions AS session ON session.id = item.session_id
		  JOIN chain_assets AS asset
		    ON asset.id = plan.native_chain_asset_id
		   AND asset.blockchain_id = plan.blockchain_id
		 WHERE plan.id = ? AND plan.evm_sweep_item_id = ?`+lock,
		*reservation.ERC20PlanID, request.ItemID).Scan(&plan)
	if result.Error != nil {
		return EVMSweepFeeReservation{}, false,
			fmt.Errorf("load reserved EVM ERC-20 plan: %w", result.Error)
	}
	if result.RowsAffected != 1 ||
		!validERC20ReservationReplay(
			reservation, request, blockchainID, replayFence, plan,
		) {
		return EVMSweepFeeReservation{}, false, ErrReservationConflict
	}
	return reservation, true, nil
}

func validERC20ReservationReplay(
	reservation EVMSweepFeeReservation,
	request ReservePlanRequest,
	blockchainID uuid.UUID,
	replayFence int64,
	plan erc20ReservationPlanRow,
) bool {
	expected, err := reservationDisplayAmount(
		plan.MaximumFeeAtomic, plan.NativeAssetDecimals,
	)
	return err == nil && validFeeReservation(reservation, request) &&
		plan.PlanID == erc20PlanID(request.ItemID, request.ObservationID) &&
		plan.PlanID == *reservation.ERC20PlanID && plan.ItemID == request.ItemID &&
		plan.ObservationID == request.ObservationID &&
		plan.BlockchainID == blockchainID &&
		sameReplayFence(plan.EIP155ChainID, replayFence) &&
		plan.BlockchainID == reservation.BlockchainID &&
		plan.NativeChainAssetID == reservation.NativeChainAssetID &&
		plan.PlanGeneration == reservation.PlanGeneration &&
		reservation.Amount.Cmp(expected) == 0
}

func validFeeReservation(
	reservation EVMSweepFeeReservation,
	request ReservePlanRequest,
) bool {
	if reservation.ID == uuid.Nil || reservation.EVMSweepItemID != request.ItemID ||
		reservation.BlockchainID == uuid.Nil ||
		reservation.NativeChainAssetID == uuid.Nil ||
		reservation.ProjectAssetAccountID == uuid.Nil || reservation.PlanGeneration <= 0 ||
		reservation.ReservationToken != request.ReservationToken ||
		reservation.ReservedBy != request.ReservedBy || !reservation.Status.valid() ||
		reservation.Amount.Cmp(ledger.ExactAmount{}) <= 0 ||
		reservation.RawAmount != reservation.Amount.String() ||
		reservation.CreatedAt.IsZero() || reservation.UpdatedAt.Before(reservation.CreatedAt) {
		return false
	}
	if reservation.Status == EVMSweepFeeReservationStatusActive {
		return reservation.ReleaseReasonCode == nil && reservation.ReleasedBy == nil &&
			reservation.TerminalAt == nil
	}
	return reservation.ReleaseReasonCode != nil &&
		*reservation.ReleaseReasonCode == evmSweepFeeHoldCancellationCode &&
		reservation.ReleasedBy != nil && strings.TrimSpace(*reservation.ReleasedBy) != "" &&
		reservation.TerminalAt != nil && !reservation.TerminalAt.IsZero() &&
		!reservation.TerminalAt.Before(reservation.CreatedAt)
}

// FOR UPDATE, never FOR SHARE: prepareNativePlan later locks this row FOR UPDATE,
// and two concurrent upgrades from a shared lock deadlock (40P01).
func lockReservationSessionForItem(
	tx *gorm.DB,
	itemID uuid.UUID,
) (reservationSessionRow, error) {
	if err := lockReservationSessionTable(tx); err != nil {
		return reservationSessionRow{}, err
	}
	var session reservationSessionRow
	result := tx.Raw(`
		SELECT session.id AS session_id,
		       session.blockchain_id, session.chain_asset_id,
		       session.allowlist_revision, session.sweep_policy_digest,
		       session.treasury_address, session.planning_cutoff_at,
		       session.planning_cursor, session.status,
		       session.lease_owner, session.lease_acquired_at, session.lease_expires_at,
		       session.cancelled_by, session.cancel_reason_code, session.cancelled_at
		  FROM evm_sweep_items AS item
		  JOIN evm_sweep_sessions AS session ON session.id = item.session_id
		 WHERE item.id = ?
		 FOR UPDATE OF session
	`, itemID).Scan(&session)
	if result.Error != nil {
		return reservationSessionRow{},
			fmt.Errorf("lock EVM sweep reservation session: %w", result.Error)
	}
	if result.RowsAffected != 1 || session.SessionID == uuid.Nil {
		return reservationSessionRow{}, ErrNoReservablePlan
	}
	return session, nil
}

func lockReservationReplayScope(tx *gorm.DB, itemID uuid.UUID) error {
	if err := lockReservationSessionTable(tx); err != nil {
		return err
	}
	var locator struct {
		SessionID uuid.UUID `gorm:"column:session_id"`
	}
	result := tx.Raw(`
		SELECT session_id FROM evm_sweep_items WHERE id = ?
	`, itemID).Scan(&locator)
	if result.Error != nil {
		return fmt.Errorf("locate EVM sweep reservation replay: %w", result.Error)
	}
	if result.RowsAffected != 1 || locator.SessionID == uuid.Nil {
		return ErrNoReservablePlan
	}
	var locked struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	result = tx.Raw(`
		SELECT id FROM evm_sweep_sessions WHERE id = ? FOR SHARE
	`, locator.SessionID).Scan(&locked)
	if result.Error != nil {
		return fmt.Errorf("lock EVM sweep reservation replay session: %w", result.Error)
	}
	if result.RowsAffected != 1 || locked.ID != locator.SessionID {
		return ErrNoReservablePlan
	}
	locked.ID = uuid.Nil
	result = tx.Raw(`
		SELECT id FROM evm_sweep_items
		 WHERE id = ? AND session_id = ?
		 FOR SHARE
	`, itemID, locator.SessionID).Scan(&locked)
	if result.Error != nil {
		return fmt.Errorf("lock EVM sweep reservation replay item: %w", result.Error)
	}
	if result.RowsAffected != 1 || locked.ID != itemID {
		return ErrNoReservablePlan
	}
	return nil
}

func lockReservationSessionTable(tx *gorm.DB) error {
	if err := tx.Exec(`LOCK TABLE evm_sweep_sessions IN ROW SHARE MODE`).Error; err != nil {
		return fmt.Errorf("lock EVM sweep reservation sessions: %w", err)
	}
	return nil
}

// Canonical stored form, as acquire_evm_address_lane_lock requires; never fold a base58 address.
func reservationAddresses(
	tx *gorm.DB,
	blockchainID uuid.UUID,
	addresses []string,
) ([]string, error) {
	if blockchainID == uuid.Nil || len(addresses) == 0 {
		return nil, ErrReservationConflict
	}
	profile, _, err := readNetworkProfile(tx, blockchainID)
	if err != nil {
		return nil, err
	}
	unique := make(map[string]struct{}, len(addresses))
	for _, address := range addresses {
		if !profile.canonicalStoredAddress(address) {
			return nil, ErrReservationConflict
		}
		unique[address] = struct{}{}
	}
	ordered := make([]string, 0, len(unique))
	for address := range unique {
		ordered = append(ordered, address)
	}
	sort.Strings(ordered)
	return ordered, nil
}

func lockAndRequireFreeEVMLanes(
	tx *gorm.DB,
	blockchainID uuid.UUID,
	addresses []string,
) error {
	for _, address := range addresses {
		if err := tx.Exec(
			`SELECT acquire_evm_address_lane_lock(?, ?)`, blockchainID, address,
		).Error; err != nil {
			return fmt.Errorf("lock EVM sweep address lane: %w", err)
		}
	}
	var lanes []struct {
		Address   string    `gorm:"column:address"`
		OwnerKind string    `gorm:"column:owner_kind"`
		OwnerID   uuid.UUID `gorm:"column:owner_id"`
	}
	result := tx.Raw(`
		SELECT address, owner_kind, owner_id
		  FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND address IN ?
		 ORDER BY address, owner_kind, owner_id
	`, blockchainID, addresses).Scan(&lanes)
	if result.Error != nil {
		return fmt.Errorf("check EVM sweep address lanes: %w", result.Error)
	}
	if len(lanes) != 0 || result.RowsAffected != 0 {
		return ErrAddressLaneBusy
	}
	return nil
}

func lockNativeReservationAccount(
	tx *gorm.DB,
	session reservationSessionRow,
	nativeChainAssetID uuid.UUID,
) (reservationAccountRow, error) {
	var account reservationAccountRow
	result := tx.Raw(`
		SELECT account.id, asset.decimals
		  FROM project_asset_accounts AS account
		  JOIN chain_assets AS asset
		    ON asset.id = account.chain_asset_id
		   AND asset.blockchain_id = account.blockchain_id
		 WHERE account.blockchain_id = ?
		   AND account.chain_asset_id = ? AND account.status = 'active'
		   AND asset.standard = 'native' AND asset.amount_model = 'atomic_integer'
		   AND asset.decimals BETWEEN 0 AND 255
		 ORDER BY account.id
		 FOR UPDATE OF account FOR SHARE OF asset
	`, session.BlockchainID, nativeChainAssetID).Scan(&account)
	if result.Error != nil {
		return reservationAccountRow{},
			fmt.Errorf("lock EVM sweep native asset account: %w", result.Error)
	}
	if result.RowsAffected != 1 || account.ID == uuid.Nil || account.Decimals < 0 ||
		account.Decimals > 255 {
		return reservationAccountRow{}, ErrNoReservablePlan
	}
	return account, nil
}

func reservationDisplayAmount(
	atomic ledger.ExactAmount,
	decimals int,
) (ledger.ExactAmount, error) {
	if atomic.Exponent() != 0 || atomic.Cmp(ledger.ExactAmount{}) <= 0 ||
		decimals < 0 || decimals > 255 {
		return ledger.ExactAmount{}, ErrReservationConflict
	}
	amount, err := ledger.ExactAmountFromAtomic(atomic.Coefficient(), uint32(decimals))
	if err != nil || amount.Cmp(ledger.ExactAmount{}) <= 0 {
		return ledger.ExactAmount{}, ErrReservationConflict
	}
	return amount, nil
}

func revalidateNativeReservationFreshness(
	tx *gorm.DB,
	claim *nativePlanClaim,
	plan models.EVMSweepNativePlan,
) error {
	now, err := loadPlanningDatabaseTime(tx)
	if err != nil {
		return err
	}
	claim.Freshness.databaseNow = now
	if err := validatePlanningObservationFreshness(
		tx, claim.Freshness, claim.Observation.ObservedAt, claim.Observation.BlockPosition,
		claim.Observation.BlockID,
	); err != nil {
		return err
	}
	return nativePlanQuoteFreshness(plan, *claim)
}

func revalidateERC20ReservationFreshness(
	tx *gorm.DB,
	claim *erc20PlanClaim,
	plan erc20PlanEvidence,
) error {
	now, err := loadPlanningDatabaseTime(tx)
	if err != nil {
		return err
	}
	claim.Freshness.databaseNow = now
	if err := validatePlanningObservationFreshness(
		tx, claim.Freshness, claim.Observation.ObservedAt, claim.Observation.BlockPosition,
		claim.Observation.BlockID,
	); err != nil {
		return err
	}
	return erc20PlanQuoteFreshness(plan, *claim)
}

// A reservation ends the wallet's run of failures.
func markSweepItemReserved(tx *gorm.DB, itemID, sessionID uuid.UUID) error {
	var reserved struct {
		DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
		ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id"`
	}
	result := tx.Raw(`
		UPDATE evm_sweep_items
		   SET status = 'reserved', updated_at = clock_timestamp()
		 WHERE id = ? AND session_id = ?
		   AND status = 'queued' AND skip_reason_code IS NULL
		RETURNING deposit_wallet_id, chain_asset_id
	`, itemID, sessionID).Scan(&reserved)
	if err := requireOneRow(result, "reserve EVM sweep item", ErrReservationConflict); err != nil {
		return err
	}
	return quarantine.Clear(tx, quarantine.SweepItem, &reserved.ChainAssetID, reserved.DepositWalletID)
}

func insertNativeFeeReservation(
	tx *gorm.DB,
	request ReservePlanRequest,
	session reservationSessionRow,
	accountID uuid.UUID,
	plan models.EVMSweepNativePlan,
	amount ledger.ExactAmount,
) error {
	return insertFeeReservation(
		tx, request, session, accountID, plan.ChainAssetID,
		&plan.ID, nil, plan.PlanGeneration, amount,
	)
}

func insertERC20FeeReservation(
	tx *gorm.DB,
	request ReservePlanRequest,
	session reservationSessionRow,
	accountID uuid.UUID,
	plan models.EVMSweepERC20Plan,
	amount ledger.ExactAmount,
) error {
	return insertFeeReservation(
		tx, request, session, accountID, plan.NativeChainAssetID,
		nil, &plan.ID, plan.PlanGeneration, amount,
	)
}

func insertFeeReservation(
	tx *gorm.DB,
	request ReservePlanRequest,
	session reservationSessionRow,
	accountID uuid.UUID,
	nativeChainAssetID uuid.UUID,
	nativePlanID *uuid.UUID,
	erc20PlanID *uuid.UUID,
	planGeneration int64,
	amount ledger.ExactAmount,
) error {
	planID := nativePlanID
	if planID == nil {
		planID = erc20PlanID
	}
	if planID == nil {
		return ErrReservationConflict
	}
	reservationID := feeReservationID(*planID, request.ReservationToken)
	result := tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO evm_sweep_fee_reservations (
			id, evm_sweep_item_id, blockchain_id,
			native_chain_asset_id, project_asset_account_id,
			native_plan_id, erc20_plan_id, plan_generation,
			amount, raw_amount, reservation_token, reserved_by,
			status, created_at, updated_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, ?, ?,
		       'active', db_time.now, db_time.now
		  FROM db_time
	`, reservationID, request.ItemID, session.BlockchainID,
		nativeChainAssetID, accountID, nativePlanID, erc20PlanID, planGeneration,
		amount.String(), amount.String(), request.ReservationToken, request.ReservedBy)
	return requireOneRow(
		result, "persist EVM sweep fee reservation", ErrReservationConflict,
	)
}

func feeReservationID(planID, token uuid.UUID) uuid.UUID {
	name := append([]byte("evm-sweep-fee-reservation-v1"), token[:]...)
	return uuid.NewSHA1(planID, name)
}
