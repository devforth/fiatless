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
	// feeDrops is what a consolidation offers to burn. It is carried on the
	// network rather than read per quote because it is a deployment statement,
	// and XRPLFeePolicyDigest hashes it -- so a change makes plans quoted before
	// and after correctly non-comparable.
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
	// The fee is validated HERE, at construction, rather than at the first quote.
	// A misconfigured offer would otherwise be discovered per item, after each
	// one had already spent an observation and two node round trips.
	if _, err := xrplMaximumFeeDrops(feeDrops); err != nil {
		return XRPLPlanningNetwork{}, err
	}
	// The digest is DERIVED from the fee rather than accepted alongside it, so
	// the two cannot disagree about which policy a plan was quoted under.
	return XRPLPlanningNetwork{
		blockchainID: blockchainID, reference: reference, provider: provider,
		node: node, policyDigest: XRPLFeePolicyDigest(feeDrops), feeDrops: feeDrops,
	}, nil
}

// xrplNativeFeeEvidence is an XRPL fee quote in the form a plan row needs.
//
// It is a separate type from nativeFeeEvidence, tronNativeFeeEvidence and
// solanaFeeEvidence for the same reason those are separate from each other: the
// four share no field that means the same thing. An XRPL quote is a flat drops
// cap with no gas dimension and no resource dimension, and forcing it into one
// of the others would leave every field zero and invite a reader to treat the
// zeros as data.
type xrplNativeFeeEvidence struct {
	maximumFeeDrops int64
	quoteStartedAt  time.Time
	blockHash       string
	blockPosition   int64
}

