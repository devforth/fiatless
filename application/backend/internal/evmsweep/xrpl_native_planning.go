package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"fiatless/internal/models"
	"fiatless/internal/sweeps"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// What an XRPL plan row records of its fee.
const (
	xrplDropsFeeMode   = models.EVMSweepFeeMode("xrpl_drops")
	xrplSweepFeePolicy = "normal"
)

type XRPLPlanningNetwork struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         XRPLSweepRPC
	policyDigest string
	feeDrops     int64
}

func NewXRPLPlanningNetwork(
	blockchainID uuid.UUID,
	reference string,
	provider string,
	node XRPLSweepRPC,
	feeDrops int64,
) (XRPLPlanningNetwork, error) {
	provider = strings.TrimSpace(provider)
	if blockchainID == uuid.Nil || nilInterface(node) ||
		!validObservationProvider(provider) {
		return XRPLPlanningNetwork{}, errors.New("invalid XRPL sweep planning network")
	}
	if !matchesPOSIX(XRPLProfile.ReferencePattern, reference) {
		return XRPLPlanningNetwork{}, fmt.Errorf(
			"%q is not an XRPL runtime reference", reference,
		)
	}
	if _, err := sweeps.XRPLMaximumFeeDrops(feeDrops); err != nil {
		return XRPLPlanningNetwork{}, err
	}
	return XRPLPlanningNetwork{
		blockchainID: blockchainID, reference: reference, provider: provider,
		node: node, policyDigest: XRPLFeePolicyDigest(feeDrops), feeDrops: feeDrops,
	}, nil
}

func (network XRPLPlanningNetwork) pricing() sweeps.ReferenceNetwork {
	return sweeps.ReferenceNetwork{BlockchainID: network.blockchainID, Reference: network.reference}
}

// Carries the reserve pinned to the observation: a replay that re-read it could refuse its own plan.
type xrplPlanClaim struct {
	nativePlanClaim
	ReserveDrops      int64
	RetainWithReserve *big.Int
}

func (s *Store) PlanXRPLNativeLeg(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network XRPLPlanningNetwork,
) (models.EVMSweepNativePlan, bool, error) {
	return planReferenceNativeLeg(s, ctx, itemID, observationID,
		referenceNativeLegPlanner[xrplPlanClaim]{
			blockchainID: network.blockchainID,
			profile:      XRPLProfile,
			nodeErr:      ErrXRPLPlanningNode,
			badRequest:   "invalid XRPL native sweep planning request",
			validNetwork: func() bool {
				return validXRPLReservationNetwork(network)
			},
			// Not prepareNativePlan: the reserve must be read in the same transaction as its claim.
			prepare: s.prepareXRPLNativePlan,
			validate: func(plan models.EVMSweepNativePlan, claim xrplPlanClaim) bool {
				return validXRPLNativePlan(plan, claim, network)
			},
			// A moved reserve invalidates the quote like a moved claim: the retain it was priced on changed.
			sameClaim: func(quoted, revalidated xrplPlanClaim) bool {
				return sameNativePlanClaim(
					quoted.nativePlanClaim, revalidated.nativePlanClaim,
				) && quoted.ReserveDrops == revalidated.ReserveDrops
			},
			// Not the policy retain alone: with it, an account holding only its reserve looks sweepable.
			price: func(ctx context.Context, claim xrplPlanClaim, now sweeps.Clock) (sweeps.Plan, error) {
				return sweeps.PriceXRPLNative(ctx, network.node, network.pricing(), network.feeDrops,
					nativeHolding(claim.nativePlanClaim, claim.RetainWithReserve), now)
			},
			build: func(claim xrplPlanClaim, priced sweeps.Plan) (models.EVMSweepNativePlan, error) {
				return buildXRPLNativePlan(claim, network, priced), nil
			},
		})
}

