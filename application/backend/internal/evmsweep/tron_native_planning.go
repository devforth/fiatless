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

var (
	// ErrTronPlanningNode reports the node is not the network this deployment
	// expects, or answered something a fee ceiling cannot be built from.
	ErrTronPlanningNode = errors.New("Tron sweep planning node identity is invalid")
	// ErrNoTronPlanItem reports there is no eligible Tron item to plan.
	ErrNoTronPlanItem = errors.New("no eligible Tron native sweep item")
)

// TronPlanningNetwork binds one admitted network to the node and deployment
// policy a Tron plan is quoted against.
type TronPlanningNetwork struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         TronSweepRPC
	policyDigest string
}

func NewTronPlanningNetwork(
	blockchainID uuid.UUID,
	reference string,
	provider string,
	node TronSweepRPC,
	policyDigest string,
) (TronPlanningNetwork, error) {
	provider = strings.TrimSpace(provider)
	if blockchainID == uuid.Nil || nilInterface(node) ||
		!validObservationProvider(provider) {
		return TronPlanningNetwork{}, errors.New("invalid Tron sweep planning network")
	}
	if !matchesPOSIX(TronProfile.ReferencePattern, reference) {
		return TronPlanningNetwork{}, fmt.Errorf(
			"%q is not a Tron runtime reference", reference,
		)
	}
	// The schema requires the sha256 form; an unset digest fails the fee-shape
	// CHECK after a node round trip.
	if !matchesPOSIX(`^sha256:[0-9a-f]{64}$`, policyDigest) {
		return TronPlanningNetwork{}, fmt.Errorf(
			"Tron sweep planning requires a sha256 fee policy digest, got %q", policyDigest,
		)
	}
	return TronPlanningNetwork{
		blockchainID: blockchainID, reference: reference, provider: provider,
		node: node, policyDigest: policyDigest,
	}, nil
}

// tronNativeFeeEvidence is a Tron fee quote in the form a plan row needs: bytes
// times a governance price with no gas dimension, so it shares no field with
// nativeFeeEvidence.
type tronNativeFeeEvidence struct {
	maximumFeeSun  int64
	quoteStartedAt time.Time
	blockHash      string
	blockPosition  int64
}

// PlanTronNativeLeg fixes an immutable TRX sweep plan for one observed item.
// prepareNativePlan and persistNativePlan are shared with EVM, and the
// conservation arithmetic (ceiling = retain + maximum_fee + amount, which the
// schema CHECKs) is calculateTronNativePlan; only the fee quote differs.
func (s *Store) PlanTronNativeLeg(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network TronPlanningNetwork,
) (models.EVMSweepNativePlan, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		observationID == uuid.Nil || network.blockchainID == uuid.Nil ||
		nilInterface(network.node) {
		return models.EVMSweepNativePlan{}, false,
			errors.New("invalid Tron native sweep planning request")
	}

	// First transaction: claim the item and read any plan that already exists.
	var claim nativePlanClaim
	var existing *models.EVMSweepNativePlan
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		prepared, persisted, err := s.prepareNativePlan(tx, itemID, observationID, false)
		if err != nil {
			return err
		}
		claim, existing = prepared, persisted
		return nil
	})
	if err != nil {
		return models.EVMSweepNativePlan{}, false, err
	}
	if claim.Session.BlockchainID != network.blockchainID ||
		claim.Item.Namespace != TronProfile.Namespace ||
		claim.Item.ChainID != 0 {
		return models.EVMSweepNativePlan{}, false, ErrTronPlanningNode
	}
	// A plan is immutable once written; a replay must not re-quote. Freshness
	// first, or a replay hands back a quote that aged past the policy window.
	if existing != nil {
		if err := nativePlanQuoteFreshness(*existing, claim); err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		if !validTronNativePlan(*existing, claim, network) {
			return models.EVMSweepNativePlan{}, false, ErrNativePlanConflict
		}
		return *existing, true, nil
	}

	// Only quote when the item can be swept: below the threshold before the fee
	// stays below it after, and the node round trip would be wasted.
	var fee *tronNativeFeeEvidence
	if nativePlanNeedsFee(claim) {
		// Database clock: ck_evm_sweep_native_plans_fee_quote_started_at requires
		// fee_quote_started_at <= planned_at, and planned_at is clock_timestamp().
		quoteStartedAt, err := loadPlanningDatabaseTime(s.db.WithContext(ctx))
		if err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		quoted, err := quoteTronNativeFee(ctx, claim, network, quoteStartedAt)
		if err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		fee = quoted
	}

	proposed, err := buildTronNativePlan(claim, network, fee)
	if err != nil {
		return models.EVMSweepNativePlan{}, false, err
	}

	// Second transaction: revalidate everything and insert.
	var plan models.EVMSweepNativePlan
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		revalidated, persisted, err := s.prepareNativePlan(tx, itemID, observationID, true)
		if err != nil {
			return err
		}
		if persisted != nil {
			if err := nativePlanQuoteFreshness(*persisted, revalidated); err != nil {
				return err
			}
			if !validTronNativePlan(*persisted, revalidated, network) {
				return ErrNativePlanConflict
			}
			plan, replayed = *persisted, true
			return nil
		}
		// A claim that moved means the fee was quoted against the old one.
		if !sameNativePlanClaim(claim, revalidated) {
			return ErrNativePlanStale
		}
		// Freshness against the revalidated claim's database clock, so both
		// readings come from one clock.
		if fee != nil {
			if err := validatePendingQuoteFreshness(
				revalidated.Freshness, fee.quoteStartedAt,
			); err != nil {
				return err
			}
		}
		// persistNativePlan does not derive the generation; a zero is refused by
		// ck_evm_sweep_native_plans_generation.
		generation, err := nextNativePlanGeneration(
			tx, itemID, revalidated.Observation,
		)
		if err != nil {
			return err
		}
		proposed.PlanGeneration = generation
		written, wasReplay, err := persistNativePlan(tx, revalidated, proposed)
		if err != nil {
			return err
		}
		plan, replayed = written, wasReplay
		return nil
	})
	return plan, replayed, err
}

