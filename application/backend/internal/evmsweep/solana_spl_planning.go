package evmsweep

import (
	"bytes"
	"context"
	"math/big"

	"fiatless/internal/models"
	"fiatless/internal/sweeps"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Always one leg: the treasury pays fee and rent in the same transaction, so there is no top-up.
func (s *Store) PlanSolanaSPLLegs(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network SolanaPlanningNetwork,
) (models.EVMSweepERC20Plan, []models.EVMSweepERC20PlanLeg, bool, error) {
	return planReferenceTokenLegs(s, ctx, itemID, observationID,
		referenceTokenLegPlanner{
			blockchainID: network.blockchainID,
			profile:      SolanaProfile,
			nodeErr:      ErrSolanaSPLPlanNode,
			badRequest:   "invalid Solana SPL leg planning request",
			validNetwork: func() bool {
				return validSolanaReservationNetwork(network)
			},
			price: func(
				ctx context.Context, claim erc20PlanClaim, proposed erc20PlanEvidence,
			) (erc20PlanEvidence, error) {
				return priceSolanaSPLPlan(
					ctx, s.db.WithContext(ctx), claim, proposed, network,
				)
			},
			validate: func(evidence erc20PlanEvidence, claim erc20PlanClaim) bool {
				return validSolanaSPLPlan(evidence, claim, network)
			},
		})
}

func priceSolanaSPLPlan(
	ctx context.Context,
	db *gorm.DB,
	claim erc20PlanClaim,
	proposed erc20PlanEvidence,
	network SolanaPlanningNetwork,
) (erc20PlanEvidence, error) {
	priced, err := sweeps.PriceSolanaSPL(ctx, network.node, network.pricing(), network.lamportsPerSignature,
		tokenHolding(claim), planningClock(ctx, db))
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	quoteStartedAt := priced.Quote.StartedAt
	proposed.plan.FeePolicy = solanaSweepFeePolicy
	proposed.plan.FeePolicyDigest = network.policyDigest
	proposed.plan.FeeQuoteStartedAt = &quoteStartedAt
	proposed.legs = append(proposed.legs, buildSolanaSPLPlanLeg(
		proposed.plan, claim, priced.Legs[0].Data, network.provider, priced.MaxFee.Int64(),
	))
	proposed.plan.AggregateMaximumFeeAtomic = exactAtomic(priced.MaxFee)
	return proposed, nil
}

// ToAddress is the mint; the recipient token account is derived at signing, never stored.
func buildSolanaSPLPlanLeg(
	plan models.EVMSweepERC20Plan,
	claim erc20PlanClaim,
	calldata []byte,
	provider string,
	maximumFeeLamports int64,
) models.EVMSweepERC20PlanLeg {
	kind := models.EVMSweepERC20PlanLegKindTokenTransfer
	return models.EVMSweepERC20PlanLeg{
		ID: erc20PlanLegID(plan.ID, kind), ERC20PlanID: plan.ID,
		BlockchainID: plan.BlockchainID,
		Ordinal:      0, Kind: kind, DependsOnLegID: nil,
		FromAddress: plan.SourceAddress, ToAddress: plan.TokenContractAddress,
		ValueAtomic: exactAtomic(new(big.Int)), Calldata: bytes.Clone(calldata),
		CalldataDigest:           calldataDigest(calldata),
		FeeObservedBlockPosition: claim.Observation.BlockPosition,
		FeeObservedBlockHash:     claim.Observation.BlockHash,
		FeeObservedBaseFeeAtomic: exactAtomic(new(big.Int)),
		FeeProvider:              provider,
		FeeMode:                  solanaLamportsFeeMode,
		GasLimit:                 0,
		LegacyGasPriceAtomic:     exactAtomic(new(big.Int)),
		MaxPriorityFeeAtomic:     exactAtomic(new(big.Int)),
		MaxFeePerGasAtomic:       exactAtomic(new(big.Int)),
		MaximumFeeAtomic:         exactAtomic(big.NewInt(maximumFeeLamports)),
	}
}

// Recomputes the calldata: the schema cannot check it encodes this amount at this mint's scale.
func validSolanaSPLPlan(
	evidence erc20PlanEvidence,
	claim erc20PlanClaim,
	network SolanaPlanningNetwork,
) bool {
	plan := evidence.plan
	wantOutcome, wantAmount := calculateERC20Plan(
		claim.TokenCeiling, claim.MinimumAtomic, claim.RetainAtomic,
	)
	if !sameERC20PlanIdentity(plan, claim, wantOutcome, wantAmount) {
		return false
	}
	if wantOutcome != models.EVMSweepERC20PlanOutcomeTransfer {
		return len(evidence.legs) == 0 && plan.FeeQuoteStartedAt == nil &&
			plan.FeePolicy == "none" && plan.FeePolicyDigest == "" &&
			plan.AggregateMaximumFeeAtomic.IsZero()
	}
	if plan.FeeQuoteStartedAt == nil || plan.FeeQuoteStartedAt.After(plan.PlannedAt) ||
		plan.FeePolicy != solanaSweepFeePolicy ||
		plan.FeePolicyDigest != network.policyDigest ||
		len(evidence.legs) != 1 {
		return false
	}
	leg := evidence.legs[0]
	data, err := sweeps.SolanaSPLTransferData(
		plan.TokenAmountAtomic.Coefficient(), claim.Item.TokenDecimals,
	)
	if err != nil {
		return false
	}
	return leg.ERC20PlanID == plan.ID && leg.BlockchainID == plan.BlockchainID &&
		leg.ID == erc20PlanLegID(plan.ID, leg.Kind) &&
		leg.Kind == models.EVMSweepERC20PlanLegKindTokenTransfer &&
		leg.Ordinal == 0 && leg.DependsOnLegID == nil &&
		leg.FromAddress == plan.SourceAddress &&
		leg.ToAddress == plan.TokenContractAddress &&
		leg.ValueAtomic.IsZero() &&
		bytes.Equal(leg.Calldata, data) &&
		leg.CalldataDigest == calldataDigest(data) &&
		leg.FeeObservedBlockPosition == claim.Observation.BlockPosition &&
		leg.FeeObservedBlockHash == claim.Observation.BlockHash &&
		leg.FeeProvider == network.provider &&
		leg.FeeMode == solanaLamportsFeeMode &&
		leg.GasLimit == 0 &&
		leg.FeeObservedBaseFeeAtomic.IsZero() &&
		leg.LegacyGasPriceAtomic.IsZero() &&
		leg.MaxPriorityFeeAtomic.IsZero() &&
		leg.MaxFeePerGasAtomic.IsZero() &&
		leg.MaximumFeeAtomic.Exponent() == 0 &&
		leg.MaximumFeeAtomic.Cmp(exactAtomic(new(big.Int))) > 0 &&
		plan.AggregateMaximumFeeAtomic.Cmp(leg.MaximumFeeAtomic) == 0
}
