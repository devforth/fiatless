package evmsweep

import (
	"context"

	"fiatless/internal/models"
	"fiatless/internal/sweeps"

	"github.com/google/uuid"
)

func (c xrplPlanClaim) baseNativePlanClaim() nativePlanClaim { return c.nativePlanClaim }

// Only the deposit address's lane is locked: the treasury signs nothing on XRPL.
func (s *Store) ReserveLatestXRPLNativePlan(
	ctx context.Context,
	request ReservePlanRequest,
	network XRPLPlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	return reserveLatestNativePlan[xrplPlanClaim](
		s, ctx, request, network.blockchainID, 0, XRPLProfile,
		func() bool { return validXRPLReservationNetwork(network) },
		func(
			ctx context.Context, itemID, observationID uuid.UUID,
		) (models.EVMSweepNativePlan, bool, error) {
			return s.PlanXRPLNativeLeg(ctx, itemID, observationID, network)
		},
		s.prepareXRPLNativePlan,
		func(plan models.EVMSweepNativePlan, claim xrplPlanClaim) bool {
			return validXRPLNativePlan(plan, claim, network)
		},
	)
}

func validXRPLReservationNetwork(network XRPLPlanningNetwork) bool {
	return network.blockchainID != uuid.Nil && !nilInterface(network.node) &&
		validObservationProvider(network.provider) &&
		matchesPOSIX(XRPLProfile.ReferencePattern, network.reference) &&
		matchesPOSIX(`^sha256:[0-9a-f]{64}$`, network.policyDigest) &&
		network.feeDrops > 0 && network.feeDrops <= sweeps.XRPLMaxFeeDrops
}
