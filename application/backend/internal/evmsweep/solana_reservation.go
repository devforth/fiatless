package evmsweep

import (
	"context"

	"fiatless/internal/models"
	"fiatless/internal/sweeps"

	"github.com/google/uuid"
)

// Only the deposit lane is locked; locking the fee-paying treasury would serialise every consolidation.
func (s *Store) ReserveLatestSolanaNativePlan(
	ctx context.Context,
	request ReservePlanRequest,
	network SolanaPlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	return reserveLatestNativePlan[nativePlanClaim](
		s, ctx, request, network.blockchainID, 0, SolanaProfile,
		func() bool { return validSolanaReservationNetwork(network) },
		func(
			ctx context.Context, itemID, observationID uuid.UUID,
		) (models.EVMSweepNativePlan, bool, error) {
			return s.PlanSolanaNativeLeg(ctx, itemID, observationID, network)
		},
		s.prepareNativePlan,
		func(plan models.EVMSweepNativePlan, claim nativePlanClaim) bool {
			return validSolanaNativePlan(plan, claim, network)
		},
	)
}

func (s *Store) ReserveLatestSolanaSPLPlan(
	ctx context.Context,
	request ReservePlanRequest,
	network SolanaPlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	return reserveLatestERC20Plan(
		s, ctx, request, network.blockchainID, 0, SolanaProfile,
		func() bool { return validSolanaReservationNetwork(network) },
		func(
			ctx context.Context, itemID, observationID uuid.UUID,
		) (models.EVMSweepERC20Plan, []models.EVMSweepERC20PlanLeg, error) {
			plan, legs, _, err := s.PlanSolanaSPLLegs(ctx, itemID, observationID, network)
			return plan, legs, err
		},
		func(persisted erc20PlanEvidence, claim erc20PlanClaim) bool {
			return validSolanaSPLPlan(persisted, claim, network)
		},
	)
}

func validSolanaReservationNetwork(network SolanaPlanningNetwork) bool {
	return network.blockchainID != uuid.Nil && !nilInterface(network.node) &&
		validObservationProvider(network.provider) &&
		matchesPOSIX(SolanaProfile.ReferencePattern, network.reference) &&
		matchesPOSIX(`^sha256:[0-9a-f]{64}$`, network.policyDigest) &&
		network.lamportsPerSignature > 0 &&
		network.lamportsPerSignature <= sweeps.SolanaMaxLamportsPerSignature
}
