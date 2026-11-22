package evmsweep

import (
	"bytes"
	"context"
	"errors"
	"math/big"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrTronTRC20PlanNode         = errors.New("Tron TRC-20 sweep planning node identity is invalid")
	ErrTronTRC20PlanUnaffordable = errors.New("Tron TRC-20 sweep plan cannot fund its own fees")
	// Back-pressure: the token's sweeps wait unplanned, uncharged, until the price falls or the limit rises.
	ErrTronTokenLegOverTheFeeLimit = errors.New("a Tron token sweep needs a fee limit above " +
		"TRON_OUTBOUND_FEE_LIMIT_SUN at today's energy price")
)

// Shortfall funded by a TRX top-up: resource delegation would need staking and a reclaim lifecycle.
func (s *Store) PlanTronTRC20Legs(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network TronPlanningNetwork,
) (models.EVMSweepERC20Plan, []models.EVMSweepERC20PlanLeg, bool, error) {
	return planReferenceTokenLegs(s, ctx, itemID, observationID,
		referenceTokenLegPlanner{
			blockchainID: network.blockchainID,
			profile:      TronProfile,
			nodeErr:      ErrTronTRC20PlanNode,
			badRequest:   "invalid Tron TRC-20 leg planning request",
			validNetwork: func() bool {
				return validTronReservationNetwork(network)
			},
			price: func(
				ctx context.Context, claim erc20PlanClaim, proposed erc20PlanEvidence,
			) (erc20PlanEvidence, error) {
				return priceTronTRC20Plan(
					ctx, s.db.WithContext(ctx), claim, proposed, network,
				)
			},
			validate: func(evidence erc20PlanEvidence, claim erc20PlanClaim) bool {
				return validTronTRC20Plan(evidence, claim, network)
			},
		})
}

// One price reading for both legs: two readings could yield an aggregate that funds neither.
func priceTronTRC20Plan(
	ctx context.Context,
	db *gorm.DB,
	claim erc20PlanClaim,
	proposed erc20PlanEvidence,
	network TronPlanningNetwork,
) (erc20PlanEvidence, error) {
	if err := onceABurst(ctx, network.blockchainID, func() error {
		observedReference, err := network.node.NetworkReference(ctx)
		if err != nil {
			return err
		}
		if observedReference != network.reference {
			return ErrTronTRC20PlanNode
		}
		return nil
	}); err != nil {
		return erc20PlanEvidence{}, err
	}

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
	tokenFeeSun, err := quoteTronTRC20Transfer(
		ctx, network.node, prices, claim.Item.SourceAddress, claim.Item.TokenContractAddress, transferData)
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	// The fee limit the leg would sign (its ceiling less its bandwidth): a node's quote alone sets the treasury's
	// top-up, so the payouts' limit caps it.
	bandwidthSun, err := tronMultiply(tronTRC20TransferBytes, prices.BandwidthPerByte)
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	if network.feeLimitSun > 0 && tokenFeeSun-bandwidthSun > network.feeLimitSun {
		return erc20PlanEvidence{}, ErrTronTokenLegOverTheFeeLimit
	}

	blockHash := claim.Observation.BlockHash
	proposed.plan.FeePolicy = tronSweepFeePolicy
	proposed.plan.FeePolicyDigest = network.policyDigest
	proposed.plan.FeeQuoteStartedAt = &quoteStartedAt

	// Against the observed native ceiling (what conservation checks), not a fresh head read.
	tokenMaximum := big.NewInt(tokenFeeSun)
	shortfall := new(big.Int).Sub(new(big.Int).Set(tokenMaximum), claim.NativeCeiling)
	if shortfall.Sign() < 0 {
		shortfall.SetInt64(0)
	}

	tokenOrdinal := int16(0)
	var dependency *uuid.UUID
	aggregate := new(big.Int).Set(tokenMaximum)
	if shortfall.Sign() > 0 {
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

// A token leg's ceiling in sun at prices, as planning holds it and signing checks it again: the energy a payout of the
// token signs for (tronoutbound.TRC20FeeLimitEnergy), and the bandwidth beside it.
func quoteTronTRC20Transfer(
	ctx context.Context, node TronSweepRPC, prices TronFeePrices, source, contract string, transferData []byte,
) (int64, error) {
	// Also proves the transfer moves: a revert errors, and so does a return but true with no Transfer logged.
	own, err := node.EstimateEnergyAtHead(ctx, source, contract, transferData)
	if err != nil {
		return 0, err
	}
	// A treasury a payout empties first is written as a new holder, at about twice a holder's energy on USDT.
	newHolder, err := node.EstimateEnergyAtHead(ctx, source, contract, evmoutbound.NewHolderTransferData(transferData))
	held := &newHolder
	// A token that refuses a new holder is priced one more write from zero.
	if errors.Is(err, tronoutbound.ErrTransferRefused) {
		held, err = nil, nil
	}
	if err != nil {
		return 0, err
	}
	factor, err := node.EnergyFactorAtHead(ctx, contract)
	if err != nil {
		return 0, err
	}
	energy, err := tronoutbound.TRC20FeeLimitEnergy(prices, factor, own, held)
	if err != nil {
		return 0, err
	}
	if !energy.IsInt64() {
		return 0, errors.New("Tron token energy ceiling overflows int64")
	}
	return tronMaximumFeeSun(TronTRC20TransferRequirement(energy.Int64()), prices)
}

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
		GasLimit:                 0,
		LegacyGasPriceAtomic:     exactAtomic(new(big.Int)),
		MaxPriorityFeeAtomic:     exactAtomic(new(big.Int)),
		MaxFeePerGasAtomic:       exactAtomic(new(big.Int)),
		MaximumFeeAtomic:         exactAtomic(big.NewInt(maximumFeeSun)),
	}
}

// Recomputes the shortfall: the schema cannot check it came from this observation's native ceiling.
func validTronTRC20Plan(
	evidence erc20PlanEvidence,
	claim erc20PlanClaim,
	network TronPlanningNetwork,
) bool {
	plan := evidence.plan
	wantOutcome, wantAmount := calculateERC20Plan(
		claim.TokenCeiling, claim.MinimumAtomic, claim.RetainAtomic,
	)
	if !sameERC20PlanIdentity(plan, claim, wantOutcome, wantAmount) {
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
		leg.GasLimit == 0 &&
		leg.FeeObservedBaseFeeAtomic.IsZero() &&
		leg.LegacyGasPriceAtomic.IsZero() &&
		leg.MaxPriorityFeeAtomic.IsZero() &&
		leg.MaxFeePerGasAtomic.IsZero() &&
		leg.MaximumFeeAtomic.Exponent() == 0 &&
		leg.MaximumFeeAtomic.Cmp(exactAtomic(new(big.Int))) > 0
}

// Encoded by the signing package, so the bytes priced are the bytes later signed.
func tronTRC20TransferCalldataFor(
	destination string, amount *big.Int,
) ([]byte, error) {
	return tronoutbound.TRC20TransferData(destination, amount)
}
