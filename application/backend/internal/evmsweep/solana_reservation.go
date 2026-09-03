package evmsweep

import (
	"context"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// ReserveLatestSolanaNativePlan fixes one SOL consolidation plan and takes its
// fee hold.
//
// It shares reserveLatestNativePlan with its Tron and XRPL twins, which reuses
// every durable step the EVM path above uses: the same replay loader, the same
// session lock, the same address-lane mutex, the same account lock, the same
// freshness revalidation and the same insert. Three things differ:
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
	return reserveLatestNativePlan[nativePlanClaim](
		s, ctx, request, network.blockchainID, SolanaProfile,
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
// that covers its single leg.
//
// One leg means the hold and the leg's ceiling are the same number, which is why
// there is no aggregate to reconcile here. One leg also means one lane: the
// deposit address. The treasury signs nothing of its own on this chain, so its
// lane is not held -- see ReserveLatestSolanaNativePlan for why holding it would
// serialise every concurrent consolidation for no safety gain.
func (s *Store) ReserveLatestSolanaSPLPlan(
	ctx context.Context,
	request ReservePlanRequest,
	network SolanaPlanningNetwork,
) (EVMSweepFeeReservation, bool, error) {
	return reserveLatestERC20Plan(
		s, ctx, request, network.blockchainID, SolanaProfile,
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