// quoteTronNativeFee prices one TRX transfer at the node's current prices.
func quoteTronNativeFee(
	ctx context.Context,
	claim nativePlanClaim,
	network TronPlanningNetwork,
	quoteStartedAt time.Time,
) (*tronNativeFeeEvidence, error) {
	// Identity first: a node on the wrong network returns well-formed prices for
	// a chain this plan never reaches.
	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return nil, err
	}
	if observedReference != network.reference {
		return nil, ErrTronPlanningNode
	}

	// Stamped before the round trip, so its duration counts against the window.
	if quoteStartedAt.IsZero() {
		return nil, errors.New("Tron fee quote requires a database timestamp")
	}
	prices, err := network.node.FeePricesAtHead(ctx)
	if err != nil {
		return nil, err
	}
	maximumFeeSun, err := tronMaximumFeeSun(TronNativeTransferRequirement(), prices)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTronPlanningNode, err)
	}
	// Anchored to the observation's canonical block, where the confirmed balance
	// was projected, not to the node's head.
	if claim.Observation.BlockHash == "" {
		return nil, fmt.Errorf("%w: observation carries no canonical block hash", ErrTronPlanningNode)
	}
	return &tronNativeFeeEvidence{
		maximumFeeSun:  maximumFeeSun,
		quoteStartedAt: quoteStartedAt,
		blockHash:      claim.Observation.BlockHash,
		blockPosition:  claim.Observation.BlockPosition,
	}, nil
}

// buildTronNativePlan renders the plan row in the shape the tron_resource CHECK
// arm accepts; every EVM fee field is explicitly zero.
func buildTronNativePlan(
	claim nativePlanClaim,
	network TronPlanningNetwork,
	fee *tronNativeFeeEvidence,
) (models.EVMSweepNativePlan, error) {
	var maximumFee *big.Int
	if fee != nil {
		maximumFee = big.NewInt(fee.maximumFeeSun)
	}
	outcome, amount := calculateTronNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainAtomic, maximumFee,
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
		return plan, nil
	}
	plan.FeeMode = models.EVMSweepFeeModeTronResource
	// 'normal' because the CHECK requires one of three speeds and governance
	// pricing offers no choice; if Tron gains one, this field has to grow.
	plan.FeePolicy = tronSweepFeePolicy
	plan.FeeProvider = network.provider
	plan.FeePolicyDigest = network.policyDigest
	quoteStartedAt := fee.quoteStartedAt
	plan.FeeQuoteStartedAt = &quoteStartedAt
	plan.FeeObservedBlockHash = fee.blockHash
	plan.FeeObservedBlockPosition = fee.blockPosition
	plan.MaximumFeeAtomic = exactAtomic(big.NewInt(fee.maximumFeeSun))
	// gas_limit stays 0: the tron_resource fee-shape arm refuses anything else.
	plan.GasLimit = 0
	return plan, nil
}

