package evmsweep

import (
	"context"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// ReserveLatestSolanaNativePlan fixes one SOL consolidation plan and takes its
// fee hold through reserveLatestNativePlan, shared with Tron and XRPL. The plan
// is built by PlanSolanaNativeLeg (no fee subtracted; the treasury pays it) and
// validated by validSolanaNativePlan, because validNativePlan knows only the EVM
// fee modes. The lane mutex takes the deposit address only: unlike a Tron
// top-up, the treasury signs no transaction of its own here, so holding its
// lane would serialise every concurrent consolidation for no safety gain.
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

// ReserveLatestSolanaSPLPlan fixes one SPL consolidation plan and takes the hold
// that covers its single leg, so the hold and the leg's ceiling are one number.
// Only the deposit address's lane is held; see ReserveLatestSolanaNativePlan.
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
		network.lamportsPerSignature <= solanaMaxLamportsPerSignature
}
