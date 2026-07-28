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
	// lamportsPerSignature is the cluster's base fee. It is carried on the
	// network rather than read per quote because it is a governance parameter
	// this deployment states, and SolanaFeePolicyDigest hashes it — so a change
	// makes plans quoted before and after correctly non-comparable.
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
	// The base fee is validated HERE, at construction, rather than at the first
	// quote. A misconfigured price would otherwise be discovered per item, after
	// each one had already spent an observation and a node round trip.
	if _, err := solanaMaximumFeeLamports(SolanaFeeRequirement{
		LamportsPerSignature: lamportsPerSignature,
	}); err != nil {
		return SolanaPlanningNetwork{}, err
	}
	// The digest is DERIVED from the price rather than accepted alongside it, so
	// the two cannot disagree about which policy a plan was quoted under.
	return SolanaPlanningNetwork{
		blockchainID: blockchainID, reference: reference, provider: provider,
		node: node, policyDigest: SolanaFeePolicyDigest(lamportsPerSignature),
		lamportsPerSignature: lamportsPerSignature,
	}, nil
}

// solanaFeeEvidence is a Solana fee quote in the form a plan row needs.
//
// It is a separate type from nativeFeeEvidence and from tronNativeFeeEvidence
// for the same reason those two are separate from each other: the three share no
// field that means the same thing. A Solana quote is a flat lamport cap with no
// gas dimension and no resource dimension, and forcing it into either of the
// others would leave every field zero and invite a reader to treat the zeros as
// data.
type solanaFeeEvidence struct {
	maximumFeeLamports int64
	quoteStartedAt     time.Time
	blockHash          string
	blockPosition      int64
}

