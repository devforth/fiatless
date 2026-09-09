package evmsweep

import (
	"context"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// ReserveLatestTronNativePlan fixes one TRX sweep plan and takes its fee hold
// through reserveLatestNativePlan, shared with Solana and XRPL. The plan is
// built by PlanTronNativeLeg (bytes against governance prices) and validated by
// validTronNativePlan, because validNativePlan knows only the EVM fee modes;
// the replay fence is absent, which sameReplayFence pairs with a stored NULL.
func (s *Store) ReserveLatestTronNativePlan(
	ctx context.Context,
	request ReservePlanRequest,
	network TronPlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	return reserveLatestNativePlan[nativePlanClaim](
		s, ctx, request, network.blockchainID, 0, TronProfile,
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
// aggregate fee hold that covers both legs: the top-up exists only so the
// transfer can happen, and holding for one without the other would take a
// balance for a sweep never performed. Both legs' from-addresses go into the
// lane mutex, so two concurrent TRC-20 sweeps cannot plan top-ups against the
// same treasury balance.
func (s *Store) ReserveLatestTronTRC20Plan(
	ctx context.Context,
	request ReservePlanRequest,
	network TronPlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	return reserveLatestERC20Plan(
		s, ctx, request, network.blockchainID, 0, TronProfile,
		func() bool { return validTronReservationNetwork(network) },
		func(
			ctx context.Context, itemID, observationID uuid.UUID,
		) (models.EVMSweepERC20Plan, []models.EVMSweepERC20PlanLeg, error) {
			plan, legs, _, err := s.PlanTronTRC20Legs(ctx, itemID, observationID, network)
			return plan, legs, err
		},
		func(persisted erc20PlanEvidence, claim erc20PlanClaim) bool {
			return validTronTRC20Plan(persisted, claim, network)
		},
	)
}

func validTronReservationNetwork(network TronPlanningNetwork) bool {
	return network.blockchainID != uuid.Nil && !nilInterface(network.node) &&
		validObservationProvider(network.provider) &&
		matchesPOSIX(TronProfile.ReferencePattern, network.reference) &&
		matchesPOSIX(`^sha256:[0-9a-f]{64}$`, network.policyDigest)
}
