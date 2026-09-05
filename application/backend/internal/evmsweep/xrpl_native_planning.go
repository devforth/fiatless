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

// ErrXRPLPlanningNode reports the node is not the network this deployment
// expects, or answered something a fee ceiling cannot be built from.
var ErrXRPLPlanningNode = errors.New("XRPL sweep planning node identity is invalid")

// XRPLPlanningNetwork binds one admitted network to the node and deployment
// policy an XRPL plan is quoted against.
type XRPLPlanningNetwork struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         XRPLSweepRPC
	policyDigest string
	// feeDrops is what a consolidation offers to burn; XRPLFeePolicyDigest
	// hashes it, so a change makes earlier plans non-comparable.
	feeDrops int64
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
	// Validated at construction so a misconfigured offer fails at startup, not
	// per item after an observation and two node round trips.
	if _, err := xrplMaximumFeeDrops(feeDrops); err != nil {
		return XRPLPlanningNetwork{}, err
	}
	// The digest is derived from the fee so the two cannot disagree.
	return XRPLPlanningNetwork{
		blockchainID: blockchainID, reference: reference, provider: provider,
		node: node, policyDigest: XRPLFeePolicyDigest(feeDrops), feeDrops: feeDrops,
	}, nil
}

// xrplNativeFeeEvidence is an XRPL fee quote in the form a plan row needs: a
// flat drops cap with no gas or resource dimension, so it shares no field with
// the other families' evidence types.
type xrplNativeFeeEvidence struct {
	maximumFeeDrops int64
	quoteStartedAt  time.Time
	blockHash       string
	blockPosition   int64
}

// xrplPlanClaim is a native planning claim plus the account reserve pinned to
// its observation. Every consumer must see the same reserve; a replay that
// re-read it could refuse the plan it is replaying.
type xrplPlanClaim struct {
	nativePlanClaim
	// ReserveDrops is what the ledger will not let this account spend below, as
	// the database's own generated column computed it.
	ReserveDrops int64
	// RetainWithReserve is what the plan must actually leave behind: the policy's
	// retain plus the reserve.
	RetainWithReserve *big.Int
}

// PlanXRPLNativeLeg fixes an immutable XRP consolidation plan for one observed
// item, with the account reserve inside its retain. The durable machinery is
// shared (prepareNativePlan, persistNativePlan). The fee quote is a flat drops
// cap, so the node round trip is only an identity check. The retain is the
// policy's retain plus base + owner_count * increment as recorded beside the
// observation; enforce_xrpl_sweep_native_plan_reserve refuses a plan that
// gets it wrong at INSERT, since such a Payment would fail with
// tecINSUFFICIENT_RESERVE after burning its fee, on every retry.
func (s *Store) PlanXRPLNativeLeg(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network XRPLPlanningNetwork,
) (models.EVMSweepNativePlan, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		observationID == uuid.Nil || !validXRPLReservationNetwork(network) {
		return models.EVMSweepNativePlan{}, false,
			errors.New("invalid XRPL native sweep planning request")
	}

	// First transaction: claim the item, read its reserve and any existing plan.
	var claim xrplPlanClaim
	var existing *models.EVMSweepNativePlan
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		prepared, persisted, err := s.prepareXRPLNativePlan(tx, itemID, observationID, false)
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
		claim.Item.Namespace != XRPLProfile.Namespace ||
		claim.Item.ChainID != 0 {
		return models.EVMSweepNativePlan{}, false, ErrXRPLPlanningNode
	}
	// A plan is immutable, so a replay must not re-quote; freshness is checked
	// first so a stale quote is not handed back to be signed against.
	if existing != nil {
		if err := nativePlanQuoteFreshness(*existing, claim.nativePlanClaim); err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		if !validXRPLNativePlan(*existing, claim, network) {
			return models.EVMSweepNativePlan{}, false, ErrNativePlanConflict
		}
		return *existing, true, nil
	}

	// Quote only when the item can be swept, using the reserve-inclusive
	// retain: an account below the threshold cannot become sweepable by a
	// cheaper fee.
	var fee *xrplNativeFeeEvidence
	if xrplPlanNeedsFee(claim) {
		// Stamped from the database clock:
		// ck_evm_sweep_native_plans_fee_quote_started_at compares it to
		// planned_at, which is clock_timestamp() at insert.
		quoteStartedAt, err := loadPlanningDatabaseTime(s.db.WithContext(ctx))
		if err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		quoted, err := quoteXRPLNativeFee(ctx, claim, network, quoteStartedAt)
		if err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		fee = quoted
	}

	proposed := buildXRPLNativePlan(claim, network, fee)

	// Second transaction: revalidate everything and insert.
	var plan models.EVMSweepNativePlan
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		revalidated, persisted, err := s.prepareXRPLNativePlan(tx, itemID, observationID, true)
		if err != nil {
			return err
		}
		if persisted != nil {
			if err := nativePlanQuoteFreshness(*persisted, revalidated.nativePlanClaim); err != nil {
				return err
			}
			if !validXRPLNativePlan(*persisted, revalidated, network) {
				return ErrNativePlanConflict
			}
			plan, replayed = *persisted, true
			return nil
		}
		if !sameNativePlanClaim(claim.nativePlanClaim, revalidated.nativePlanClaim) ||
			claim.ReserveDrops != revalidated.ReserveDrops {
			return ErrNativePlanStale
		}
		if fee != nil {
			if err := validatePendingQuoteFreshness(
				revalidated.Freshness, fee.quoteStartedAt,
			); err != nil {
				return err
			}
		}
		// persistNativePlan does not derive the generation, and zero is refused
		// by ck_evm_sweep_native_plans_generation.
		generation, err := nextNativePlanGeneration(tx, itemID, revalidated.Observation)
		if err != nil {
			return err
		}
		proposed.PlanGeneration = generation
		written, wasReplay, err := persistNativePlan(tx, revalidated.nativePlanClaim, proposed)
		if err != nil {
			return err
		}
		plan, replayed = written, wasReplay
		return nil
	})
	return plan, replayed, err
}

