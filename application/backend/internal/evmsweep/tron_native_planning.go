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
	// The digest is what binds a plan to the policy it was quoted under, and the
	// schema requires the sha256 form. An unset digest would produce a plan the
	// fee-shape CHECK refuses, after a node round trip.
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

// tronNativeFeeEvidence is a Tron fee quote in the form a plan row needs.
//
// It is a separate type from nativeFeeEvidence rather than a variant of it,
// because the two share no field that means the same thing: an EVM quote is a gas
// limit times a gas price observed at a block, and a Tron quote is a byte count
// times a governance price with no gas dimension at all. Forcing them into one
// struct would leave every EVM field zero on a Tron plan and invite a reader to
// treat the zeros as data.
type tronNativeFeeEvidence struct {
	maximumFeeSun  int64
	quoteStartedAt time.Time
	blockHash      string
	blockPosition  int64
}

// PlanTronNativeLeg fixes an immutable TRX sweep plan for one observed item.
//
// The durable machinery is shared with the EVM path verbatim -- prepareNativePlan
// locks and revalidates, calculateNativePlan does the conservation arithmetic, and
// persistNativePlan inserts. Only the fee quote differs, which is the only thing
// that genuinely differs: Tron prices a transaction by its byte count and its
// energy against two governance-set prices, with no gas dimension.
//
// calculateNativePlan is deliberately reused rather than reimplemented. It is
// where `ceiling = retain + maximum_fee + amount` comes from, and the schema
// enforces that identity with a CHECK — so a second implementation that drifted
// would not silently under-sweep, it would make every plan insert fail. Sharing
// it means the arithmetic cannot diverge in the first place.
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
	// A plan is immutable once written. Replaying must not re-quote: a second
	// quote at a different price would build different bytes for the same
	// generation, and persistNativePlan's read-back would reject it — after a
	// pointless node round trip.
	if existing != nil {
		// Freshness FIRST, exactly as the EVM twin does on all four of its replay
		// branches. A replay that only checks internal consistency happily hands
		// back a plan whose fee quote aged past the policy window, and the caller
		// then signs against a price the chain has moved away from. Both Tron
		// replay branches were missing this.
		if err := nativePlanQuoteFreshness(*existing, claim); err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		if !validTronNativePlan(*existing, claim, network) {
			return models.EVMSweepNativePlan{}, false, ErrNativePlanConflict
		}
		return *existing, true, nil
	}

	// Only quote when the item can actually be swept. An item below its threshold
	// before any fee is subtracted stays below it after, so the node call would be
	// wasted — and on a rate-limited public node that waste is the difference
	// between a planning pass completing and stalling.
	var fee *tronNativeFeeEvidence
	if nativePlanNeedsFee(claim) {
		// The quote is stamped from the DATABASE clock, never from this process's.
		// ck_evm_sweep_native_plans_fee_quote_started_at requires
		// fee_quote_started_at <= planned_at, and planned_at is clock_timestamp()
		// at insert. Stamping from Go would compare two unsynchronised clocks: any
		// forward skew in the application host makes the CHECK fail, intermittently
		// and with an error naming a timestamp rather than a clock.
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
		// The claim must be unchanged since the quote. A ceiling, minimum or
		// retain amount that moved means the observation or the policy changed
		// under us, and the fee was quoted against the old one.
		if !sameNativePlanClaim(claim, revalidated) {
			return ErrNativePlanStale
		}
		// A quote that aged past the policy window between the node call and this
		// transaction must not be written. The window is checked against the
		// REVALIDATED claim's database clock, so the comparison is between two
		// readings of the same clock.
		if fee != nil {
			if err := validatePendingQuoteFreshness(
				revalidated.Freshness, fee.quoteStartedAt,
			); err != nil {
				return err
			}
		}
		// The plan generation, which persistNativePlan does NOT derive for itself
		// -- PlanNativeLeg sets it before calling, and this path was not doing so.
		// A zero reaches ck_evm_sweep_native_plans_generation (plan_generation > 0)
		// and the INSERT is refused, so no Tron native plan could ever commit.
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
	// Identity first, before any price is read. A node on the wrong network would
	// return perfectly well-formed prices from a chain this plan will never be
	// broadcast to.
	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return nil, err
	}
	if observedReference != network.reference {
		return nil, ErrTronPlanningNode
	}

	// The caller stamped the clock BEFORE this call, never after. The planning
	// policy bounds how old a quote may be at insert time, and stamping after the
	// round trip would hide the round trip's own duration inside that window.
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
	// The quote is anchored to the observation's canonical block, not to the
	// node's head. That block is the one the confirmed balance was projected at,
	// so anchoring the fee anywhere else would let a plan pair a balance from one
	// block with a fee from another and still satisfy the conservation identity.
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

// buildTronNativePlan renders the plan row.
//
// Every EVM fee field is explicitly zero rather than left to the zero value, so
// that a reader comparing this against migration 34's `tron_resource` CHECK arm
// can see each required zero rather than infer it. The CHECK demands
// gas_limit = 0, both gas prices 0, the priority fee 0 and the base fee 0 — a
// non-zero in any of them would make a Tron plan claim an EVM fee dimension.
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
		// Already canonical: QueueSession writes the treasury through the profile.
		DestinationAddress: claim.Session.TreasuryAddress,
		// Zero off EIP-155, which the pairing trigger requires and the surviving
		// `> 0` CHECK makes NULL rather than 0 in the column.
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
	// Tron has no fee-policy dimension: both prices are set by governance, not by
	// a market, so there is no slow/normal/fast to choose between. 'normal' is
	// recorded because the CHECK requires one of the three and this is the only
	// behaviour the chain offers. If Tron ever gains a real choice -- staking
	// versus burning, say -- this is the field that has to grow, not a comment.
	plan.FeePolicy = tronSweepFeePolicy
	plan.FeeProvider = network.provider
	plan.FeePolicyDigest = network.policyDigest
	quoteStartedAt := fee.quoteStartedAt
	plan.FeeQuoteStartedAt = &quoteStartedAt
	plan.FeeObservedBlockHash = fee.blockHash
	plan.FeeObservedBlockPosition = fee.blockPosition
	plan.MaximumFeeAtomic = exactAtomic(big.NewInt(fee.maximumFeeSun))
	// gas_limit stays 0: Tron prices bandwidth by transaction size, and a
	// non-zero gas limit here is exactly what migration 34's tron_resource arm
	// refuses.
	plan.GasLimit = 0
	return plan, nil
}

// calculateTronNativePlan is calculateNativePlan with a plain fee amount.
//
// The EVM version takes an *evmoutbound.TransferFeeEstimate, which a Tron plan has
// no way to construct. The arithmetic is identical and is written once here in
// terms of the only thing that matters -- the maximum fee -- so the two cannot
// diverge on the conservation identity the schema enforces.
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
		// A Tron plan must carry NO EIP-155 fence, in both directions.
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
	// A transfer must be tron_resource, must carry its quote, and must satisfy
	// the conservation identity the schema also checks. Recomputing it here means
	// a plan that somehow satisfied the CHECK with the wrong amount is still
	// rejected on replay.
	if plan.FeeMode != models.EVMSweepFeeModeTronResource ||
		plan.FeeProvider != network.provider ||
		// The policy was written but never read back. The schema admits all three
		// speeds, so a plan carrying 'fast' would have satisfied every constraint
		// and every replay check while claiming a fee model this chain does not
		// have.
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
