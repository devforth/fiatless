package evmsweep

import (
	"context"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// baseNativePlanClaim projects an XRPL claim to the base evidence
// reserveLatestNativePlan's shared freshness checks were written against.
//
// xrplPlanClaim widens nativePlanClaim with the account-reserve evidence
// validXRPLNativePlan needs (ReserveDrops, RetainWithReserve) -- see
// prepareXRPLNativePlan. Go does not convert that wider struct to its
// embedded field's type on assignment, so this is what lets
// reserveLatestNativePlan hand the claim to nativePlanQuoteFreshness and
// revalidateNativeReservationFreshness, both of which take a concrete
// nativePlanClaim, without knowing XRPL widened it.
func (c xrplPlanClaim) baseNativePlanClaim() nativePlanClaim { return c.nativePlanClaim }

// ReserveLatestXRPLNativePlan fixes one XRP consolidation plan and takes its fee
// hold.
//
// It shares reserveLatestNativePlan with its Tron and Solana twins, which
// reuses every durable step the other three families use: the same replay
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
// It ALSO prepares its claim through prepareXRPLNativePlan rather than
// prepareNativePlan directly, because validXRPLNativePlan's reserve check
// needs evidence (ReserveDrops, RetainWithReserve) neither Tron's nor
// Solana's validator uses -- see baseNativePlanClaim.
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
	return reserveLatestNativePlan[xrplPlanClaim](
		s, ctx, request, network.blockchainID, XRPLProfile,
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
