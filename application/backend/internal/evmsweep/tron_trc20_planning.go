package evmsweep

import (
	"bytes"
	"context"
	"errors"
	"math/big"

	"fiatless/internal/models"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	// ErrTronTRC20PlanNode reports a node that is not the expected network, or
	// that answered something a fee ceiling cannot be built from.
	ErrTronTRC20PlanNode = errors.New("Tron TRC-20 sweep planning node identity is invalid")
	// ErrTronTRC20PlanUnaffordable reports that the treasury shortfall cannot be
	// funded because the plan's own arithmetic would not balance.
	ErrTronTRC20PlanUnaffordable = errors.New("Tron TRC-20 sweep plan cannot fund its own fees")
)

// PlanTronTRC20Legs fixes an immutable TRC-20 sweep plan, with a preceding
// treasury gas top-up when the deposit address cannot pay for its own transfer.
//
// # Why a gas top-up at all, on a chain with free bandwidth
//
// Tron gives every account a daily bandwidth allowance and lets TRX be staked
// for energy, so it is tempting to assume a deposit address can always afford a
// TRC-20 transfer. It cannot. A contract call costs ENERGY, the free allowance
// covers bandwidth only, and an address that has never been funded with TRX has
// no energy and nothing to burn for it. The transfer would fail on chain after
// the fee hold was already taken.
//
// The alternative Tron offers -- DelegateResourceContract, which lends staked
// energy without transferring TRX -- is genuinely cheaper and is NOT used here.
// It needs a different contract type, a staking position to delegate from, and
// its own reclaim lifecycle, none of which exist in this deployment. Funding the
// shortfall in TRX reuses the two-leg machinery migration 33 already built and
// the schema already enforces the ordering for.
//
// # What is shared and what is not
//
// prepareERC20Plan, buildERC20PlanWithoutFees, calculateERC20Plan and
// persistERC20Plan are reused verbatim: the claim, the sweep arithmetic and the
// insert are chain-neutral. Only the pricing differs, because an EVM leg is gas
// times a gas price and a Tron leg is bytes and energy against two
// governance-set prices, with no gas dimension at all.
func (s *Store) PlanTronTRC20Legs(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network TronPlanningNetwork,
) (models.EVMSweepERC20Plan, []models.EVMSweepERC20PlanLeg, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		observationID == uuid.Nil || !validTronReservationNetwork(network) {
		return models.EVMSweepERC20Plan{}, nil, false,
			errors.New("invalid Tron TRC-20 leg planning request")
	}

	var claim erc20PlanClaim
	var existing *erc20PlanEvidence
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		prepared, persisted, err := s.prepareERC20Plan(tx, itemID, observationID, false)
		if err != nil {
			return err
		}
		claim, existing = prepared, persisted
		return nil
	})
	if err != nil {
		return models.EVMSweepERC20Plan{}, nil, false, err
	}
	if claim.Session.BlockchainID != network.blockchainID ||
		claim.Item.Namespace != TronProfile.Namespace || claim.Item.ChainID != 0 {
		return models.EVMSweepERC20Plan{}, nil, false, ErrTronTRC20PlanNode
	}

	// A plan is immutable once written. Replaying must not re-quote: a second
	// quote at a different governance price would build a different ceiling for
	// the same generation, and persistERC20Plan's read-back would reject it --
	// after a pointless node round trip.
	if existing != nil {
		if err := erc20PlanQuoteFreshness(*existing, claim); err != nil {
			return models.EVMSweepERC20Plan{}, nil, false, err
		}
		if !validTronTRC20Plan(*existing, claim, network) {
			return models.EVMSweepERC20Plan{}, nil, false, ErrERC20PlanConflict
		}
		return existing.plan, cloneERC20PlanLegs(existing.legs), true, nil
	}

	proposed, err := buildERC20PlanWithoutFees(claim)
	if err != nil {
		return models.EVMSweepERC20Plan{}, nil, false, err
	}
	if proposed.plan.Outcome == models.EVMSweepERC20PlanOutcomeTransfer {
		proposed, err = priceTronTRC20Plan(ctx, s.db.WithContext(ctx), claim, proposed, network)
		if err != nil {
			return models.EVMSweepERC20Plan{}, nil, false, err
		}
	}

	var evidence erc20PlanEvidence
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		revalidated, persisted, err := s.prepareERC20Plan(tx, itemID, observationID, true)
		if err != nil {
			return err
		}
		if persisted != nil {
			// The in-transaction replay needs the same freshness gate the
			// pre-transaction one above has; without it a stale quote commits.
			if err := erc20PlanQuoteFreshness(*persisted, revalidated); err != nil {
				return err
			}
			if !validTronTRC20Plan(*persisted, revalidated, network) {
				return ErrERC20PlanConflict
			}
			evidence, replayed = *persisted, true
			return nil
		}
		// The claim must be unchanged since the quote. A ceiling that moved means
		// the observation or the policy changed under us, and the fee was priced
		// against the old one.
		if !sameERC20PlanClaim(claim, revalidated) {
			return ErrERC20PlanStale
		}
		if proposed.plan.FeeQuoteStartedAt != nil {
			if err := validatePendingQuoteFreshness(
				revalidated.Freshness, *proposed.plan.FeeQuoteStartedAt,
			); err != nil {
				return err
			}
		}
		// Same omission as the native twin: persistERC20Plan takes the generation
		// from the proposed plan and PlanERC20Legs is what computes it, so this
		// path handed it a zero and the INSERT was refused by
		// ck_evm_sweep_erc20_plans_generation.
		generation, err := nextERC20PlanGeneration(
			tx, revalidated.Item.ItemID, revalidated.Observation,
		)
		if err != nil {
			return err
		}
		proposed.plan.PlanGeneration = generation
		written, wasReplay, err := persistERC20Plan(tx, revalidated, proposed)
		if err != nil {
			return err
		}
		evidence, replayed = written, wasReplay
		return nil
	})
	if err != nil {
		return models.EVMSweepERC20Plan{}, nil, false, err
	}
	return evidence.plan, cloneERC20PlanLegs(evidence.legs), replayed, nil
}

