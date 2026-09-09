package evmsweep

import (
	"context"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// baseNativePlanClaim projects an XRPL claim to the nativePlanClaim the shared
// freshness checks take; Go does not convert the wider struct on assignment.
func (c xrplPlanClaim) baseNativePlanClaim() nativePlanClaim { return c.nativePlanClaim }

// ReserveLatestXRPLNativePlan fixes one XRP consolidation plan and takes its
// fee hold through reserveLatestNativePlan. The plan comes from
// PlanXRPLNativeLeg (retain carries the reserve) and is validated by
// validXRPLNativePlan, since validNativePlan has no 'xrpl_drops' arm and
// would refuse it as a conflict; the claim comes from prepareXRPLNativePlan
// for the reserve evidence. The lane mutex takes the deposit address only: the
// treasury signs nothing, and XRPL sequences are strictly ordered per account,
// so two workers signing from one deposit account produce mutually exclusive
// transactions.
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
		network.feeDrops > 0 && network.feeDrops <= xrplMaxFeeDrops
}