func (s *Store) prepareXRPLNativePlan(
	tx *gorm.DB,
	itemID uuid.UUID,
	observationID uuid.UUID,
	update bool,
) (xrplPlanClaim, *models.EVMSweepNativePlan, error) {
	claim, existing, err := s.prepareNativePlan(tx, itemID, observationID, update)
	if err != nil {
		return xrplPlanClaim{}, nil, err
	}
	reserveDrops, err := loadXRPLObservedReserve(
		tx, claim.Observation.ID, claim.Item.ItemID,
		claim.Session.BlockchainID, claim.Item.SourceAddress,
	)
	if err != nil {
		return xrplPlanClaim{}, nil, err
	}
	retain, err := sweeps.XRPLRetainDrops(claim.RetainAtomic, reserveDrops)
	if err != nil {
		return xrplPlanClaim{}, nil, err
	}
	return xrplPlanClaim{
		nativePlanClaim: claim, ReserveDrops: reserveDrops, RetainWithReserve: retain,
	}, existing, nil
}

func buildXRPLNativePlan(
	claim xrplPlanClaim,
	network XRPLPlanningNetwork,
	priced sweeps.Plan,
) models.EVMSweepNativePlan {
	// The reserve rides inside the retain, so the database's money CHECK enforces it.
	plan := newNativePlanShell(
		claim.nativePlanClaim, nativeOutcome(priced.Verdict), priced.Amount, claim.RetainWithReserve,
	)
	if priced.Quote == nil {
		return plan
	}
	plan.FeeMode = xrplDropsFeeMode
	plan.FeePolicy = xrplSweepFeePolicy
	plan.FeeProvider = network.provider
	plan.FeePolicyDigest = network.policyDigest
	quoteStartedAt := priced.Quote.StartedAt
	plan.FeeQuoteStartedAt = &quoteStartedAt
	plan.FeeObservedBlockHash = priced.Quote.BlockHash
	plan.FeeObservedBlockPosition = priced.Quote.BlockPosition
	plan.MaximumFeeAtomic = exactAtomic(priced.MaxFee)
	plan.GasLimit = 0
	return plan
}

// Recomputes the retain exactly: the trigger only refuses one below the reserve, not one too high.
func validXRPLNativePlan(
	plan models.EVMSweepNativePlan,
	claim xrplPlanClaim,
	network XRPLPlanningNetwork,
) bool {
	if !sameNativePlanIdentity(plan, claim.nativePlanClaim, claim.RetainWithReserve) ||
		plan.RetainAmountAtomic.Coefficient().Cmp(big.NewInt(claim.ReserveDrops)) < 0 {
		return false
	}
	var maximumFee *big.Int
	if plan.Outcome == models.EVMSweepNativePlanOutcomeTransfer {
		maximumFee = plan.MaximumFeeAtomic.Coefficient()
	}
	wantOutcome, wantAmount := calculateNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainWithReserve, maximumFee,
	)
	if plan.Outcome != wantOutcome ||
		plan.AmountAtomic.Cmp(exactAtomic(wantAmount)) != 0 {
		return false
	}
	if plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		return plan.FeeMode == models.EVMSweepFeeModeNone &&
			plan.MaximumFeeAtomic.Cmp(exactAtomic(big.NewInt(0))) == 0
	}
	if plan.FeeMode != xrplDropsFeeMode ||
		plan.FeeProvider != network.provider ||
		plan.FeePolicy != xrplSweepFeePolicy ||
		plan.FeePolicyDigest != network.policyDigest ||
		plan.FeeQuoteStartedAt == nil ||
		plan.FeeObservedBlockHash != claim.Observation.BlockHash ||
		plan.GasLimit != 0 {
		return false
	}
	if plan.MaximumFeeAtomic.Coefficient().Cmp(big.NewInt(network.feeDrops)) != 0 {
		return false
	}
	// The fee is in the sum: on XRPL the signing account burns it.
	spent := new(big.Int).Add(
		plan.RetainAmountAtomic.Coefficient(), plan.MaximumFeeAtomic.Coefficient(),
	)
	spent.Add(spent, plan.AmountAtomic.Coefficient())
	return spent.Cmp(plan.BalanceCeilingAtomic.Coefficient()) == 0
}