// calculateTronNativePlan is calculateNativePlan with a plain fee amount: the
// EVM version takes an *evmoutbound.TransferFeeEstimate a Tron plan cannot
// construct. The conservation identity is the one the schema enforces.
func calculateTronNativePlan(
	ceiling *big.Int,
	minimum *big.Int,
	retain *big.Int,
	maximumFee *big.Int,
) (models.EVMSweepNativePlanOutcome, *big.Int) {
	if ceiling.Sign() == 0 {
		return models.EVMSweepNativePlanOutcomeZeroBalance, new(big.Int)
	}
	available := new(big.Int).Sub(new(big.Int).Set(ceiling), retain)
	if maximumFee != nil {
		available.Sub(available, maximumFee)
	}
	if available.Sign() <= 0 || available.Cmp(minimum) <= 0 {
		return models.EVMSweepNativePlanOutcomeBelowThreshold, new(big.Int)
	}
	return models.EVMSweepNativePlanOutcomeTransfer, available
}

// validTronNativePlan cross-checks a persisted plan against the claim it was
// built from, so a replay cannot accept a plan built for different evidence.
func validTronNativePlan(
	plan models.EVMSweepNativePlan,
	claim nativePlanClaim,
	network TronPlanningNetwork,
) bool {
	if plan.ID != nativePlanID(claim.Item.ItemID, claim.Observation.ID) ||
		plan.EVMSweepItemID != claim.Item.ItemID ||
		plan.BalanceObservationID != claim.Observation.ID ||
		plan.PlanGeneration <= 0 ||
		plan.BlockchainID != claim.Session.BlockchainID ||
		plan.ChainAssetID != claim.Session.ChainAssetID ||
		plan.SourceAddress != claim.Item.SourceAddress ||
		plan.DestinationAddress != claim.Session.TreasuryAddress ||
		// No EIP-155 fence, in both directions.
		!sameReplayFence(plan.EIP155ChainID, claim.Item.ChainID) ||
		plan.SweepPolicyDigest != claim.Session.SweepPolicyDigest ||
		plan.BalanceCeilingAtomic.Cmp(exactAtomic(claim.CeilingAtomic)) != 0 ||
		plan.MinimumSweepAmountAtomic.Cmp(exactAtomic(claim.MinimumAtomic)) != 0 ||
		plan.RetainAmountAtomic.Cmp(exactAtomic(claim.RetainAtomic)) != 0 {
		return false
	}
	if plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		// A non-transfer plan quoted no fee, so every fee field must be inert.
		return plan.FeeMode == models.EVMSweepFeeModeNone &&
			plan.MaximumFeeAtomic.Cmp(exactAtomic(big.NewInt(0))) == 0 &&
			plan.AmountAtomic.Cmp(exactAtomic(big.NewInt(0))) == 0
	}
	// Recomputed rather than trusted, so a wrong amount is refused on replay.
	if plan.FeeMode != models.EVMSweepFeeModeTronResource ||
		plan.FeeProvider != network.provider ||
		// The schema admits all three speeds; only 'normal' is this chain's.
		plan.FeePolicy != tronSweepFeePolicy ||
		plan.FeePolicyDigest != network.policyDigest ||
		plan.FeeQuoteStartedAt == nil ||
		plan.FeeObservedBlockHash != claim.Observation.BlockHash ||
		plan.GasLimit != 0 {
		return false
	}
	spent := new(big.Int).Add(
		plan.RetainAmountAtomic.Coefficient(), plan.MaximumFeeAtomic.Coefficient(),
	)
	spent.Add(spent, plan.AmountAtomic.Coefficient())
	return spent.Cmp(plan.BalanceCeilingAtomic.Coefficient()) == 0
}
