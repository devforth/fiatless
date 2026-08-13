package evmsweep

import (
	"context"
	"errors"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ReserveLatestTronNativePlan fixes one TRX sweep plan and takes its fee hold.
//
// It is the Tron twin of ReserveLatestNativePlan and shares reserveLatestNativePlan
// with its Solana and XRPL twins, which in turn reuses every durable step the
// EVM path above uses: the same replay loader, the same session lock, the
// same address-lane mutex, the same account lock, the same freshness
// revalidation and the same insert. Three things differ, and all three are
// the same difference wearing different clothes -- an EVM plan and a Tron
// plan price a transaction on incomparable models:
//
//  1. the plan is built by PlanTronNativeLeg, which quotes bytes against
//     governance prices rather than gas against a gas price;
//  2. it is validated by validTronNativePlan, because validNativePlan's fee
//     switch has `default: return false` and 'tron_resource' is not one of its
//     three arms -- a Tron plan sent through it would be refused as conflicting
//     evidence rather than as an unsupported fee model;
//  3. the replay fence is 0, i.e. absent. A Tron plan's eip155_chain_id is SQL
//     NULL, and sameReplayFence treats 0 and NULL as the same absence while
//     refusing a stored 0 -- which is the value a half-migrated row would hold.
//
// Native TRX only, matching PrepareTronSignedAttempt. A TRC-20 plan needs an
// ordered gas top-up leg first, which is separate work: see
// ReserveLatestTronTRC20Plan.
func (s *Store) ReserveLatestTronNativePlan(
	ctx context.Context,
	request ReservePlanRequest,
	network TronPlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	return reserveLatestNativePlan[nativePlanClaim](
		s, ctx, request, network.blockchainID, TronProfile,
		func() bool { return validTronReservationNetwork(network) },
		func(
			ctx context.Context, itemID, observationID uuid.UUID,
		) (models.EVMSweepNativePlan, bool, error) {
			return s.PlanTronNativeLeg(ctx, itemID, observationID, network)
		},
		s.prepareNativePlan,
		func(plan models.EVMSweepNativePlan, claim nativePlanClaim) bool {
			return validTronNativePlan(plan, claim, network)
		},
	)
}

// ReserveLatestTronTRC20Plan fixes one TRC-20 sweep plan and takes the single
// aggregate fee hold that covers BOTH its legs.
//
// One hold, not two. The gas top-up and the token transfer are separate
// transactions with separate fees, but they are one economic act: the top-up
// exists solely so the transfer can happen, and a deployment that held for the
// transfer and then failed to fund the top-up would have taken a customer's
// balance for a sweep it never performed. The schema enforces this -- the fee
// hold fans out over its legs -- and the aggregate is what
// priceTronTRC20Plan computes.
//
// Both legs' FROM addresses go into the lane mutex, so the treasury lane is held
// for the duration too. That is what stops two concurrent TRC-20 sweeps from
// each planning a top-up against the same treasury balance.
func (s *Store) ReserveLatestTronTRC20Plan(
	ctx context.Context,
	request ReservePlanRequest,
	network TronPlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	request, err := normalizeReservePlanRequest(request)
	if err != nil || s == nil || s.db == nil || ctx == nil ||
		!validTronReservationNetwork(network) {
		return EVMSweepFeeReservation{}, false,
			errors.New("invalid Tron TRC-20 sweep reservation request")
	}

	reservation, found, err := s.findERC20Reservation(
		ctx, request, network.blockchainID, 0,
	)
	if err != nil || found {
		return reservation, found, err
	}

	plan, legs, _, err := s.PlanTronTRC20Legs(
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
		if !validTronTRC20Plan(*persisted, claim, network) {
			return ErrReservationConflict
		}

		// Every leg's source address takes a lane. On a two-leg plan that is the
		// treasury and the deposit address; on a one-leg plan just the deposit
		// address.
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
		// The hold is denominated in the NATIVE asset, because fees are paid in
		// TRX regardless of which token is being swept.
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

func validTronReservationNetwork(network TronPlanningNetwork) bool {
	return network.blockchainID != uuid.Nil && !nilInterface(network.node) &&
		validObservationProvider(network.provider) &&
		matchesPOSIX(TronProfile.ReferencePattern, network.reference) &&
		matchesPOSIX(`^sha256:[0-9a-f]{64}$`, network.policyDigest)
}
