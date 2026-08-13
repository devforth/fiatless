package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	EVMSweepFeeReservationStatusActive   EVMSweepFeeReservationStatus = "active"
	EVMSweepFeeReservationStatusReleased EVMSweepFeeReservationStatus = "released"

	evmSweepSessionCancelReason     = "cancelled_before_sign"
	evmSweepFeeHoldCancellationCode = "session_cancelled"
)

var (
	ErrNoReservablePlan    = errors.New("no actionable EVM sweep plan to reserve")
	ErrReservationStale    = errors.New("EVM sweep reservation plan became stale")
	ErrReservationConflict = errors.New(
		"EVM sweep fee reservation conflicts with persisted evidence",
	)
	// ErrInvalidReservationNetwork reports that a native-plan reservation was
	// asked to run against a network that fails its own chain's admission
	// check (a nil node, an unrecognised provider, a reference or policy
	// digest that does not match the chain's shape). Before this sentinel
	// existed, each chain's entrypoint refused inline and returned a plain,
	// unidentified error alongside found=false -- indistinguishable, to a
	// caller using errors.Is, from any other failure folded into the same
	// guard clause. Declared beside ErrReservationConflict so a refused
	// network has one identity a caller can match on.
	ErrInvalidReservationNetwork = errors.New(
		"EVM sweep native reservation network is invalid",
	)
	ErrAddressLaneBusy       = errors.New("EVM address lane is already active")
	ErrSessionNotCancellable = errors.New("EVM sweep session cannot be cancelled before signing")
	ErrCancellationConflict  = errors.New("EVM sweep cancellation conflicts with persisted evidence")
)

// ReservePlanRequest is the idempotent command identity for one exact,
// already-observed plan. ReservedBy is audit evidence, not a lease owner.
type ReservePlanRequest struct {
	ItemID           uuid.UUID
	ObservationID    uuid.UUID
	ReservationToken uuid.UUID
	ReservedBy       string
}

type EVMSweepFeeReservationStatus string

func (status EVMSweepFeeReservationStatus) valid() bool {
	return status == EVMSweepFeeReservationStatusActive ||
		status == EVMSweepFeeReservationStatusReleased
}