// priceTronTRC20Plan quotes both legs against one reading of the governance
// prices.
//
// One reading, not two: bandwidth and energy prices are settable by Tron
// governance at any block, and pricing the top-up against a later reading than
// the token transfer would produce an aggregate that funds neither.
func priceTronTRC20Plan(
	ctx context.Context,
	db *gorm.DB,
	claim erc20PlanClaim,
	proposed erc20PlanEvidence,
	network TronPlanningNetwork,
) (erc20PlanEvidence, error) {
	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	if observedReference != network.reference {
		return erc20PlanEvidence{}, ErrTronTRC20PlanNode
	}

	// The calldata is built ONCE and reused for the estimate, the leg and the
	// later signature. Rebuilding it at signing time from the same inputs would
	// be equivalent only as long as the encoder never changes; storing the exact
	// bytes means the signature commits to what was priced.
	transferData, err := tronTRC20TransferCalldataFor(
		proposed.plan.TreasuryAddress, proposed.plan.TokenAmountAtomic.Coefficient(),
	)
	if err != nil {
		return erc20PlanEvidence{}, err
	}

	quoteStartedAt, err := loadPlanningDatabaseTime(db)
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	prices, err := network.node.FeePricesAtHead(ctx)
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	// The constant call both estimates energy and proves the transfer would
	// succeed. Two separate things make that true, and the first alone does NOT:
	// a reverting call returns an error rather than an estimate, AND
	// EstimateEnergyAtHead decodes the ABI return word and refuses an explicit
	// false. Without the second, a token that reports failure by returning false
	// instead of reverting -- which is legal and common -- would be priced,
	// funded from the treasury, and broadcast to move nothing.
	energy, err := network.node.EstimateEnergyAtHead(
		ctx, claim.Item.SourceAddress, claim.Item.TokenContractAddress, transferData,
	)
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	if energy < 0 {
		return erc20PlanEvidence{}, ErrTronTRC20PlanNode
	}
	tokenFeeSun, err := tronMaximumFeeSun(TronTRC20TransferRequirement(energy), prices)
	if err != nil {
		return erc20PlanEvidence{}, err
	}

	blockHash := claim.Observation.BlockHash
	proposed.plan.FeePolicy = tronSweepFeePolicy
	proposed.plan.FeePolicyDigest = network.policyDigest
	proposed.plan.FeeQuoteStartedAt = &quoteStartedAt

	// The shortfall is what the source is missing to burn for its own transfer.
	// It is computed against the OBSERVED native ceiling, not against a fresh
	// head read, because the ceiling is the number the plan's conservation
	// identity is checked against.
	tokenMaximum := big.NewInt(tokenFeeSun)
	shortfall := new(big.Int).Sub(new(big.Int).Set(tokenMaximum), claim.NativeCeiling)
	if shortfall.Sign() < 0 {
		shortfall.SetInt64(0)
	}

	tokenOrdinal := int16(0)
	var dependency *uuid.UUID
	aggregate := new(big.Int).Set(tokenMaximum)
	if shortfall.Sign() > 0 {
		// The top-up spends bandwidth and, on Tron, the account-activation fee:
		// an address needing a native top-up has never held TRX, so the account
		// store does not know it and the treasury pays to create it. Quoting this
		// as a plain transfer under-reserved by roughly 1 TRX in exactly the case
		// the top-up exists for.
		topUpFeeSun, feeErr := tronMaximumFeeSun(
			TronAccountActivatingTransferRequirement(), prices,
		)
		if feeErr != nil {
			return erc20PlanEvidence{}, feeErr
		}
		topUp := buildTronTRC20PlanLeg(
			proposed.plan.ID, proposed.plan.BlockchainID, 0,
			models.EVMSweepERC20PlanLegKindGasTopUp, nil,
			proposed.plan.TreasuryAddress, claim.Item.SourceAddress,
			shortfall, nil, blockHash, claim.Observation.BlockPosition,
			network.provider, topUpFeeSun,
		)
		proposed.legs = append(proposed.legs, topUp)
		dependency = &proposed.legs[0].ID
		tokenOrdinal = 1
		aggregate.Add(aggregate, big.NewInt(topUpFeeSun))
	}
	if aggregate.Sign() <= 0 || aggregate.BitLen() > 256 {
		return erc20PlanEvidence{}, ErrTronTRC20PlanUnaffordable
	}
	proposed.legs = append(proposed.legs, buildTronTRC20PlanLeg(
		proposed.plan.ID, proposed.plan.BlockchainID, tokenOrdinal,
		models.EVMSweepERC20PlanLegKindTokenTransfer, dependency,
		claim.Item.SourceAddress, claim.Item.TokenContractAddress,
		new(big.Int), transferData, blockHash, claim.Observation.BlockPosition,
		network.provider, tokenFeeSun,
	))
	proposed.plan.AggregateMaximumFeeAtomic = exactAtomic(aggregate)
	return proposed, nil
}

