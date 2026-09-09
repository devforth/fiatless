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
	// ErrSolanaPlanningNode reports the node is not the network this deployment
	// expects, or answered something a fee ceiling cannot be built from.
	ErrSolanaPlanningNode = errors.New("Solana sweep planning node identity is invalid")
)

// SolanaPlanningNetwork binds one admitted network to the node and deployment
// policy a Solana plan is quoted against.
type SolanaPlanningNetwork struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         SolanaSweepRPC
	policyDigest string
	// lamportsPerSignature is the cluster's base fee, hashed into policyDigest
	// so a change makes plans quoted before and after non-comparable.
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
	// Validated at construction so a bad price fails once, not per item.
	if _, err := solanaMaximumFeeLamports(SolanaFeeRequirement{
		LamportsPerSignature: lamportsPerSignature,
	}); err != nil {
		return SolanaPlanningNetwork{}, err
	}
	// The digest is derived from the price so the two cannot disagree.
	return SolanaPlanningNetwork{
		blockchainID: blockchainID, reference: reference, provider: provider,
		node: node, policyDigest: SolanaFeePolicyDigest(lamportsPerSignature),
		lamportsPerSignature: lamportsPerSignature,
	}, nil
}

// PlanSolanaNativeLeg fixes an immutable SOL consolidation plan for one observed
// item. prepareNativePlan and persistNativePlan are shared with EVM and Tron;
// the fee is a flat lamport cap, and calculateNativePlan is NOT reused: it
// computes amount = ceiling - retain - fee, but here the treasury pays the fee,
// so amount = ceiling - retain. ck_evm_sweep_native_plans_outcome encodes that,
// and the shared arithmetic would strand maximum_fee in every address forever.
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
			// nativePlanNeedsFee tests ceiling - retain, which IS the Solana
			// amount, so the test is exact.
			needsFee: nativePlanNeedsFee,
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

// quoteSolanaNativeFee prices one SOL consolidation.
func quoteSolanaNativeFee(
	ctx context.Context,
	claim nativePlanClaim,
	network SolanaPlanningNetwork,
	quoteStartedAt time.Time,
) (*referenceNativeFeeEvidence, error) {
	// Identity first: a node on the wrong cluster would quote a well-formed plan
	// for a chain the transaction never reaches.
	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return nil, err
	}
	if observedReference != network.reference {
		return nil, ErrSolanaPlanningNode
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
	// Anchored to the observation's canonical block, where the confirmed balance
	// was projected, not to the node's head.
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

// buildSolanaNativePlan renders the plan row in the shape the solana_lamports
// CHECK arms accept; every EVM fee field is explicitly zero.
func buildSolanaNativePlan(
	claim nativePlanClaim,
	network SolanaPlanningNetwork,
	fee *referenceNativeFeeEvidence,
) models.EVMSweepNativePlan {
	outcome, amount := calculateSolanaNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainAtomic,
	)
	plan := models.EVMSweepNativePlan{
		ID:             nativePlanID(claim.Item.ItemID, claim.Observation.ID),
		EVMSweepItemID: claim.Item.ItemID, BalanceObservationID: claim.Observation.ID,
		BlockchainID: claim.Session.BlockchainID, ChainAssetID: claim.Session.ChainAssetID,
		Outcome:       outcome,
		SourceAddress: claim.Item.SourceAddress,
		// Canonical since the session was opened.
		DestinationAddress: claim.Session.TreasuryAddress,
		// Zero off EIP-155; storedReplayFence renders it NULL.
		EIP155ChainID:            storedReplayFence(claim.Item.ChainID),
		SweepPolicyDigest:        claim.Session.SweepPolicyDigest,
		BalanceCeilingAtomic:     exactAtomic(claim.CeilingAtomic),
		MinimumSweepAmountAtomic: exactAtomic(claim.MinimumAtomic),
		RetainAmountAtomic:       exactAtomic(claim.RetainAtomic),
		FeePolicy:                "none",
		FeeMode:                  models.EVMSweepFeeModeNone,
		FeeObservedBaseFeeAtomic: exactAtomic(big.NewInt(0)),
		LegacyGasPriceAtomic:     exactAtomic(big.NewInt(0)),
		MaxPriorityFeeAtomic:     exactAtomic(big.NewInt(0)),
		MaxFeePerGasAtomic:       exactAtomic(big.NewInt(0)),
		MaximumFeeAtomic:         exactAtomic(big.NewInt(0)),
		AmountAtomic:             exactAtomic(amount),
	}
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
	// gas_limit stays 0: the solana_lamports fee-shape arm refuses anything else.
	plan.GasLimit = 0
	return plan
}

// calculateSolanaNativePlan is the conservation rule for a chain whose fee payer
// is not the signer: amount = ceiling - retain, with no fee term.
func calculateSolanaNativePlan(
	ceiling *big.Int,
	minimum *big.Int,
	retain *big.Int,
) (models.EVMSweepNativePlanOutcome, *big.Int) {
	if ceiling.Sign() == 0 {
		return models.EVMSweepNativePlanOutcomeZeroBalance, new(big.Int)
	}
	available := new(big.Int).Sub(new(big.Int).Set(ceiling), retain)
	if available.Sign() <= 0 || available.Cmp(minimum) <= 0 {
		return models.EVMSweepNativePlanOutcomeBelowThreshold, new(big.Int)
	}
	return models.EVMSweepNativePlanOutcomeTransfer, available
}

// validSolanaNativePlan cross-checks a persisted plan against the claim it was
// built from, so a replay cannot accept a plan built for different evidence.
func validSolanaNativePlan(
	plan models.EVMSweepNativePlan,
	claim nativePlanClaim,
	network SolanaPlanningNetwork,
) bool {
	if !sameNativePlanIdentity(plan, claim, claim.RetainAtomic) {
		return false
	}
	wantOutcome, wantAmount := calculateSolanaNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainAtomic,
	)
	if plan.Outcome != wantOutcome ||
		plan.AmountAtomic.Cmp(exactAtomic(wantAmount)) != 0 {
		return false
	}
	if plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		// A non-transfer plan quoted no fee, so every fee field must be inert.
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
	// The conservation identity, recomputed: the fee is not subtracted because
	// the treasury pays it.
	spent := new(big.Int).Add(
		plan.RetainAmountAtomic.Coefficient(), plan.AmountAtomic.Coefficient(),
	)
	return spent.Cmp(plan.BalanceCeilingAtomic.Coefficient()) == 0 &&
		plan.MaximumFeeAtomic.Coefficient().Sign() > 0
}
