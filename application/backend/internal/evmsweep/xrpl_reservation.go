package evmsweep

import (
	"context"
	"errors"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ReserveLatestXRPLNativePlan fixes one XRP consolidation plan and takes its fee
// hold.
//
// It reuses every durable step the other three families use: the same replay
// loader, the same session lock, the same address-lane mutex, the same account
// lock, the same freshness revalidation and the same insert. Three things
// differ:
//
//  1. the plan is built by PlanXRPLNativeLeg, whose retain carries the account
//     reserve;
//  2. it is validated by validXRPLNativePlan, because validNativePlan's fee
//     switch has `default: return false` and 'xrpl_drops' is not one of its arms
//     -- an XRPL plan sent through it would be refused as conflicting evidence
//     rather than as an unsupported fee model;
//  3. the replay fence is 0, i.e. absent, and sameReplayFence treats 0 and NULL
//     as the same absence while refusing a stored 0.
//
// # The lane mutex takes the DEPOSIT address only
//
// Not the treasury. On XRPL the treasury signs nothing during a consolidation --
// the deposit account signs its own Payment and burns its own fee -- so there is
// no second signing to serialise, and taking the treasury lane would serialise
// every concurrent XRPL consolidation behind one address for no safety gain.
//
// It DOES matter that the deposit address's lane is taken, and more here than
// anywhere else: XRPL sequences are strictly ordered per account, so two workers
// signing from one deposit account at one sequence produce two mutually
// exclusive transactions, and the loser burns attempts until its window closes.
func (s *Store) ReserveLatestXRPLNativePlan(
	ctx context.Context,
	request ReservePlanRequest,
	network XRPLPlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	request, err := normalizeReservePlanRequest(request)
	if err != nil || s == nil || s.db == nil || ctx == nil ||
		!validXRPLReservationNetwork(network) {
		return EVMSweepFeeReservation{}, false,
			errors.New("invalid XRPL native sweep reservation request")
	}

	reservation, found, err := s.findNativeReservation(
		ctx, request, network.blockchainID, 0,
	)
	if err != nil || found {
		return reservation, found, err
	}

	plan, _, err := s.PlanXRPLNativeLeg(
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

		claim, persisted, err := s.prepareXRPLNativePlan(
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
		if err := nativePlanQuoteFreshness(*persisted, claim.nativePlanClaim); err != nil {
			return err
		}
		if !validXRPLNativePlan(*persisted, claim, network) {
			return ErrReservationConflict
		}

		addresses, err := reservationAddresses(
			tx, plan.BlockchainID, []string{plan.SourceAddress},
		)
		if err != nil {
			return err
		}
		// The address-lane mutex. Migration 102 made acquire_evm_address_lane_lock
		// admit this namespace; before it, every XRPL reservation aborted with
		// 23514 'address lane does not support namespace xrpl', which reads as a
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
		if err := revalidateNativeReservationFreshness(
			tx, &claim.nativePlanClaim, *persisted,
		); err != nil {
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
		if err := revalidateNativeReservationFreshness(
			tx, &claim.nativePlanClaim, *persisted,
		); err != nil {
			return err
		}
		reserved = persistedReservation
		return nil
	})
	return reserved, replayed, normalizeReservationError(err)
}

// xrplSweepReservationSalt makes a reservation command a function of its item,
// so two workers racing one item issue the SAME command and the loser replays
// the winner's reservation instead of being refused after spending its node
// calls.
//
// It must never change for this family: a different salt for the same item is a
// different command, so an in-flight reservation would stop replaying and be
// refused as a conflict for as long as the item lives.
const xrplSweepReservationSalt = "xrpl-sweep-reservation:1"

// xrplSweepReservationToken derives that idempotency key.
func xrplSweepReservationToken(itemID uuid.UUID) uuid.UUID {
	return sweepReservationToken(itemID, xrplSweepReservationSalt)
}

func validXRPLReservationNetwork(network XRPLPlanningNetwork) bool {
	return network.blockchainID != uuid.Nil && !nilInterface(network.node) &&
		validObservationProvider(network.provider) &&
		matchesPOSIX(XRPLProfile.ReferencePattern, network.reference) &&
		matchesPOSIX(`^sha256:[0-9a-f]{64}$`, network.policyDigest) &&
		network.feeDrops > 0 && network.feeDrops <= xrplMaxFeeDrops
}
