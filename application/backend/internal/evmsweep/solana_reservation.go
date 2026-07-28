package evmsweep

import (
	"context"
	"errors"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ReserveLatestSolanaNativePlan fixes one SOL consolidation plan and takes its
// fee hold.
//
// It reuses every durable step the EVM and Tron paths use: the same replay
// loader, the same session lock, the same address-lane mutex, the same account
// lock, the same freshness revalidation and the same insert. Three things
// differ:
//
//  1. the plan is built by PlanSolanaNativeLeg, whose amount does not subtract
//     the fee, because the treasury pays it;
//  2. it is validated by validSolanaNativePlan, because validNativePlan's fee
//     switch has `default: return false` and 'solana_lamports' is not one of its
//     arms — a Solana plan sent through it would be refused as conflicting
//     evidence rather than as an unsupported fee model;
//  3. the replay fence is 0, i.e. absent, and sameReplayFence treats 0 and NULL
//     as the same absence while refusing a stored 0.
//
// # The lane mutex takes the DEPOSIT address only
//
// Not the treasury, and that is a deliberate difference from the Tron TRC-20
// path. There the treasury signs a top-up transaction of its own, so its lane
// must be held. Here the treasury only PAYS for a transaction the deposit wallet
// authorises, inside the same atomic transaction — there is no second signing to
// serialise, and taking the treasury lane would serialise every concurrent
// Solana consolidation behind one address for no safety gain.
func (s *Store) ReserveLatestSolanaNativePlan(
	ctx context.Context,
	request ReservePlanRequest,
	network SolanaPlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	request, err := normalizeReservePlanRequest(request)
	if err != nil || s == nil || s.db == nil || ctx == nil ||
		!validSolanaReservationNetwork(network) {
		return EVMSweepFeeReservation{}, false,
			errors.New("invalid Solana native sweep reservation request")
	}

	reservation, found, err := s.findNativeReservation(
		ctx, request, network.blockchainID, 0,
	)
	if err != nil || found {
		return reservation, found, err
	}

	plan, _, err := s.PlanSolanaNativeLeg(
		ctx, request.ItemID, request.ObservationID, network,
	)
	if err != nil {
		// The plan may have committed and the error arrived afterwards. Look for
		// the reservation before reporting a failure: reporting one that already
		// succeeded would strand the hold.
		if reservation, found, replayErr := s.findNativeReservation(
			ctx, request, network.blockchainID, 0,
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
			tx, request, network.blockchainID, 0, true,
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
			persisted == nil ||
			persisted.Outcome != models.EVMSweepNativePlanOutcomeTransfer ||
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
		if !validSolanaNativePlan(*persisted, claim, network) {
			return ErrReservationConflict
		}

		addresses, err := reservationAddresses(
			tx, plan.BlockchainID, []string{plan.SourceAddress},
		)
		if err != nil {
			return err
		}
		// The address-lane mutex. Migration 86 made acquire_evm_address_lane_lock
		// admit this namespace; before it, every Solana reservation aborted with
		// 23514 'address lane does not support namespace solana', which reads as a
		// validation bug rather than as "this chain was never admitted".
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
			tx, request, network.blockchainID, 0, false,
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
		if err := revalidateNativeReservationFreshness(tx, &claim, *persisted); err != nil {
			return err
		}
		reserved = persistedReservation
		return nil
	})
	return reserved, replayed, normalizeReservationError(err)
}

// ReserveLatestSolanaSPLPlan fixes one SPL consolidation plan and takes the hold
// that covers its single leg.
//
// One leg means the hold and the leg's ceiling are the same number, which is why
// there is no aggregate to reconcile here. The hold is still denominated in the
// NATIVE asset, because fees and rent are paid in lamports whichever token is
// being consolidated.
func (s *Store) ReserveLatestSolanaSPLPlan(
	ctx context.Context,
	request ReservePlanRequest,
	network SolanaPlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	request, err := normalizeReservePlanRequest(request)
	if err != nil || s == nil || s.db == nil || ctx == nil ||
		!validSolanaReservationNetwork(network) {
		return EVMSweepFeeReservation{}, false,
			errors.New("invalid Solana SPL sweep reservation request")
	}

	reservation, found, err := s.findERC20Reservation(
		ctx, request, network.blockchainID, 0,
	)
	if err != nil || found {
		return reservation, found, err
	}

	plan, legs, _, err := s.PlanSolanaSPLLegs(
		ctx, request.ItemID, request.ObservationID, network,
	)
	if err != nil {
		if reservation, found, replayErr := s.findERC20Reservation(
			ctx, request, network.blockchainID, 0,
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
			tx, request, network.blockchainID, 0, true,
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
		if !validSolanaSPLPlan(*persisted, claim, network) {
			return ErrReservationConflict
		}

		// One leg, so one lane: the deposit address. The treasury signs nothing
		// of its own on this chain, so its lane is not held — see
		// ReserveLatestSolanaNativePlan for why holding it would serialise every
		// concurrent consolidation for no safety gain.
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
			tx, request, network.blockchainID, 0, false,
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

func validSolanaReservationNetwork(network SolanaPlanningNetwork) bool {
	return network.blockchainID != uuid.Nil && !nilInterface(network.node) &&
		validObservationProvider(network.provider) &&
		matchesPOSIX(SolanaProfile.ReferencePattern, network.reference) &&
		matchesPOSIX(`^sha256:[0-9a-f]{64}$`, network.policyDigest) &&
		network.lamportsPerSignature > 0 &&
		network.lamportsPerSignature <= solanaMaxLamportsPerSignature
}