// EVMSweepFeeReservation is an inert native-fee hold. It grants no nonce,
// key, signing, task, or send authority.
type EVMSweepFeeReservation struct {
	ID                    uuid.UUID                    `gorm:"column:id"`
	EVMSweepItemID        uuid.UUID                    `gorm:"column:evm_sweep_item_id"`
	ProjectID             uuid.UUID                    `gorm:"column:project_id"`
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

type EVMSweepCancellation struct {
	SessionID        uuid.UUID
	CancelledBy      string
	CancelReasonCode string
	CancelledAt      time.Time
}

type reservationSessionRow struct {
	SessionID         uuid.UUID                    `gorm:"column:session_id"`
	ProjectID         uuid.UUID                    `gorm:"column:project_id"`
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
		ProjectID:         row.ProjectID,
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

// ReserveLatestNativePlan replays all read-only planning admission before it
// creates one exact native-fee hold. An exact durable replay does not require
// the RPC to remain available.
func (s *Store) ReserveLatestNativePlan(
	ctx context.Context,
	request ReservePlanRequest,
	network NativePlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	request, err := normalizeReservePlanRequest(request)
	if err != nil || !validNativeReservationNetwork(network) || s == nil || s.db == nil || ctx == nil {
		return EVMSweepFeeReservation{}, false,
			errors.New("invalid EVM native sweep reservation request")
	}

	reservation, found, err := s.findNativeReservation(
		ctx, request, network.blockchainID, network.chainID,
	)
	if err != nil || found {
		return reservation, found, err
	}

	plan, _, err := s.PlanNativeLeg(ctx, request.ItemID, request.ObservationID, network)
	if err != nil {
		if reservation, found, replayErr := s.findNativeReservation(
			ctx, request, network.blockchainID, network.chainID,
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
			tx, request, network.blockchainID, network.chainID, true,
		); replayErr != nil || exists {
			reserved, replayed = existing, exists
			return replayErr
		}
		if session.Status != models.EVMSweepSessionStatusPlanned {
			return ErrNoReservablePlan
		}

		claim, persisted, err := s.prepareNativePlan(
			tx, request.ItemID, request.ObservationID, true,
		)
		if err != nil {
			return err
		}
		if !sameNativeObservationSession(session.planningSession(), claim.Session) ||
			persisted == nil || persisted.Outcome != models.EVMSweepNativePlanOutcomeTransfer ||
			!sameNativePlanEvidence(*persisted, plan) ||
			!samePlanningEvidenceTimes(
				persisted.FeeQuoteStartedAt, plan.FeeQuoteStartedAt,
				persisted.PlannedAt, plan.PlannedAt,
			) {
			return ErrReservationConflict
		}
		if err := nativePlanQuoteFreshness(*persisted, claim); err != nil {
			return err
		}
		if !validNativePlan(*persisted, claim, network) {
			return ErrReservationConflict
		}

		addresses, err := reservationAddresses(
			tx, plan.BlockchainID, []string{plan.SourceAddress},
		)
		if err != nil {
			return err
		}
		if err := lockAndRequireFreeEVMLanes(tx, plan.BlockchainID, addresses); err != nil {
			return err
		}
		account, err := lockNativeReservationAccount(
			tx, session, plan.ChainAssetID,
		)
		if err != nil {
			return err
		}
		amount, err := reservationDisplayAmount(plan.MaximumFeeAtomic, account.Decimals)
		if err != nil {
			return ErrReservationConflict
		}
		if err := revalidateNativeReservationFreshness(tx, &claim, *persisted); err != nil {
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
			tx, request, network.blockchainID, network.chainID, false,
		)
		if err != nil {
			return err
		}
		if !exists || persistedReservation.Amount.Cmp(amount) != 0 {
			return ErrReservationConflict
		}
		if err := revalidateNativeReservationFreshness(tx, &claim, *persisted); err != nil {
			return err
		}
		reserved = persistedReservation
		return nil
	})
	return reserved, replayed, normalizeReservationError(err)
}

// ReserveLatestERC20Plan reserves only the aggregate persisted native fee.
// A gas-top-up contributes its treasury address to the shared address lanes.
func (s *Store) ReserveLatestERC20Plan(
	ctx context.Context,
	request ReservePlanRequest,
	network ERC20PlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	request, err := normalizeReservePlanRequest(request)
	if err != nil || !validERC20ReservationNetwork(network) || s == nil || s.db == nil || ctx == nil {
		return EVMSweepFeeReservation{}, false,
			errors.New("invalid EVM ERC-20 sweep reservation request")
	}

	reservation, found, err := s.findERC20Reservation(
		ctx, request, network.blockchainID, network.chainID,
	)
	if err != nil || found {
		return reservation, found, err
	}

	plan, legs, _, err := s.PlanERC20Legs(
		ctx, request.ItemID, request.ObservationID, network,
	)
	if err != nil {
		if reservation, found, replayErr := s.findERC20Reservation(
			ctx, request, network.blockchainID, network.chainID,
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
			tx, request, network.blockchainID, network.chainID, true,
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
		if !validERC20Plan(*persisted, claim, network) {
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
		amount, err := reservationDisplayAmount(
			plan.AggregateMaximumFeeAtomic, account.Decimals,
		)
		if err != nil {
			return ErrReservationConflict
		}
		if err := revalidateERC20ReservationFreshness(tx, &claim, *persisted); err != nil {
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
			tx, request, network.blockchainID, network.chainID, false,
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

// nativePlanClaimant is satisfied by every claim a native-plan reservation
// prepares under lock, and projects it to the base evidence the shared
// freshness checks below were written against.
//
// nativePlanClaim (Tron and Solana's prepareNativePlan) satisfies it
// trivially. xrplPlanClaim (XRPL's prepareXRPLNativePlan) widens the claim
// with the account-reserve evidence validXRPLNativePlan needs and satisfies
// it by projecting back to the embedded nativePlanClaim -- Go does not
// convert a wider struct to an embedded field's type on its own, so without
// this the generic body below could not call nativePlanQuoteFreshness or
// revalidateNativeReservationFreshness, both of which take a concrete
// nativePlanClaim.
type nativePlanClaimant interface {
	baseNativePlanClaim() nativePlanClaim
}

func (c nativePlanClaim) baseNativePlanClaim() nativePlanClaim { return c }

// nativePlanPreparer prepares a fresh, lock-scoped claim for one native-plan
// reservation attempt. s.prepareNativePlan and s.prepareXRPLNativePlan both
// already satisfy it.
type nativePlanPreparer[C nativePlanClaimant] func(
	tx *gorm.DB, itemID, observationID uuid.UUID, update bool,
) (C, *models.EVMSweepNativePlan, error)

// reserveLatestNativePlan is the durable body ReserveLatestTronNativePlan,
// ReserveLatestSolanaNativePlan and ReserveLatestXRPLNativePlan share: the
// same replay loader, the same session lock, the same address-lane mutex,
// the same account lock, the same freshness revalidation and the same
// insert that ReserveLatestNativePlan (the EVM path, above -- not folded in
// here, since EVM's claim, planner and validator already differ from these
// three in the same shape Task 7 has yet to resolve) also uses.
//
// A chain contributes four functions: is this network admitted, how is a
// plan quoted, how is a fresh claim prepared under lock, and how is a
// persisted plan validated against it. Each closure already has its
// network bound in by ReserveLatestTronNativePlan and its two twins, so
// this function never needs to know which chain's network struct produced
// it -- only C, the shape of the claim prepare hands back, varies, and only
// because XRPL's reserve rule needs evidence Tron and Solana do not.
func reserveLatestNativePlan[C nativePlanClaimant](
	s *Store,
	ctx context.Context,
	request ReservePlanRequest,
	blockchainID uuid.UUID,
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

	reservation, found, err := s.findNativeReservation(ctx, request, blockchainID, 0)
	if err != nil || found {
		return reservation, found, err
	}

	plan, _, err := buildPlan(ctx, request.ItemID, request.ObservationID)
	if err != nil {
		// The plan may have committed and the error arrived afterwards. Look for
		// the reservation before reporting a failure: reporting one that already
		// succeeded would strand the hold.
		if reservation, found, replayErr := s.findNativeReservation(
			ctx, request, blockchainID, 0,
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
			tx, request, blockchainID, 0, true,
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
		// The address-lane mutex. acquire_evm_address_lane_lock did not always
		// admit these three families -- each addition is a separate migration,
		// verified against application/backend/migrations at tag
		// legacy-migration-baseline-v0:
		//   - Migration 37 made the function family-aware for Tron: before it,
		//     the function hard-refused any address that was not
		//     `^0x[0-9a-f]{40}$` AND required `checked_address = lower(checked_address)`,
		//     and a Tron address is mixed-case base58check, so it failed BOTH
		//     tests -- no Tron sweep could take the lock at all, and the failure
		//     looked like a policy refusal, not a missing mutex.
		//   - Migration 86 added the "solana" arm: before it, every Solana
		//     reservation aborted with 23514 'address lane does not support
		//     namespace solana'.
		//   - Migration 102 added the "xrpl" arm the same way: before it, every
		//     XRPL reservation aborted with 23514 'address lane does not support
		//     namespace xrpl'.
		// Each per-chain reservation entrypoint carried its own copy of this
		// comment before Task 6 collapsed Tron, Solana and XRPL onto this shared
		// body; it is consolidated here because the three call sites no longer
		// exist. This repo has a standing hazard on this exact function: the
		// advisory-lock KEY must never change in a migration that adds a family,
		// because a changed key splits the mutex across a rolling deploy,
		// silently.
		if err := lockAndRequireFreeEVMLanes(tx, plan.BlockchainID, addresses); err != nil {
			return err
		}
		account, err := lockNativeReservationAccount(tx, session, plan.ChainAssetID)
		if err != nil {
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
			tx, request, blockchainID, 0, false,
		)
		if err != nil {
			return err
		}
		if !exists || persistedReservation.Amount.Cmp(amount) != 0 {
			return ErrReservationConflict
		}
		// Freshness is revalidated a second time, after the write. The quote was
		// taken before any of these locks existed, so the only moment its age is
		// authoritative is the moment the transaction is about to commit.
		if err := revalidateNativeReservationFreshness(tx, &base, *persisted); err != nil {
			return err
		}
		reserved = persistedReservation
		return nil
	})
	return reserved, replayed, normalizeReservationError(err)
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
		if databaseError.Code == "23514" &&
			databaseError.Message == "insufficient confirmed project asset balance for reservation" {
			return evmoutbound.ErrInsufficientBalance
		}
		if databaseError.Code == "23505" {
			return fmt.Errorf("%w: %w", ErrReservationConflict, err)
		}
	}
	return err
}

// CancelBeforeSign terminally releases every inert fee hold in a session.
// It is intentionally unavailable after any future signing state is added.
func (s *Store) CancelBeforeSign(
	ctx context.Context,
	sessionID uuid.UUID,
	cancelledBy string,
) (EVMSweepCancellation, bool, error) {
	cancelledBy = strings.TrimSpace(cancelledBy)
	if s == nil || s.db == nil || ctx == nil || sessionID == uuid.Nil ||
		cancelledBy == "" || len(cancelledBy) > 255 {
		return EVMSweepCancellation{}, false,
			errors.New("invalid EVM sweep cancellation request")
	}

	var cancellation EVMSweepCancellation
	var replayed bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		session, err := lockReservationSession(tx, sessionID)
		if err != nil {
			return err
		}
		if session.Status == models.EVMSweepSessionStatusCancelled {
			current, err := cancellationFromSession(session, cancelledBy)
			if err != nil {
				return err
			}
			if err := validateCancellationState(tx, sessionID, cancelledBy); err != nil {
				return err
			}
			cancellation, replayed = current, true
			return nil
		}
		if session.Status != models.EVMSweepSessionStatusQueued &&
			session.Status != models.EVMSweepSessionStatusPlanning &&
			session.Status != models.EVMSweepSessionStatusPlanned {
			return ErrSessionNotCancellable
		}

		if err := lockCancellationItems(tx, sessionID); err != nil {
			return err
		}
		executions, err := lockCancellableExecutions(tx, sessionID)
		if err != nil {
			return err
		}
		if err := lockCancellationAccounts(tx, sessionID); err != nil {
			return err
		}
		if err := cancelUnsignedExecutions(
			tx, sessionID, cancelledBy, len(executions),
		); err != nil {
			return err
		}
		if err := releaseCancellationReservations(tx, sessionID, cancelledBy); err != nil {
			return err
		}
		if err := cancelReservationItems(tx, sessionID); err != nil {
			return err
		}

		var row struct {
			SessionID        uuid.UUID `gorm:"column:session_id"`
			CancelledBy      string    `gorm:"column:cancelled_by"`
			CancelReasonCode string    `gorm:"column:cancel_reason_code"`
			CancelledAt      time.Time `gorm:"column:cancelled_at"`
		}
		result := tx.Raw(`
			WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
			UPDATE evm_sweep_sessions AS session
			   SET status = 'cancelled', cancelled_by = ?,
			       cancel_reason_code = ?, cancelled_at = db_time.now,
			       lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL, updated_at = db_time.now
			  FROM db_time
			 WHERE session.id = ?
			   AND session.status IN ('queued','planning','planned')
			   AND session.completed_at IS NULL
			 RETURNING session.id AS session_id, session.cancelled_by,
			           session.cancel_reason_code, session.cancelled_at
		`, cancelledBy, evmSweepSessionCancelReason, sessionID).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("cancel EVM sweep session before sign: %w", result.Error)
		}
		if result.RowsAffected != 1 || row.SessionID != sessionID || row.CancelledAt.IsZero() ||
			row.CancelledBy != cancelledBy || row.CancelReasonCode != evmSweepSessionCancelReason {
			return ErrCancellationConflict
		}
		cancellation = EVMSweepCancellation{
			SessionID: row.SessionID, CancelledBy: row.CancelledBy,
			CancelReasonCode: row.CancelReasonCode, CancelledAt: row.CancelledAt.UTC(),
		}
		return validateCancellationState(tx, sessionID, cancelledBy)
	})
	return cancellation, replayed, err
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

// findNativeReservation takes the network's identity as two values rather than
// the network struct, so the Tron reservation path can share it.
//
// replayFence is the EIP-155 chain id, or 0 off EIP-155 — the same convention
// the plan column uses since migration 34 made it nullable. It is compared with
// sameReplayFence, which treats 0 and SQL NULL as the same absence and refuses
// a stored 0.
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

// findERC20Reservation takes the network's identity as two values rather than
// the network struct, so the Tron TRC-20 reservation path can share it. See
// findNativeReservation for the replayFence convention.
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
	ProjectID          uuid.UUID `gorm:"column:project_id"`
	BlockchainID       uuid.UUID `gorm:"column:blockchain_id"`
	NativeChainAssetID uuid.UUID `gorm:"column:native_chain_asset_id"`
	// Nullable since migration 34, and scanned as a pointer for a practical
	// reason: database/sql refuses to convert NULL into a bare int64, so a
	// non-EVM plan read through this struct would fail with a scan error that
	// names a driver conversion rather than the chain.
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
		       item.project_id, plan.blockchain_id,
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
		plan.ProjectID == reservation.ProjectID &&
		plan.BlockchainID == reservation.BlockchainID &&
		plan.NativeChainAssetID == reservation.NativeChainAssetID &&
		plan.PlanGeneration == reservation.PlanGeneration &&
		reservation.Amount.Cmp(expected) == 0
}

type erc20ReservationPlanRow struct {
	PlanID             uuid.UUID `gorm:"column:plan_id"`
	ItemID             uuid.UUID `gorm:"column:item_id"`
	ObservationID      uuid.UUID `gorm:"column:observation_id"`
	ProjectID          uuid.UUID `gorm:"column:project_id"`
	BlockchainID       uuid.UUID `gorm:"column:blockchain_id"`
	NativeChainAssetID uuid.UUID `gorm:"column:native_chain_asset_id"`
	// Nullable since migration 34, and scanned as a pointer for a practical
	// reason: database/sql refuses to convert NULL into a bare int64, so a
	// non-EVM plan read through this struct would fail with a scan error that
	// names a driver conversion rather than the chain.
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
		       item.project_id, plan.blockchain_id, plan.native_chain_asset_id,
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
		plan.ProjectID == reservation.ProjectID &&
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
		reservation.ProjectID == uuid.Nil || reservation.BlockchainID == uuid.Nil ||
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

// lockReservationSessionForItem pins the session an item belongs to for the
// duration of a reservation or broadcast.
//
// # This is FOR UPDATE, and narrowing it to FOR SHARE DEADLOCKS
//
// The cost is real and known: one session covers every deposit wallet of a
// project/asset pair, and the broadcast path holds this lock while it talks to
// the node — so a reservation for a DIFFERENT item waits out a network round
// trip. That is what BroadcastTimeout < NodeTimeout exists to bound; the bound
// is the mitigation, not the fix.
//
// The obvious fix is FOR SHARE, and it was tried on 2026-07-27. It fails, for a
// reason worth writing down because three of the four supporting arguments are
// sound and the fourth is not obvious:
//
//   - This path really does only READ the session here.
//   - CancelBeforeSign really is a separate transaction taking FOR UPDATE, which
//     FOR SHARE would still block.
//   - Same-item races really are caught by uq_evm_sweep_fee_reservations_item
//     (UNIQUE on evm_sweep_item_id), surfacing as ErrReservationConflict.
//   - BUT the transaction does not end here. prepareNativePlan is called a few
//     lines below with update=true, and lockNativeObservationSession then takes
//     FOR UPDATE on THIS SAME ROW. Under FOR UPDATE that re-acquire is a no-op.
//     Under FOR SHARE it is a lock UPGRADE, and two concurrent reservations
//     upgrade into each other: 40P01, caught immediately by
//     TestEVMSweepReservationAndCancellationRacesRemainSingleOwner.
//
// So narrowing this lock is not a one-line change. It requires deciding whether
// the plan claim still needs an exclusive session lock, and proving that
// separately — which is what the audit meant by "needs review of shared EVM
// locking".
//
// LOCK TABLE ... IN ROW SHARE MODE above is only a deadlock-ordering device; it
// conflicts with EXCLUSIVE and ACCESS EXCLUSIVE and nothing else. This row lock
// is what serializes.
func lockReservationSessionForItem(
	tx *gorm.DB,
	itemID uuid.UUID,
) (reservationSessionRow, error) {
	if err := lockReservationSessionTable(tx); err != nil {
		return reservationSessionRow{}, err
	}
	var session reservationSessionRow
	result := tx.Raw(`
		SELECT session.id AS session_id, session.project_id,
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

func lockReservationSession(
	tx *gorm.DB,
	sessionID uuid.UUID,
) (reservationSessionRow, error) {
	var session reservationSessionRow
	result := tx.Raw(`
		SELECT id AS session_id, project_id, blockchain_id, chain_asset_id,
		       allowlist_revision, sweep_policy_digest, treasury_address,
		       planning_cutoff_at, planning_cursor, status,
		       lease_owner, lease_acquired_at, lease_expires_at,
		       cancelled_by, cancel_reason_code, cancelled_at
		  FROM evm_sweep_sessions
		 WHERE id = ?
		 FOR UPDATE
	`, sessionID).Scan(&session)
	if result.Error != nil {
		return reservationSessionRow{},
			fmt.Errorf("lock EVM sweep cancellation session: %w", result.Error)
	}
	if result.RowsAffected != 1 || session.SessionID != sessionID {
		return reservationSessionRow{}, ErrSessionNotCancellable
	}
	return session, nil
}

// reservationAddresses validates and de-duplicates the addresses whose lanes a
// reservation is about to lock.
//
// It resolves the network's family rather than taking one, because the values it
// returns are passed straight to acquire_evm_address_lane_lock, and migration 37
// requires those to be in the chain's canonical stored form. Folding here — which
// is what this did — produced, for a base58check address, a string the lock
// function now refuses outright: fail-closed, but the operator would see a
// reservation conflict rather than a case problem.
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
		 WHERE account.project_id = ? AND account.blockchain_id = ?
		   AND account.chain_asset_id = ? AND account.status = 'active'
		   AND asset.standard = 'native' AND asset.amount_model = 'atomic_integer'
		   AND asset.decimals BETWEEN 0 AND 255
		 ORDER BY account.id
		 FOR UPDATE OF account FOR SHARE OF asset
	`, session.ProjectID, session.BlockchainID, nativeChainAssetID).Scan(&account)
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
		claim.Freshness, claim.Observation.ObservedAt, claim.Observation.BlockPosition,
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
		claim.Freshness, claim.Observation.ObservedAt, claim.Observation.BlockPosition,
	); err != nil {
		return err
	}
	return erc20PlanQuoteFreshness(plan, *claim)
}

func markSweepItemReserved(tx *gorm.DB, itemID, sessionID uuid.UUID) error {
	result := tx.Exec(`
		UPDATE evm_sweep_items
		   SET status = 'reserved', updated_at = clock_timestamp()
		 WHERE id = ? AND session_id = ?
		   AND status = 'queued' AND skip_reason_code IS NULL
	`, itemID, sessionID)
	if result.Error != nil {
		return fmt.Errorf("reserve EVM sweep item: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrReservationConflict
	}
	return nil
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
			id, evm_sweep_item_id, project_id, blockchain_id,
			native_chain_asset_id, project_asset_account_id,
			native_plan_id, erc20_plan_id, plan_generation,
			amount, raw_amount, reservation_token, reserved_by,
			status, created_at, updated_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, ?, ?,
		       'active', db_time.now, db_time.now
		  FROM db_time
	`, reservationID, request.ItemID, session.ProjectID, session.BlockchainID,
		nativeChainAssetID, accountID, nativePlanID, erc20PlanID, planGeneration,
		amount.String(), amount.String(), request.ReservationToken, request.ReservedBy)
	if result.Error != nil {
		return fmt.Errorf("persist EVM sweep fee reservation: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrReservationConflict
	}
	return nil
}

func feeReservationID(planID, token uuid.UUID) uuid.UUID {
	name := append([]byte("evm-sweep-fee-reservation-v1"), token[:]...)
	return uuid.NewSHA1(planID, name)
}

func cancellationFromSession(
	session reservationSessionRow,
	cancelledBy string,
) (EVMSweepCancellation, error) {
	if session.CancelledBy == nil || *session.CancelledBy != cancelledBy ||
		session.CancelReasonCode == nil ||
		*session.CancelReasonCode != evmSweepSessionCancelReason ||
		session.CancelledAt == nil || session.CancelledAt.IsZero() ||
		session.LeaseOwner != nil || session.LeaseAcquiredAt != nil || session.LeaseExpiresAt != nil {
		return EVMSweepCancellation{}, ErrCancellationConflict
	}
	return EVMSweepCancellation{
		SessionID: session.SessionID, CancelledBy: *session.CancelledBy,
		CancelReasonCode: *session.CancelReasonCode, CancelledAt: session.CancelledAt.UTC(),
	}, nil
}

func validateCancellationState(
	tx *gorm.DB,
	sessionID uuid.UUID,
	cancelledBy string,
) error {
	var state struct {
		ItemsTerminal      bool `gorm:"column:items_terminal"`
		HoldsReleased      bool `gorm:"column:holds_released"`
		ExecutionsTerminal bool `gorm:"column:executions_terminal"`
		EvidenceAbsent     bool `gorm:"column:evidence_absent"`
		LanesReleased      bool `gorm:"column:lanes_released"`
	}
	result := tx.Raw(`
		SELECT NOT EXISTS (
			SELECT 1 FROM evm_sweep_items AS item
			 WHERE item.session_id = ?
			   AND item.status NOT IN ('skipped','cancelled')
		) AS items_terminal,
		NOT EXISTS (
			SELECT 1
			  FROM evm_sweep_fee_reservations AS reservation
			  JOIN evm_sweep_items AS item
			    ON item.id = reservation.evm_sweep_item_id
			 WHERE item.session_id = ?
			   AND (
			       reservation.status <> 'released' OR
			       reservation.release_reason_code IS DISTINCT FROM ? OR
			       reservation.released_by IS DISTINCT FROM ? OR
			       reservation.terminal_at IS NULL OR
			       reservation.terminal_at < reservation.created_at OR
			       reservation.updated_at < reservation.terminal_at
			   )
		) AS holds_released,
		NOT EXISTS (
			SELECT 1
			  FROM evm_sweep_leg_executions AS execution
			  JOIN evm_sweep_sessions AS session
			    ON session.id = execution.session_id
			 WHERE execution.session_id = ?
			   AND (
			       execution.status <> 'cancelled' OR
			       execution.lease_owner IS NOT NULL OR
			       execution.lease_acquired_at IS NOT NULL OR
			       execution.lease_expires_at IS NOT NULL OR
			       execution.cancelled_by IS DISTINCT FROM ? OR
			       execution.cancel_reason_code IS DISTINCT FROM ? OR
			       execution.cancelled_at IS NULL OR
			       execution.cancelled_at < execution.created_at OR
			       execution.updated_at < execution.cancelled_at OR
			       session.cancelled_at IS NULL OR
			       execution.cancelled_at > session.cancelled_at
			   )
		) AS executions_terminal,
		NOT EXISTS (
			SELECT 1
			  FROM evm_sweep_leg_executions AS execution
			 WHERE execution.session_id = ?
			   AND (
			       EXISTS (
			           SELECT 1
			             FROM evm_sweep_nonce_allocations AS allocation
			            WHERE allocation.evm_sweep_leg_execution_id = execution.id
			       ) OR EXISTS (
			           SELECT 1
			             FROM evm_sweep_signed_transaction_intents AS intent
			            WHERE intent.evm_sweep_leg_execution_id = execution.id
			       ) OR EXISTS (
			           SELECT 1
			             FROM evm_sweep_broadcast_attempts AS attempt
			            WHERE attempt.evm_sweep_leg_execution_id = execution.id
			       ) OR EXISTS (
			           SELECT 1
			             FROM evm_sweep_reconciliation_cases AS reconciliation
			            WHERE reconciliation.evm_sweep_leg_execution_id = execution.id
			       )
			   )
		) AS evidence_absent,
		NOT EXISTS (
			SELECT 1
			  FROM active_evm_address_lanes AS lane
			 WHERE lane.owner_kind = 'sweep'
			   AND lane.owner_id IN (
			       SELECT item.id FROM evm_sweep_items AS item
			        WHERE item.session_id = ?
			   )
		) AS lanes_released
	`, sessionID, sessionID, evmSweepFeeHoldCancellationCode, cancelledBy,
		sessionID, cancelledBy, evmSweepSessionCancelReason, sessionID, sessionID).
		Scan(&state)
	if result.Error != nil {
		return fmt.Errorf("validate cancelled EVM sweep session: %w", result.Error)
	}
	if result.RowsAffected != 1 || !state.ItemsTerminal ||
		!state.HoldsReleased || !state.ExecutionsTerminal ||
		!state.EvidenceAbsent || !state.LanesReleased {
		return ErrCancellationConflict
	}
	return nil
}

func lockCancellationItems(tx *gorm.DB, sessionID uuid.UUID) error {
	var rows []struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	result := tx.Raw(`
		SELECT id FROM evm_sweep_items
		 WHERE session_id = ?
		 ORDER BY id
		 FOR UPDATE
	`, sessionID).Scan(&rows)
	if result.Error != nil {
		return fmt.Errorf("lock EVM sweep cancellation items: %w", result.Error)
	}
	if result.RowsAffected != int64(len(rows)) {
		return ErrCancellationConflict
	}
	return nil
}

type cancellableExecutionRow struct {
	ID     uuid.UUID `gorm:"column:id"`
	Status string    `gorm:"column:status"`
}

func lockCancellableExecutions(
	tx *gorm.DB,
	sessionID uuid.UUID,
) ([]cancellableExecutionRow, error) {
	var executions []cancellableExecutionRow
	result := tx.Raw(`
		SELECT id, status
		  FROM evm_sweep_leg_executions
		 WHERE session_id = ?
		 ORDER BY evm_sweep_item_id, plan_generation, leg_ordinal, id
		 FOR UPDATE
	`, sessionID).Scan(&executions)
	if result.Error != nil {
		return nil, fmt.Errorf("lock EVM sweep cancellation executions: %w", result.Error)
	}
	if result.RowsAffected != int64(len(executions)) {
		return nil, ErrCancellationConflict
	}
	for _, execution := range executions {
		if execution.ID == uuid.Nil ||
			(execution.Status != "queued" && execution.Status != "signing") {
			return nil, ErrCancellationConflict
		}
	}

	var hasEvidence bool
	result = tx.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM evm_sweep_leg_executions AS execution
			 WHERE execution.session_id = ?
			   AND (
			       EXISTS (
			           SELECT 1
			             FROM evm_sweep_nonce_allocations AS allocation
			            WHERE allocation.evm_sweep_leg_execution_id = execution.id
			       ) OR EXISTS (
			           SELECT 1
			             FROM evm_sweep_signed_transaction_intents AS intent
			            WHERE intent.evm_sweep_leg_execution_id = execution.id
			       ) OR EXISTS (
			           SELECT 1
			             FROM evm_sweep_broadcast_attempts AS attempt
			            WHERE attempt.evm_sweep_leg_execution_id = execution.id
			       ) OR EXISTS (
			           SELECT 1
			             FROM evm_sweep_reconciliation_cases AS reconciliation
			            WHERE reconciliation.evm_sweep_leg_execution_id = execution.id
			       )
			   )
		)
	`, sessionID).Scan(&hasEvidence)
	if result.Error != nil {
		return nil, fmt.Errorf("check EVM sweep cancellation evidence: %w", result.Error)
	}
	if result.RowsAffected != 1 || hasEvidence {
		return nil, ErrCancellationConflict
	}
	return executions, nil
}

func cancelUnsignedExecutions(
	tx *gorm.DB,
	sessionID uuid.UUID,
	cancelledBy string,
	expected int,
) error {
	if expected == 0 {
		return nil
	}
	result := tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_leg_executions AS execution
		   SET status = 'cancelled',
		       lease_owner = NULL,
		       lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       failure_code = NULL,
		       attention_reason_code = NULL,
		       attention_requested_at = NULL,
		       cancelled_by = ?,
		       cancel_reason_code = ?,
		       cancelled_at = db_time.now,
		       updated_at = db_time.now
		  FROM db_time
		 WHERE execution.session_id = ?
		   AND execution.status IN ('queued','signing')
	`, cancelledBy, evmSweepSessionCancelReason, sessionID)
	if result.Error != nil {
		return fmt.Errorf("cancel unsigned EVM sweep executions: %w", result.Error)
	}
	if result.RowsAffected != int64(expected) {
		return ErrCancellationConflict
	}
	return nil
}

func lockCancellationAccounts(tx *gorm.DB, sessionID uuid.UUID) error {
	type accountIDRow struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	var accountRows []accountIDRow
	result := tx.Raw(`
		SELECT DISTINCT reservation.project_asset_account_id AS id
		  FROM evm_sweep_fee_reservations AS reservation
		  JOIN evm_sweep_items AS item
		    ON item.id = reservation.evm_sweep_item_id
		 WHERE item.session_id = ? AND reservation.status = 'active'
		 ORDER BY reservation.project_asset_account_id
	`, sessionID).Scan(&accountRows)
	if result.Error != nil {
		return fmt.Errorf("locate EVM sweep cancellation accounts: %w", result.Error)
	}
	if len(accountRows) == 0 {
		return nil
	}
	accountIDs := make([]uuid.UUID, len(accountRows))
	for index, row := range accountRows {
		accountIDs[index] = row.ID
		if row.ID == uuid.Nil {
			return ErrCancellationConflict
		}
	}
	var locked []accountIDRow
	result = tx.Raw(`
		SELECT id FROM project_asset_accounts
		 WHERE id IN ?
		 ORDER BY id
		 FOR UPDATE
	`, accountIDs).Scan(&locked)
	if result.Error != nil {
		return fmt.Errorf("lock EVM sweep cancellation accounts: %w", result.Error)
	}
	if len(locked) != len(accountIDs) || result.RowsAffected != int64(len(accountIDs)) {
		return ErrCancellationConflict
	}
	for index, row := range locked {
		if row.ID != accountIDs[index] {
			return ErrCancellationConflict
		}
	}
	return nil
}

func releaseCancellationReservations(
	tx *gorm.DB,
	sessionID uuid.UUID,
	cancelledBy string,
) error {
	result := tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_fee_reservations AS reservation
		   SET status = 'released', release_reason_code = ?, released_by = ?,
		       terminal_at = db_time.now, updated_at = db_time.now
		  FROM evm_sweep_items AS item, db_time
		 WHERE item.id = reservation.evm_sweep_item_id
		   AND item.session_id = ? AND reservation.status = 'active'
	`, evmSweepFeeHoldCancellationCode, cancelledBy, sessionID)
	if result.Error != nil {
		return fmt.Errorf("release EVM sweep fee reservations: %w", result.Error)
	}
	return nil
}

func cancelReservationItems(tx *gorm.DB, sessionID uuid.UUID) error {
	result := tx.Exec(`
		UPDATE evm_sweep_items
		   SET status = 'cancelled', updated_at = clock_timestamp()
		 WHERE session_id = ? AND status IN ('queued','reserved')
	`, sessionID)
	if result.Error != nil {
		return fmt.Errorf("cancel EVM sweep items before sign: %w", result.Error)
	}
	return nil
}
