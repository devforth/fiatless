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
// The free bandwidth allowance does not cover a contract call's energy, and an
// address never funded with TRX has none to burn, so the transfer would fail
// on chain after the hold was taken. DelegateResourceContract would be cheaper
// but needs a staking position and its own reclaim lifecycle; funding the
// shortfall in TRX reuses the two-leg machinery the schema already orders.
// prepareERC20Plan, buildERC20PlanWithoutFees, calculateERC20Plan and
// persistERC20Plan are shared; only the pricing differs.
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

	// A plan is immutable once written; a replay must not re-quote.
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
			// Freshness first, or a stale quote commits.
			if err := erc20PlanQuoteFreshness(*persisted, revalidated); err != nil {
				return err
			}
			if !validTronTRC20Plan(*persisted, revalidated, network) {
				return ErrERC20PlanConflict
			}
			evidence, replayed = *persisted, true
			return nil
		}
		// A claim that moved means the fee was priced against the old one.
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
		// persistERC20Plan does not derive the generation; a zero is refused by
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
// prices; two readings could produce an aggregate that funds neither leg.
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

	// The calldata is built once and stored, so the signature commits to the
	// bytes that were priced.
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
	// The constant call estimates energy and proves the transfer would succeed:
	// a revert is an error, and EstimateEnergyAtHead refuses a returned false,
	// which is how a frozen holder's token reports failure.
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

	// The shortfall is computed against the observed native ceiling, the number
	// the conservation identity is checked against, not a fresh head read.
	tokenMaximum := big.NewInt(tokenFeeSun)
	shortfall := new(big.Int).Sub(new(big.Int).Set(tokenMaximum), claim.NativeCeiling)
	if shortfall.Sign() < 0 {
		shortfall.SetInt64(0)
	}

	tokenOrdinal := int16(0)
	var dependency *uuid.UUID
	aggregate := new(big.Int).Set(tokenMaximum)
	if shortfall.Sign() > 0 {
		// The top-up pays bandwidth plus the account-activation fee: an address
		// needing a top-up has never held TRX, so the treasury pays to create it.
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

// buildTronTRC20PlanLeg builds one leg in the shape the tron_resource arm
// accepts: no gas dimension and a positive absolute ceiling in SUN.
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
		// Every EVM fee dimension is zero, as the tron_resource arm requires.
		GasLimit:             0,
		LegacyGasPriceAtomic: exactAtomic(new(big.Int)),
		MaxPriorityFeeAtomic: exactAtomic(new(big.Int)),
		MaxFeePerGasAtomic:   exactAtomic(new(big.Int)),
		MaximumFeeAtomic:     exactAtomic(big.NewInt(maximumFeeSun)),
	}
}

// validTronTRC20Plan cross-checks a persisted plan against the claim it was
// built from. It recomputes the shortfall and the aggregate: the schema checks
// the aggregate against the legs but not that the shortfall came from this
// observation's native ceiling, and a wrong top-up underfunds or overfunds.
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
		// No EIP-155 fence, in both directions.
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
		// Not lowercased: the anchor is a hash the ledger stores in one spelling.
		leg.FeeObservedBlockHash == claim.Observation.BlockHash &&
		leg.FeeProvider == network.provider &&
		leg.FeeMode == models.EVMSweepFeeModeTronResource &&
		// The EVM fee vocabulary must be absent, as the tron_resource arm requires.
		leg.GasLimit == 0 &&
		leg.FeeObservedBaseFeeAtomic.IsZero() &&
		leg.LegacyGasPriceAtomic.IsZero() &&
		leg.MaxPriorityFeeAtomic.IsZero() &&
		leg.MaxFeePerGasAtomic.IsZero() &&
		leg.MaximumFeeAtomic.Exponent() == 0 &&
		leg.MaximumFeeAtomic.Cmp(exactAtomic(new(big.Int))) > 0
}

// tronTRC20TransferCalldataFor encodes transfer(address,uint256) through the
// package that signs these calls, so the bytes priced and digested are by
// construction the bytes later signed.
func tronTRC20TransferCalldataFor(
	destination string, amount *big.Int,
) ([]byte, error) {
	return tronoutbound.TRC20TransferData(destination, amount)
}