// buildTronTRC20PlanLeg builds one leg in the shape migration 34's
// `tron_resource` arm accepts: no gas limit, no gas price, no base fee, and a
// positive absolute ceiling in SUN.
func buildTronTRC20PlanLeg(
	planID uuid.UUID,
	blockchainID uuid.UUID,
	ordinal int16,
	kind models.EVMSweepERC20PlanLegKind,
	dependency *uuid.UUID,
	from string,
	to string,
	value *big.Int,
	calldata []byte,
	blockHash string,
	blockPosition int64,
	provider string,
	maximumFeeSun int64,
) models.EVMSweepERC20PlanLeg {
	if calldata == nil {
		calldata = []byte{}
	}
	return models.EVMSweepERC20PlanLeg{
		ID: erc20PlanLegID(planID, kind), ERC20PlanID: planID,
		BlockchainID: blockchainID, Ordinal: ordinal, Kind: kind,
		DependsOnLegID: dependency, FromAddress: from, ToAddress: to,
		ValueAtomic: exactAtomic(value), Calldata: bytes.Clone(calldata),
		CalldataDigest:           calldataDigest(calldata),
		FeeObservedBlockPosition: blockPosition,
		FeeObservedBlockHash:     blockHash,
		FeeObservedBaseFeeAtomic: exactAtomic(new(big.Int)),
		FeeProvider:              provider,
		FeeMode:                  models.EVMSweepFeeModeTronResource,
		// Every EVM fee dimension is zero, and the schema's tron_resource arm
		// requires exactly that. They are set explicitly rather than left to the
		// zero value so a reader can see the absence is intentional.
		GasLimit:             0,
		LegacyGasPriceAtomic: exactAtomic(new(big.Int)),
		MaxPriorityFeeAtomic: exactAtomic(new(big.Int)),
		MaxFeePerGasAtomic:   exactAtomic(new(big.Int)),
		MaximumFeeAtomic:     exactAtomic(big.NewInt(maximumFeeSun)),
	}
}