// prepareXRPLNativePlan is prepareNativePlan plus the reserve the plan's
// retain has to cover, read in the same transaction under FOR SHARE so it
// cannot vanish before the insert.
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

// quoteXRPLNativeFee prices one XRP consolidation.
func quoteXRPLNativeFee(
	ctx context.Context,
	claim xrplPlanClaim,
	network XRPLPlanningNetwork,
	quoteStartedAt time.Time,
) (*xrplNativeFeeEvidence, error) {
	// Identity first: a node on the wrong network would leave a well-formed
	// plan quoted for a chain the transaction never reaches.
	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return nil, err
	}
	if observedReference != network.reference {
		return nil, ErrXRPLPlanningNode
	}
	if quoteStartedAt.IsZero() {
		return nil, errors.New("XRPL fee quote requires a database timestamp")
	}
	maximumFee, err := xrplMaximumFeeDrops(network.feeDrops)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrXRPLPlanningNode, err)
	}
	// The quote is anchored to the observation's canonical ledger, where the
	// confirmed balance was projected, not to the node's head.
	if claim.Observation.BlockHash == "" {
		return nil, fmt.Errorf(
			"%w: observation carries no canonical ledger hash", ErrXRPLPlanningNode,
		)
	}
	return &xrplNativeFeeEvidence{
		maximumFeeDrops: maximumFee,
		quoteStartedAt:  quoteStartedAt,
		blockHash:       claim.Observation.BlockHash,
		blockPosition:   claim.Observation.BlockPosition,
	}, nil
}

// xrplPlanNeedsFee reports whether this item can be swept at all, using the
// reserve-inclusive retain. nativePlanNeedsFee reads only the policy's retain,
// so an account holding nothing but its reserve would look sweepable.
func xrplPlanNeedsFee(claim xrplPlanClaim) bool {
	if claim.CeilingAtomic.Sign() == 0 {
		return false
	}
	afterRetain := new(big.Int).Sub(
		new(big.Int).Set(claim.CeilingAtomic), claim.RetainWithReserve,
	)
	return afterRetain.Cmp(claim.MinimumAtomic) > 0
}

