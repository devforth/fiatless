package evmsweep

import (
	"context"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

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

// One hold covers both legs; both from-addresses are locked so two top-ups cannot share a treasury balance.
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