// validTronTRC20Plan cross-checks a persisted plan against the claim it was
// built from, so a replay cannot accept a plan built for different evidence.
//
// It recomputes the shortfall and the aggregate rather than trusting the stored
// ones. The schema checks that the aggregate equals the sum of the legs; it
// cannot check that the SHORTFALL was derived from this observation's native
// ceiling, and a top-up for the wrong shortfall either underfunds the transfer
// (it reverts, fee spent, nothing swept) or overfunds it from the treasury.
func validTronTRC20Plan(
	evidence erc20PlanEvidence,
	claim erc20PlanClaim,
	network TronPlanningNetwork,
) bool {
	plan := evidence.plan
	wantOutcome, wantAmount := calculateERC20Plan(
		claim.TokenCeiling, claim.MinimumAtomic, claim.RetainAtomic,
	)
	if plan.ID != erc20PlanID(claim.Item.ItemID, claim.Observation.ID) ||
		plan.EVMSweepItemID != claim.Item.ItemID ||
		plan.ERC20BalanceObservationID != claim.Observation.ID ||
		plan.PlanGeneration <= 0 ||
		plan.BlockchainID != claim.Session.BlockchainID ||
		plan.TokenChainAssetID != claim.Item.TokenChainAssetID ||
		plan.NativeChainAssetID != claim.Item.NativeChainAssetID ||
		plan.TokenContractAddress != claim.Item.TokenContractAddress ||
		plan.SourceAddress != claim.Item.SourceAddress ||
		plan.TreasuryAddress != claim.Session.TreasuryAddress ||
		// A Tron plan carries NO EIP-155 fence, in both directions.
		!sameReplayFence(plan.EIP155ChainID, claim.Item.ChainID) ||
		plan.SweepPolicyDigest != claim.Session.SweepPolicyDigest ||
		plan.TokenBalanceCeilingAtomic.Cmp(exactAtomic(claim.TokenCeiling)) != 0 ||
		plan.NativeBalanceCeilingAtomic.Cmp(exactAtomic(claim.NativeCeiling)) != 0 ||
		plan.MinimumSweepAmountAtomic.Cmp(exactAtomic(claim.MinimumAtomic)) != 0 ||
		plan.RetainAmountAtomic.Cmp(exactAtomic(claim.RetainAtomic)) != 0 ||
		plan.TokenAmountAtomic.Cmp(exactAtomic(wantAmount)) != 0 ||
		plan.Outcome != wantOutcome {
		return false
	}
	if wantOutcome != models.EVMSweepERC20PlanOutcomeTransfer {
		return len(evidence.legs) == 0 && plan.FeeQuoteStartedAt == nil &&
			plan.FeePolicy == "none" && plan.FeePolicyDigest == "" &&
			plan.AggregateMaximumFeeAtomic.IsZero()
	}
	if plan.FeeQuoteStartedAt == nil || plan.FeeQuoteStartedAt.After(plan.PlannedAt) ||
		plan.FeePolicy != tronSweepFeePolicy ||
		plan.FeePolicyDigest != network.policyDigest ||
		(len(evidence.legs) != 1 && len(evidence.legs) != 2) {
		return false
	}
	for _, leg := range evidence.legs {
		if !validTronTRC20PlanLeg(leg, plan, claim, network) {
			return false
		}
	}

	token := evidence.legs[len(evidence.legs)-1]
	data, err := tronTRC20TransferCalldataFor(
		plan.TreasuryAddress, plan.TokenAmountAtomic.Coefficient(),
	)
	if err != nil || token.Kind != models.EVMSweepERC20PlanLegKindTokenTransfer ||
		token.ID != erc20PlanLegID(plan.ID, token.Kind) ||
		token.FromAddress != plan.SourceAddress ||
		token.ToAddress != plan.TokenContractAddress ||
		!token.ValueAtomic.IsZero() || !bytes.Equal(token.Calldata, data) ||
		token.CalldataDigest != calldataDigest(data) {
		return false
	}

	tokenMaximum := token.MaximumFeeAtomic.Coefficient()
	shortfall := new(big.Int).Sub(new(big.Int).Set(tokenMaximum), claim.NativeCeiling)
	if shortfall.Sign() < 0 {
		shortfall.SetInt64(0)
	}
	aggregate := new(big.Int).Set(tokenMaximum)
	if shortfall.Sign() == 0 {
		return len(evidence.legs) == 1 && token.Ordinal == 0 &&
			token.DependsOnLegID == nil &&
			plan.AggregateMaximumFeeAtomic.Cmp(exactAtomic(aggregate)) == 0
	}
	if len(evidence.legs) != 2 {
		return false
	}
	topUp := evidence.legs[0]
	aggregate.Add(aggregate, topUp.MaximumFeeAtomic.Coefficient())
	return topUp.Kind == models.EVMSweepERC20PlanLegKindGasTopUp && topUp.Ordinal == 0 &&
		topUp.ID == erc20PlanLegID(plan.ID, topUp.Kind) && topUp.DependsOnLegID == nil &&
		topUp.FromAddress == plan.TreasuryAddress && topUp.ToAddress == plan.SourceAddress &&
		topUp.ValueAtomic.Cmp(exactAtomic(shortfall)) == 0 && len(topUp.Calldata) == 0 &&
		topUp.CalldataDigest == calldataDigest(nil) && token.Ordinal == 1 &&
		token.DependsOnLegID != nil && *token.DependsOnLegID == topUp.ID &&
		sameERC20LegQuote(topUp, token) &&
		plan.AggregateMaximumFeeAtomic.Cmp(exactAtomic(aggregate)) == 0
}

