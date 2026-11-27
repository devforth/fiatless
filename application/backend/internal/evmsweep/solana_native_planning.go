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
)

// What a Solana plan row records of its fee.
const (
	solanaLamportsFeeMode = models.EVMSweepFeeMode("solana_lamports")
	solanaSweepFeePolicy  = "normal"
)

type SolanaPlanningNetwork struct {
	blockchainID         uuid.UUID
	reference            string
	provider             string
	node                 SolanaSweepRPC
	policyDigest         string
	lamportsPerSignature int64
}

func NewSolanaPlanningNetwork(
	blockchainID uuid.UUID,
	reference string,
	provider string,
	node SolanaSweepRPC,
	lamportsPerSignature int64,
) (SolanaPlanningNetwork, error) {
	provider = strings.TrimSpace(provider)
	if blockchainID == uuid.Nil || nilInterface(node) ||
		!validObservationProvider(provider) {
		return SolanaPlanningNetwork{}, errors.New("invalid Solana sweep planning network")
	}
	if !matchesPOSIX(SolanaProfile.ReferencePattern, reference) {
		return SolanaPlanningNetwork{}, fmt.Errorf(
			"%q is not a Solana runtime reference", reference,
		)
	}
	if _, err := sweeps.SolanaMaximumFeeLamports(sweeps.SolanaFeeRequirement{
		LamportsPerSignature: lamportsPerSignature,
	}); err != nil {
		return SolanaPlanningNetwork{}, err
	}
	return SolanaPlanningNetwork{
		blockchainID: blockchainID, reference: reference, provider: provider,
		node: node, policyDigest: SolanaFeePolicyDigest(lamportsPerSignature),
		lamportsPerSignature: lamportsPerSignature,
	}, nil
}

func (network SolanaPlanningNetwork) pricing() sweeps.ReferenceNetwork {
	return sweeps.ReferenceNetwork{BlockchainID: network.blockchainID, Reference: network.reference}
}

func (s *Store) PlanSolanaNativeLeg(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network SolanaPlanningNetwork,
) (models.EVMSweepNativePlan, bool, error) {
	return planReferenceNativeLeg(s, ctx, itemID, observationID,
		referenceNativeLegPlanner[nativePlanClaim]{
			blockchainID: network.blockchainID,
			profile:      SolanaProfile,
			nodeErr:      ErrSolanaPlanningNode,
			badRequest:   "invalid Solana native sweep planning request",
			validNetwork: func() bool {
				return validSolanaReservationNetwork(network)
			},
			prepare: s.prepareNativePlan,
			validate: func(plan models.EVMSweepNativePlan, claim nativePlanClaim) bool {
				return validSolanaNativePlan(plan, claim, network)
			},
			sameClaim: sameNativePlanClaim,
			price: func(ctx context.Context, claim nativePlanClaim, now sweeps.Clock) (sweeps.Plan, error) {
				return sweeps.PriceSolanaNative(ctx, network.node, network.pricing(), network.lamportsPerSignature,
					nativeHolding(claim, claim.RetainAtomic), now)
			},
			build: func(claim nativePlanClaim, priced sweeps.Plan) (models.EVMSweepNativePlan, error) {
				return buildSolanaNativePlan(claim, network, priced), nil
			},
		})
}

// No fee term in the amount: the treasury pays it, so amount = ceiling - retain.
func buildSolanaNativePlan(
	claim nativePlanClaim,
	network SolanaPlanningNetwork,
	priced sweeps.Plan,
) models.EVMSweepNativePlan {
	plan := newNativePlanShell(claim, nativeOutcome(priced.Verdict), priced.Amount, claim.RetainAtomic)
	if priced.Quote == nil {
		return plan
	}
	plan.FeeMode = solanaLamportsFeeMode
	plan.FeePolicy = solanaSweepFeePolicy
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

func validSolanaNativePlan(
	plan models.EVMSweepNativePlan,
	claim nativePlanClaim,
	network SolanaPlanningNetwork,
) bool {
	if !sameNativePlanIdentity(plan, claim, claim.RetainAtomic) {
		return false
	}
	wantOutcome, wantAmount := calculateNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainAtomic, nil,
	)
	if plan.Outcome != wantOutcome ||
		plan.AmountAtomic.Cmp(exactAtomic(wantAmount)) != 0 {
		return false
	}
	if plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		return plan.FeeMode == models.EVMSweepFeeModeNone &&
			plan.MaximumFeeAtomic.Cmp(exactAtomic(big.NewInt(0))) == 0
	}
	if plan.FeeMode != solanaLamportsFeeMode ||
		plan.FeeProvider != network.provider ||
		plan.FeePolicy != solanaSweepFeePolicy ||
		plan.FeePolicyDigest != network.policyDigest ||
		plan.FeeQuoteStartedAt == nil ||
		plan.FeeObservedBlockHash != claim.Observation.BlockHash ||
		plan.GasLimit != 0 {
		return false
	}
	// No fee in the sum: the treasury pays it.
	spent := new(big.Int).Add(
		plan.RetainAmountAtomic.Coefficient(), plan.AmountAtomic.Coefficient(),
	)
	return spent.Cmp(plan.BalanceCeilingAtomic.Coefficient()) == 0 &&
		plan.MaximumFeeAtomic.Coefficient().Sign() > 0
}
