package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrXRPLPlanningNode = errors.New("XRPL sweep planning node identity is invalid")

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
	if _, err := xrplMaximumFeeDrops(feeDrops); err != nil {
		return XRPLPlanningNetwork{}, err
	}
	return XRPLPlanningNetwork{
		blockchainID: blockchainID, reference: reference, provider: provider,
		node: node, policyDigest: XRPLFeePolicyDigest(feeDrops), feeDrops: feeDrops,
	}, nil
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
			needsFee: xrplPlanNeedsFee,
			quote: func(
				ctx context.Context, claim xrplPlanClaim, quoteStartedAt time.Time,
			) (*referenceNativeFeeEvidence, error) {
				return quoteXRPLNativeFee(ctx, claim, network, quoteStartedAt)
			},
			build: func(
				claim xrplPlanClaim, fee *referenceNativeFeeEvidence,
			) (models.EVMSweepNativePlan, error) {
				return buildXRPLNativePlan(claim, network, fee), nil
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
	retain, err := xrplRetainDrops(claim.RetainAtomic, reserveDrops)
	if err != nil {
		return xrplPlanClaim{}, nil, err
	}
	return xrplPlanClaim{
		nativePlanClaim: claim, ReserveDrops: reserveDrops, RetainWithReserve: retain,
	}, existing, nil
}

func quoteXRPLNativeFee(
	ctx context.Context,
	claim xrplPlanClaim,
	network XRPLPlanningNetwork,
	quoteStartedAt time.Time,
) (*referenceNativeFeeEvidence, error) {
	// Identity first: a node on the wrong network returns a well-formed quote for another chain.
	if err := onceABurst(ctx, network.blockchainID, func() error {
		observedReference, err := network.node.NetworkReference(ctx)
		if err != nil {
			return err
		}
		if observedReference != network.reference {
			return ErrXRPLPlanningNode
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if quoteStartedAt.IsZero() {
		return nil, errors.New("XRPL fee quote requires a database timestamp")
	}
	maximumFee, err := xrplMaximumFeeDrops(network.feeDrops)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrXRPLPlanningNode, err)
	}
	// Anchored to the observation's canonical ledger, where the balance was projected, not the head.
	if claim.Observation.BlockHash == "" {
		return nil, fmt.Errorf(
			"%w: observation carries no canonical ledger hash", ErrXRPLPlanningNode,
		)
	}
	return &referenceNativeFeeEvidence{
		maximumFeeAtomic: maximumFee,
		quoteStartedAt:   quoteStartedAt,
		blockHash:        claim.Observation.BlockHash,
		blockPosition:    claim.Observation.BlockPosition,
	}, nil
}

// Not nativePlanNeedsFee: with the policy retain alone, an account holding only its reserve looks sweepable.
func xrplPlanNeedsFee(claim xrplPlanClaim) bool {
	if claim.CeilingAtomic.Sign() == 0 {
		return false
	}
	afterRetain := new(big.Int).Sub(
		new(big.Int).Set(claim.CeilingAtomic), claim.RetainWithReserve,
	)
	return afterRetain.Cmp(claim.MinimumAtomic) > 0
}

func buildXRPLNativePlan(
	claim xrplPlanClaim,
	network XRPLPlanningNetwork,
	fee *referenceNativeFeeEvidence,
) models.EVMSweepNativePlan {
	var maximumFee *big.Int
	if fee != nil {
		maximumFee = big.NewInt(fee.maximumFeeAtomic)
	}
	outcome, amount := calculateNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainWithReserve, maximumFee,
	)
	// The reserve rides inside the retain, so the database's money CHECK enforces it.
	plan := newNativePlanShell(claim.nativePlanClaim, outcome, amount, claim.RetainWithReserve)
	if fee == nil {
		return plan
	}
	plan.FeeMode = xrplDropsFeeMode
	plan.FeePolicy = xrplSweepFeePolicy
	plan.FeeProvider = network.provider
	plan.FeePolicyDigest = network.policyDigest
	quoteStartedAt := fee.quoteStartedAt
	plan.FeeQuoteStartedAt = &quoteStartedAt
	plan.FeeObservedBlockHash = fee.blockHash
	plan.FeeObservedBlockPosition = fee.blockPosition
	plan.MaximumFeeAtomic = exactAtomic(big.NewInt(fee.maximumFeeAtomic))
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