func validTronTRC20PlanLeg(
	leg models.EVMSweepERC20PlanLeg,
	plan models.EVMSweepERC20Plan,
	claim erc20PlanClaim,
	network TronPlanningNetwork,
) bool {
	return leg.ERC20PlanID == plan.ID && leg.BlockchainID == plan.BlockchainID &&
		leg.FeeObservedBlockPosition == claim.Observation.BlockPosition &&
		// NOT lowercased. The anchor is a 0x-prefixed hash the ledger already
		// stores in one canonical spelling; folding it here would be a no-op on
		// the hash and a habit that is wrong two lines away on an address.
		leg.FeeObservedBlockHash == claim.Observation.BlockHash &&
		leg.FeeProvider == network.provider &&
		leg.FeeMode == models.EVMSweepFeeModeTronResource &&
		// The whole EVM fee vocabulary must be absent, which is also what
		// migration 34's tron_resource arm requires.
		leg.GasLimit == 0 &&
		leg.FeeObservedBaseFeeAtomic.IsZero() &&
		leg.LegacyGasPriceAtomic.IsZero() &&
		leg.MaxPriorityFeeAtomic.IsZero() &&
		leg.MaxFeePerGasAtomic.IsZero() &&
		leg.MaximumFeeAtomic.Exponent() == 0 &&
		leg.MaximumFeeAtomic.Cmp(exactAtomic(new(big.Int))) > 0
}

// tronTRC20TransferCalldataFor encodes transfer(address,uint256).
//
// It delegates to tronoutbound, which is the package that SIGNS these calls, so
// the bytes a plan prices and pins a digest for are by construction the bytes
// that later get signed. This package briefly had its own copy of the encoder;
// two implementations of one wire format on a money path is exactly how a
// calldata_digest ends up describing something that was never sent.
func tronTRC20TransferCalldataFor(
	destination string, amount *big.Int,
) ([]byte, error) {
	return tronoutbound.TRC20TransferData(destination, amount)
}