// PlanSolanaNativeLeg fixes an immutable SOL consolidation plan for one observed
// item.
//
// The durable machinery is shared with the EVM and Tron paths verbatim —
// prepareNativePlan locks and revalidates, persistNativePlan inserts. Two things
// differ:
//
//  1. THE FEE QUOTE is a flat lamport cap: the cluster's base fee times the two
//     signatures a consolidation carries. There is no gas dimension to
//     decompose and no resource dimension to price.
//
//  2. THE ARITHMETIC. calculateNativePlan is deliberately NOT reused, and this
//     is the one place a shared helper would be wrong rather than merely
//     duplicated. It computes `amount = ceiling - retain - fee`, which is right
//     wherever the signer pays; here the FEE PAYER IS THE TREASURY, so the
//     deposit address gives up its whole balance and `amount = ceiling - retain`.
//     Migration 86's outcome CHECK encodes exactly that, so the shared version
//     would not under-sweep silently — it would make every Solana plan INSERT
//     fail. What it WOULD do silently, if the CHECK were ever relaxed, is strand
//     `maximum_fee` lamports in every deposit address forever.
func (s *Store) PlanSolanaNativeLeg(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network SolanaPlanningNetwork,
) (models.EVMSweepNativePlan, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		observationID == uuid.Nil || !validSolanaReservationNetwork(network) {
		return models.EVMSweepNativePlan{}, false,
			errors.New("invalid Solana native sweep planning request")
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
		claim.Item.Namespace != SolanaProfile.Namespace ||
		claim.Item.ChainID != 0 {
		return models.EVMSweepNativePlan{}, false, ErrSolanaPlanningNode
	}
	// A plan is immutable once written, so a replay must not re-quote. Freshness
	// is checked FIRST, exactly as both other families do on every replay branch:
	// a replay that only checks internal consistency hands back a plan whose
	// quote aged past the policy window, and the caller then signs against it.
	if existing != nil {
		if err := nativePlanQuoteFreshness(*existing, claim); err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		if !validSolanaNativePlan(*existing, claim, network) {
			return models.EVMSweepNativePlan{}, false, ErrNativePlanConflict
		}
		return *existing, true, nil
	}

	// Only quote when the item can actually be swept. On this chain the test is
	// exact rather than conservative: nativePlanNeedsFee asks whether
	// `ceiling - retain` clears the minimum, and that IS the Solana amount, so an
	// item that fails it can never become sweepable by a cheaper fee.
	var fee *solanaFeeEvidence
	if nativePlanNeedsFee(claim) {
		// The quote is stamped from the DATABASE clock, never from this process's.
		// ck_evm_sweep_native_plans_fee_quote_started_at requires
		// fee_quote_started_at <= planned_at, and planned_at is clock_timestamp()
		// at insert; stamping from Go compares two unsynchronised clocks.
		quoteStartedAt, err := loadPlanningDatabaseTime(s.db.WithContext(ctx))
		if err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		quoted, err := quoteSolanaNativeFee(ctx, claim, network, quoteStartedAt)
		if err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		fee = quoted
	}

	proposed := buildSolanaNativePlan(claim, network, fee)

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
			if !validSolanaNativePlan(*persisted, revalidated, network) {
				return ErrNativePlanConflict
			}
			plan, replayed = *persisted, true
			return nil
		}
		if !sameNativePlanClaim(claim, revalidated) {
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
		// reaches ck_evm_sweep_native_plans_generation and is refused — which is
		// how the Tron path shipped a lane that could never commit a plan.
		generation, err := nextNativePlanGeneration(tx, itemID, revalidated.Observation)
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

// quoteSolanaNativeFee prices one SOL consolidation.
func quoteSolanaNativeFee(
	ctx context.Context,
	claim nativePlanClaim,
	network SolanaPlanningNetwork,
	quoteStartedAt time.Time,
) (*solanaFeeEvidence, error) {
	// Identity first, before any price is used. A node on the wrong cluster
	// would leave a perfectly well-formed plan quoted for a chain this
	// transaction will never be broadcast to.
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
	// No account rent on the native path: a SOL transfer creates no account. The
	// destination is the treasury, which is a system account that already exists
	// because it holds the balance this lane consolidates into.
	maximumFee, err := solanaMaximumFeeLamports(SolanaFeeRequirement{
		LamportsPerSignature: network.lamportsPerSignature,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSolanaPlanningNode, err)
	}
	// The quote is anchored to the OBSERVATION's canonical block, not to the
	// node's head. That block is where the confirmed balance was projected, so
	// anchoring the fee anywhere else would pair a balance from one block with a
	// fee from another.
	if claim.Observation.BlockHash == "" {
		return nil, fmt.Errorf(
			"%w: observation carries no canonical block hash", ErrSolanaPlanningNode,
		)
	}
	return &solanaFeeEvidence{
		maximumFeeLamports: maximumFee,
		quoteStartedAt:     quoteStartedAt,
		blockHash:          claim.Observation.BlockHash,
		blockPosition:      claim.Observation.BlockPosition,
	}, nil
}

// buildSolanaNativePlan renders the plan row in the shape migration 86's
// `solana_lamports` arms accept.
//
// Every EVM fee field is explicitly zero rather than left to the zero value, so
// a reader comparing this against the CHECK can see each required zero rather
// than infer it.
func buildSolanaNativePlan(
	claim nativePlanClaim,
	network SolanaPlanningNetwork,
	fee *solanaFeeEvidence,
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
	plan.MaximumFeeAtomic = exactAtomic(big.NewInt(fee.maximumFeeLamports))
	// gas_limit stays 0: Solana has no gas dimension, and a non-zero here is
	// exactly what migration 86's solana_lamports arm refuses.
	plan.GasLimit = 0
	return plan
}

// calculateSolanaNativePlan is the conservation rule for a chain whose fee payer
// is not the signer.
//
// `amount = ceiling - retain`, with NO fee term. See PlanSolanaNativeLeg for why
// reusing calculateNativePlan here would be a bug rather than a duplication.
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
	if plan.ID != nativePlanID(claim.Item.ItemID, claim.Observation.ID) ||
		plan.EVMSweepItemID != claim.Item.ItemID ||
		plan.BalanceObservationID != claim.Observation.ID ||
		plan.PlanGeneration <= 0 ||
		plan.BlockchainID != claim.Session.BlockchainID ||
		plan.ChainAssetID != claim.Session.ChainAssetID ||
		plan.SourceAddress != claim.Item.SourceAddress ||
		plan.DestinationAddress != claim.Session.TreasuryAddress ||
		// A Solana plan must carry NO EIP-155 fence, in both directions.
		!sameReplayFence(plan.EIP155ChainID, claim.Item.ChainID) ||
		plan.SweepPolicyDigest != claim.Session.SweepPolicyDigest ||
		plan.BalanceCeilingAtomic.Cmp(exactAtomic(claim.CeilingAtomic)) != 0 ||
		plan.MinimumSweepAmountAtomic.Cmp(exactAtomic(claim.MinimumAtomic)) != 0 ||
		plan.RetainAmountAtomic.Cmp(exactAtomic(claim.RetainAtomic)) != 0 {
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
	// THE CONSERVATION IDENTITY, recomputed rather than trusted: the fee is NOT
	// subtracted, because the treasury pays it. A plan that somehow satisfied the
	// CHECK with the fee taken out of the swept balance is still rejected here.
	spent := new(big.Int).Add(
		plan.RetainAmountAtomic.Coefficient(), plan.AmountAtomic.Coefficient(),
	)
	return spent.Cmp(plan.BalanceCeilingAtomic.Coefficient()) == 0 &&
		plan.MaximumFeeAtomic.Coefficient().Sign() > 0
}
