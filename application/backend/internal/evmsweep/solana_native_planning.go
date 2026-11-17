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
)

var (
	ErrSolanaPlanningNode = errors.New("Solana sweep planning node identity is invalid")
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
	if _, err := solanaMaximumFeeLamports(SolanaFeeRequirement{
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
			needsFee:  nativePlanNeedsFee,
			quote: func(
				ctx context.Context, claim nativePlanClaim, quoteStartedAt time.Time,
			) (*referenceNativeFeeEvidence, error) {
				return quoteSolanaNativeFee(ctx, claim, network, quoteStartedAt)
			},
			build: func(
				claim nativePlanClaim, fee *referenceNativeFeeEvidence,
			) (models.EVMSweepNativePlan, error) {
				return buildSolanaNativePlan(claim, network, fee), nil
			},
		})
}

func quoteSolanaNativeFee(
	ctx context.Context,
	claim nativePlanClaim,
	network SolanaPlanningNetwork,
	quoteStartedAt time.Time,
) (*referenceNativeFeeEvidence, error) {
	// Identity first: a node on the wrong cluster returns a well-formed quote for another chain.
	if err := onceABurst(ctx, network.blockchainID, func() error {
		observedReference, err := network.node.NetworkReference(ctx)
		if err != nil {
			return err
		}
		if observedReference != network.reference {
			return ErrSolanaPlanningNode
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if quoteStartedAt.IsZero() {
		return nil, errors.New("Solana fee quote requires a database timestamp")
	}
	// No account rent on the native path: the treasury system account exists.
	maximumFee, err := solanaMaximumFeeLamports(SolanaFeeRequirement{
		LamportsPerSignature: network.lamportsPerSignature,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSolanaPlanningNode, err)
	}
	// Anchored to the observation's canonical block, where the balance was projected, not the head.
	if claim.Observation.BlockHash == "" {
		return nil, fmt.Errorf(
			"%w: observation carries no canonical block hash", ErrSolanaPlanningNode,
		)
	}
	return &referenceNativeFeeEvidence{
		maximumFeeAtomic: maximumFee,
		quoteStartedAt:   quoteStartedAt,
		blockHash:        claim.Observation.BlockHash,
		blockPosition:    claim.Observation.BlockPosition,
	}, nil
}

func buildSolanaNativePlan(
	claim nativePlanClaim,
	network SolanaPlanningNetwork,
	fee *referenceNativeFeeEvidence,
) models.EVMSweepNativePlan {
	// No fee term: the treasury pays it, so amount = ceiling - retain.
	outcome, amount := calculateNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainAtomic, nil,
	)
	plan := newNativePlanShell(claim, outcome, amount, claim.RetainAtomic)
	if fee == nil {
		return plan
	}
	plan.FeeMode = solanaLamportsFeeMode
	plan.FeePolicy = solanaSweepFeePolicy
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