// xrplPlanClaim is a native planning claim plus the account reserve pinned to
// its observation.
//
// The reserve is carried on the claim rather than looked up where it is used,
// because every consumer -- the arithmetic, the validator, the replay check --
// must see the SAME number, and the one that mattered most is the validator: a
// replay that re-read the reserve independently could get a different one and
// then refuse the plan it is replaying as a conflict.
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
// item, with the account reserve inside its retain.
//
// The durable machinery is shared with the other three families verbatim --
// prepareNativePlan locks and revalidates, persistNativePlan inserts. Two things
// differ:
//
//  1. THE FEE QUOTE is a flat drops cap: what this deployment offers to burn.
//     There is no gas dimension to decompose and no resource dimension to price,
//     and there is nothing to ask the node for -- the number is the deployment's
//     own, and the node round trip that does happen is an IDENTITY check, so a
//     plan cannot be quoted for a network the transaction will never reach.
//
//  2. THE RETAIN CARRIES THE RESERVE. This is the whole lane. calculateNativePlan's
//     arithmetic is right here -- the signer pays its own fee, so
//     `amount = ceiling - retain - fee` -- and what changes is what retain MEANS:
//     the policy's retain PLUS base + owner_count * increment, read from the
//     ledger at observation time and recorded immutably beside it. Getting that
//     wrong does not under-sweep, it produces a Payment the ledger refuses with
//     tecINSUFFICIENT_RESERVE after burning its fee, on every retry, forever.
//     Migration 103's trigger refuses such a plan at INSERT rather than trusting
//     this function.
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

	// First transaction: claim the item, read its reserve, and read any plan that
	// already exists.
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
	// A plan is immutable once written, so a replay must not re-quote. Freshness
	// is checked FIRST, exactly as the other three families do on every replay
	// branch: a replay that only checks internal consistency hands back a plan
	// whose quote aged past the policy window, and the caller then signs against
	// it.
	if existing != nil {
		if err := nativePlanQuoteFreshness(*existing, claim.nativePlanClaim); err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		if !validXRPLNativePlan(*existing, claim, network) {
			return models.EVMSweepNativePlan{}, false, ErrNativePlanConflict
		}
		return *existing, true, nil
	}

	// Only quote when the item can actually be swept. The test uses the
	// RESERVE-INCLUSIVE retain, which is what makes it honest: an account whose
	// spendable balance is below the threshold can never become sweepable by a
	// cheaper fee, and quoting one would spend a node round trip to learn that.
	var fee *xrplNativeFeeEvidence
	if xrplPlanNeedsFee(claim) {
		// The quote is stamped from the DATABASE clock, never from this process's.
		// ck_evm_sweep_native_plans_fee_quote_started_at requires
		// fee_quote_started_at <= planned_at, and planned_at is clock_timestamp()
		// at insert; stamping from Go compares two unsynchronised clocks.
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
		// The plan generation. persistNativePlan does NOT derive it, and a zero
		// reaches ck_evm_sweep_native_plans_generation and is refused -- which is
		// how the Tron path shipped a lane that could never commit a plan.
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

// prepareXRPLNativePlan is prepareNativePlan plus the reserve the plan's retain
// has to cover.
//
// The reserve is read inside the SAME transaction and under FOR SHARE, so it
// cannot be removed between being read and the plan being inserted -- which is
// the window in which migration 103's trigger would refuse the write with a
// missing-reserve error that names nothing a caller can act on.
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
	// Identity first, before any price is used. A node on the wrong network would
	// leave a perfectly well-formed plan quoted for a chain this transaction will
	// never be broadcast to.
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
	// The quote is anchored to the OBSERVATION's canonical ledger, not to the
	// node's head. That ledger is where the confirmed balance was projected, so
	// anchoring the fee anywhere else would pair a balance from one ledger with a
	// fee from another.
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
// reserve-inclusive retain.
//
// It is deliberately NOT nativePlanNeedsFee. That one reads claim.RetainAtomic,
// which here is only the POLICY's retain -- so an account holding nothing but
// its reserve would look sweepable, a fee would be quoted, and the plan would be
// refused at INSERT by migration 103's guard after a node round trip had already
// been spent.
func xrplPlanNeedsFee(claim xrplPlanClaim) bool {
	if claim.CeilingAtomic.Sign() == 0 {
		return false
	}
	afterRetain := new(big.Int).Sub(
		new(big.Int).Set(claim.CeilingAtomic), claim.RetainWithReserve,
	)
	return afterRetain.Cmp(claim.MinimumAtomic) > 0
}

// buildXRPLNativePlan renders the plan row in the shape migration 102's
// `xrpl_drops` arm accepts.
//
// Every EVM fee field is explicitly zero rather than left to the zero value, so
// a reader comparing this against the CHECK can see each required zero rather
// than infer it.
func buildXRPLNativePlan(
	claim xrplPlanClaim,
	network XRPLPlanningNetwork,
	fee *xrplNativeFeeEvidence,
) models.EVMSweepNativePlan {
	var maximumFee *big.Int
	if fee != nil {
		maximumFee = big.NewInt(fee.maximumFeeDrops)
	}
	// The conservation rule is the one the signer-pays-its-own-fee families
	// share, reused rather than rewritten: `amount = ceiling - retain - fee`.
	// What is XRPL-specific is the retain that goes into it.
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
		// Zero off EIP-155, which the pairing trigger requires and the surviving
		// `> 0` CHECK makes NULL rather than 0 in the column.
		EIP155ChainID:     storedReplayFence(claim.Item.ChainID),
		SweepPolicyDigest: claim.Session.SweepPolicyDigest,
		// THE RESERVE IS IN HERE. Not in a column of its own, because the money
		// CHECK the database already runs is stated in terms of retain, and a
		// second column would be a second place for the same fact to be wrong.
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
	// gas_limit stays 0: XRPL has no gas dimension, and a non-zero here is
	// exactly what migration 102's xrpl_drops arm refuses.
	plan.GasLimit = 0
	return plan
}

// validXRPLNativePlan cross-checks a persisted plan against the claim it was
// built from, so a replay cannot accept a plan built for different evidence.
//
// It recomputes the retain from the policy and the RECORDED reserve rather than
// trusting the stored one. That is the read-side half of the reserve rule: the
// database refuses a plan whose retain is BELOW the reserve, and this refuses one
// whose retain is not exactly what the reserve plus the policy says -- so a plan
// retaining far too much, which the trigger would happily accept, is still caught
// as evidence that does not match its own inputs.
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
		// An XRPL plan must carry NO EIP-155 fence, in both directions.
		!sameReplayFence(plan.EIP155ChainID, claim.Item.ChainID) ||
		plan.SweepPolicyDigest != claim.Session.SweepPolicyDigest ||
		plan.BalanceCeilingAtomic.Cmp(exactAtomic(claim.CeilingAtomic)) != 0 ||
		plan.MinimumSweepAmountAtomic.Cmp(exactAtomic(claim.MinimumAtomic)) != 0 ||
		// EXACT, in both directions. Migration 103's trigger only refuses a retain
		// BELOW the reserve; nothing in the schema notices one above it, and a plan
		// retaining more than it should sweeps less than it should, silently.
		plan.RetainAmountAtomic.Cmp(exactAtomic(claim.RetainWithReserve)) != 0 ||
		// And the retain must still cover the reserve on its own, restated here
		// rather than inferred from the equality above, so that a future change to
		// how retain is composed cannot quietly drop the property that matters.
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
		// The policy was written but never read back on the Tron path once. The
		// schema admits all three speeds, so a plan carrying 'fast' would have
		// satisfied every constraint and every replay check while claiming a fee
		// model this chain does not have.
		plan.FeePolicy != xrplSweepFeePolicy ||
		plan.FeePolicyDigest != network.policyDigest ||
		plan.FeeQuoteStartedAt == nil ||
		plan.FeeObservedBlockHash != claim.Observation.BlockHash ||
		plan.GasLimit != 0 {
		return false
	}
	// The fee must be exactly the one this network offers. Recomputed rather than
	// bounded: a plan quoted under a different offer is not comparable to this
	// one, and the digest that would have caught it is derived from the same
	// number, so checking only the digest would be checking the same fact twice.
	if plan.MaximumFeeAtomic.Coefficient().Cmp(big.NewInt(network.feeDrops)) != 0 {
		return false
	}
	// THE CONSERVATION IDENTITY, recomputed rather than trusted. The fee IS
	// subtracted here, unlike Solana: on XRPL the account that signs is the
	// account that burns.
	spent := new(big.Int).Add(
		plan.RetainAmountAtomic.Coefficient(), plan.MaximumFeeAtomic.Coefficient(),
	)
	spent.Add(spent, plan.AmountAtomic.Coefficient())
	return spent.Cmp(plan.BalanceCeilingAtomic.Coefficient()) == 0
}