// buildXRPLNativePlan renders the plan row in the shape the `xrpl_drops` fee
// arm accepts; every EVM fee field is an explicit zero.
func buildXRPLNativePlan(
	claim xrplPlanClaim,
	network XRPLPlanningNetwork,
	fee *xrplNativeFeeEvidence,
) models.EVMSweepNativePlan {
	var maximumFee *big.Int
	if fee != nil {
		maximumFee = big.NewInt(fee.maximumFeeDrops)
	}
	// Same conservation rule as the other signer-pays families:
	// amount = ceiling - retain - fee, with the reserve-inclusive retain.
	outcome, amount := calculateTronNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainWithReserve, maximumFee,
	)
	plan := models.EVMSweepNativePlan{
		ID:             nativePlanID(claim.Item.ItemID, claim.Observation.ID),
		EVMSweepItemID: claim.Item.ItemID, BalanceObservationID: claim.Observation.ID,
		BlockchainID: claim.Session.BlockchainID, ChainAssetID: claim.Session.ChainAssetID,
		Outcome:       outcome,
		SourceAddress: claim.Item.SourceAddress,
		// Already canonical: QueueSession writes the treasury through the profile.
		DestinationAddress: claim.Session.TreasuryAddress,
		// Zero off EIP-155: stored as NULL, which the pairing trigger requires.
		EIP155ChainID:     storedReplayFence(claim.Item.ChainID),
		SweepPolicyDigest: claim.Session.SweepPolicyDigest,
		// The reserve is inside the retain, not in a column of its own, so the
		// money CHECK the database runs is the reserve rule.
		BalanceCeilingAtomic:     exactAtomic(claim.CeilingAtomic),
		MinimumSweepAmountAtomic: exactAtomic(claim.MinimumAtomic),
		RetainAmountAtomic:       exactAtomic(claim.RetainWithReserve),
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
	plan.FeeMode = xrplDropsFeeMode
	plan.FeePolicy = xrplSweepFeePolicy
	plan.FeeProvider = network.provider
	plan.FeePolicyDigest = network.policyDigest
	quoteStartedAt := fee.quoteStartedAt
	plan.FeeQuoteStartedAt = &quoteStartedAt
	plan.FeeObservedBlockHash = fee.blockHash
	plan.FeeObservedBlockPosition = fee.blockPosition
	plan.MaximumFeeAtomic = exactAtomic(big.NewInt(fee.maximumFeeDrops))
	// gas_limit stays 0: the xrpl_drops arm refuses anything else.
	plan.GasLimit = 0
	return plan
}

// validXRPLNativePlan cross-checks a persisted plan against the claim it was
// built from. It recomputes the retain from the policy and the recorded
// reserve: the trigger only refuses a retain below the reserve, and a plan
// retaining too much sweeps too little, silently.
func validXRPLNativePlan(
	plan models.EVMSweepNativePlan,
	claim xrplPlanClaim,
	network XRPLPlanningNetwork,
) bool {
	if plan.ID != nativePlanID(claim.Item.ItemID, claim.Observation.ID) ||
		plan.EVMSweepItemID != claim.Item.ItemID ||
		plan.BalanceObservationID != claim.Observation.ID ||
		plan.PlanGeneration <= 0 ||
		plan.BlockchainID != claim.Session.BlockchainID ||
		plan.ChainAssetID != claim.Session.ChainAssetID ||
		plan.SourceAddress != claim.Item.SourceAddress ||
		plan.DestinationAddress != claim.Session.TreasuryAddress ||
		// An XRPL plan must carry no EIP-155 fence, in both directions.
		!sameReplayFence(plan.EIP155ChainID, claim.Item.ChainID) ||
		plan.SweepPolicyDigest != claim.Session.SweepPolicyDigest ||
		plan.BalanceCeilingAtomic.Cmp(exactAtomic(claim.CeilingAtomic)) != 0 ||
		plan.MinimumSweepAmountAtomic.Cmp(exactAtomic(claim.MinimumAtomic)) != 0 ||
		// Exact in both directions; the trigger only catches a retain below.
		plan.RetainAmountAtomic.Cmp(exactAtomic(claim.RetainWithReserve)) != 0 ||
		// And the retain must still cover the reserve on its own.
		plan.RetainAmountAtomic.Coefficient().Cmp(big.NewInt(claim.ReserveDrops)) < 0 {
		return false
	}
	var maximumFee *big.Int
	if plan.Outcome == models.EVMSweepNativePlanOutcomeTransfer {
		maximumFee = plan.MaximumFeeAtomic.Coefficient()
	}
	wantOutcome, wantAmount := calculateTronNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainWithReserve, maximumFee,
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
	if plan.FeeMode != xrplDropsFeeMode ||
		plan.FeeProvider != network.provider ||
		// The schema admits all three speeds; the policy must be read back.
		plan.FeePolicy != xrplSweepFeePolicy ||
		plan.FeePolicyDigest != network.policyDigest ||
		plan.FeeQuoteStartedAt == nil ||
		plan.FeeObservedBlockHash != claim.Observation.BlockHash ||
		plan.GasLimit != 0 {
		return false
	}
	// The fee must be exactly the one this network offers.
	if plan.MaximumFeeAtomic.Coefficient().Cmp(big.NewInt(network.feeDrops)) != 0 {
		return false
	}
	// The conservation identity, recomputed: on XRPL the account that signs is
	// the account that burns, so the fee is subtracted.
	spent := new(big.Int).Add(
		plan.RetainAmountAtomic.Coefficient(), plan.MaximumFeeAtomic.Coefficient(),
	)
	spent.Add(spent, plan.AmountAtomic.Coefficient())
	return spent.Cmp(plan.BalanceCeilingAtomic.Coefficient()) == 0
}
