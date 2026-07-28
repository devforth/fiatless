package evmsweep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"

	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	// ErrSolanaSPLPlanNode reports a node that is not the expected cluster, or
	// that answered something a fee ceiling cannot be built from.
	ErrSolanaSPLPlanNode = errors.New("Solana SPL sweep planning node identity is invalid")
	// ErrSolanaSPLAmountRange reports a token amount that does not fit the u64 an
	// SPL instruction carries. It is a REFUSAL rather than a clamp: a truncated
	// amount is a transfer of the wrong number that every address check still
	// passes.
	ErrSolanaSPLAmountRange = errors.New(
		"Solana SPL sweep amount does not fit the instruction's u64",
	)
)

// PlanSolanaSPLLegs fixes an immutable SPL consolidation plan for one observed
// item.
//
// # ONE LEG, ALWAYS
//
// This is the structural difference from every other family, and it is the whole
// reason Solana consolidation is simpler than Tron's. A Solana transaction names
// its FEE PAYER separately from the accounts it acts on, so the treasury pays for
// a transfer the deposit wallet authorises, in one atomic transaction carrying
// two signatures. There is no gas top-up to send first, no dependent second leg,
// no ordering rule to enforce, and no permanent native dust left in a deposit
// address to pay for its own next sweep.
//
// Migration 86 states the same fact from the database's side: the gas_top_up arm
// of validate_new_evm_sweep_leg_execution requires a two-leg plan, so a top-up
// execution against one of these is refused rather than merely unused.
//
// # What the ceiling covers
//
// The base fee for two signatures, plus the rent-exempt minimum for the
// TREASURY's associated token account when that account does not yet exist.
// Rent is a third reservation purpose beside principal and fee — migration 62
// made account_rent first-class in the reorg model — and it is paid by the
// treasury, which is also the owner of the account being created, so the money
// stays inside the project either way.
//
// prepareERC20Plan, buildERC20PlanWithoutFees, calculateERC20Plan and
// persistERC20Plan are reused verbatim: the claim, the sweep arithmetic and the
// insert are chain-neutral. A TOKEN sweep's arithmetic needs no Solana variant,
// unlike the native one — calculateERC20Plan already subtracts no fee, because a
// token balance never pays a fee in its own denomination on any chain.
func (s *Store) PlanSolanaSPLLegs(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network SolanaPlanningNetwork,
) (models.EVMSweepERC20Plan, []models.EVMSweepERC20PlanLeg, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		observationID == uuid.Nil || !validSolanaReservationNetwork(network) {
		return models.EVMSweepERC20Plan{}, nil, false,
			errors.New("invalid Solana SPL leg planning request")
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
		claim.Item.Namespace != SolanaProfile.Namespace || claim.Item.ChainID != 0 {
		return models.EVMSweepERC20Plan{}, nil, false, ErrSolanaSPLPlanNode
	}

	if existing != nil {
		if err := erc20PlanQuoteFreshness(*existing, claim); err != nil {
			return models.EVMSweepERC20Plan{}, nil, false, err
		}
		if !validSolanaSPLPlan(*existing, claim, network) {
			return models.EVMSweepERC20Plan{}, nil, false, ErrERC20PlanConflict
		}
		return existing.plan, cloneERC20PlanLegs(existing.legs), true, nil
	}

	proposed, err := buildERC20PlanWithoutFees(claim)
	if err != nil {
		return models.EVMSweepERC20Plan{}, nil, false, err
	}
	if proposed.plan.Outcome == models.EVMSweepERC20PlanOutcomeTransfer {
		proposed, err = priceSolanaSPLPlan(
			ctx, s.db.WithContext(ctx), claim, proposed, network,
		)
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
			if err := erc20PlanQuoteFreshness(*persisted, revalidated); err != nil {
				return err
			}
			if !validSolanaSPLPlan(*persisted, revalidated, network) {
				return ErrERC20PlanConflict
			}
			evidence, replayed = *persisted, true
			return nil
		}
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

// priceSolanaSPLPlan quotes the single leg and the rent its transaction may owe.
func priceSolanaSPLPlan(
	ctx context.Context,
	db *gorm.DB,
	claim erc20PlanClaim,
	proposed erc20PlanEvidence,
	network SolanaPlanningNetwork,
) (erc20PlanEvidence, error) {
	observedReference, err := network.node.NetworkReference(ctx)
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	if observedReference != network.reference {
		return erc20PlanEvidence{}, ErrSolanaSPLPlanNode
	}

	transferData, err := solanaSPLTransferData(
		proposed.plan.TokenAmountAtomic.Coefficient(), claim.Item.TokenDecimals,
	)
	if err != nil {
		return erc20PlanEvidence{}, err
	}

	quoteStartedAt, err := loadPlanningDatabaseTime(db)
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	// The rent the TREASURY's token account may owe. Asking the node is what
	// makes this honest in both directions: reporting rent for an account that
	// already exists debits the project for money nothing spent, and reporting
	// none for an account that does not exist funds it out of a hold nobody took.
	// A node error is never flattened into "no rent needed" — DestinationAccountRent
	// refuses instead, which stops the plan rather than guessing.
	rent, err := network.node.TokenAccountRentLamports(
		ctx, proposed.plan.TreasuryAddress, claim.Item.TokenContractAddress,
	)
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	maximumFee, err := solanaMaximumFeeLamports(SolanaFeeRequirement{
		LamportsPerSignature: network.lamportsPerSignature,
		AccountRentLamports:  rent,
	})
	if err != nil {
		return erc20PlanEvidence{}, fmt.Errorf("%w: %v", ErrSolanaSPLPlanNode, err)
	}

	proposed.plan.FeePolicy = solanaSweepFeePolicy
	proposed.plan.FeePolicyDigest = network.policyDigest
	proposed.plan.FeeQuoteStartedAt = &quoteStartedAt
	proposed.legs = append(proposed.legs, buildSolanaSPLPlanLeg(
		proposed.plan, claim, transferData, network.provider, maximumFee,
	))
	proposed.plan.AggregateMaximumFeeAtomic = exactAtomic(big.NewInt(maximumFee))
	return proposed, nil
}

// buildSolanaSPLPlanLeg builds the one leg, in the shape migration 86's
// `solana_lamports` and ten-byte-calldata arms accept.
//
// ToAddress is the MINT, matching how the Tron path names the token contract:
// the leg's to-address is what the transaction is addressed to, and the
// RECIPIENT lives in the accounts the instruction names. The recipient is
// derived — never carried in a row — because an SPL instruction names ACCOUNTS
// rather than owners, so a wrong one sends the right token to the wrong holder
// while every check on the owner addresses still passes.
func buildSolanaSPLPlanLeg(
	plan models.EVMSweepERC20Plan,
	claim erc20PlanClaim,
	calldata []byte,
	provider string,
	maximumFeeLamports int64,
) models.EVMSweepERC20PlanLeg {
	kind := models.EVMSweepERC20PlanLegKindTokenTransfer
	return models.EVMSweepERC20PlanLeg{
		ID: erc20PlanLegID(plan.ID, kind), ERC20PlanID: plan.ID,
		BlockchainID: plan.BlockchainID,
		// Ordinal 0 with no dependency: the single-leg arm of
		// ck_evm_sweep_erc20_plan_legs_kind_shape, and the only shape a Solana
		// consolidation can have.
		Ordinal: 0, Kind: kind, DependsOnLegID: nil,
		FromAddress: plan.SourceAddress, ToAddress: plan.TokenContractAddress,
		ValueAtomic: exactAtomic(new(big.Int)), Calldata: bytes.Clone(calldata),
		CalldataDigest:           calldataDigest(calldata),
		FeeObservedBlockPosition: claim.Observation.BlockPosition,
		FeeObservedBlockHash:     claim.Observation.BlockHash,
		FeeObservedBaseFeeAtomic: exactAtomic(new(big.Int)),
		FeeProvider:              provider,
		FeeMode:                  solanaLamportsFeeMode,
		// Every EVM fee dimension is zero, which is what the solana_lamports arm
		// requires. Set explicitly so a reader can see the absence is intentional.
		GasLimit:             0,
		LegacyGasPriceAtomic: exactAtomic(new(big.Int)),
		MaxPriorityFeeAtomic: exactAtomic(new(big.Int)),
		MaxFeePerGasAtomic:   exactAtomic(new(big.Int)),
		MaximumFeeAtomic:     exactAtomic(big.NewInt(maximumFeeLamports)),
	}
}

// validSolanaSPLPlan cross-checks a persisted plan against the claim it was
// built from, so a replay cannot accept a plan built for different evidence.
//
// It recomputes the outcome, the amount and the calldata rather than trusting
// the stored ones. The schema checks that the aggregate equals the sum of the
// legs; it cannot check that the CALLDATA encodes this plan's amount at this
// mint's scale, and a leg whose bytes encode a different number is a transfer of
// that number.
func validSolanaSPLPlan(
	evidence erc20PlanEvidence,
	claim erc20PlanClaim,
	network SolanaPlanningNetwork,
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
		// A Solana plan carries NO EIP-155 fence, in both directions.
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
		plan.FeePolicy != solanaSweepFeePolicy ||
		plan.FeePolicyDigest != network.policyDigest ||
		// EXACTLY ONE. A second leg on this chain would be a gas top-up for a
		// shortfall that cannot exist, and the ordering rule it implies would
		// deadlock a plan nothing can settle first.
		len(evidence.legs) != 1 {
		return false
	}
	leg := evidence.legs[0]
	data, err := solanaSPLTransferData(
		plan.TokenAmountAtomic.Coefficient(), claim.Item.TokenDecimals,
	)
	if err != nil {
		return false
	}
	return leg.ERC20PlanID == plan.ID && leg.BlockchainID == plan.BlockchainID &&
		leg.ID == erc20PlanLegID(plan.ID, leg.Kind) &&
		leg.Kind == models.EVMSweepERC20PlanLegKindTokenTransfer &&
		leg.Ordinal == 0 && leg.DependsOnLegID == nil &&
		leg.FromAddress == plan.SourceAddress &&
		leg.ToAddress == plan.TokenContractAddress &&
		leg.ValueAtomic.IsZero() &&
		bytes.Equal(leg.Calldata, data) &&
		leg.CalldataDigest == calldataDigest(data) &&
		leg.FeeObservedBlockPosition == claim.Observation.BlockPosition &&
		leg.FeeObservedBlockHash == claim.Observation.BlockHash &&
		leg.FeeProvider == network.provider &&
		leg.FeeMode == solanaLamportsFeeMode &&
		leg.GasLimit == 0 &&
		leg.FeeObservedBaseFeeAtomic.IsZero() &&
		leg.LegacyGasPriceAtomic.IsZero() &&
		leg.MaxPriorityFeeAtomic.IsZero() &&
		leg.MaxFeePerGasAtomic.IsZero() &&
		leg.MaximumFeeAtomic.Exponent() == 0 &&
		leg.MaximumFeeAtomic.Cmp(exactAtomic(new(big.Int))) > 0 &&
		plan.AggregateMaximumFeeAtomic.Cmp(leg.MaximumFeeAtomic) == 0
}

// solanaSPLTransferData encodes the instruction payload from a plan's own
// amount and the mint's scale.
//
// It delegates to internal/solanaoutbound, which is the package that SIGNS these
// instructions, so the bytes a plan prices and pins a digest for are by
// construction the bytes that later get signed. A second encoder here would be a
// second implementation of one wire format on a money path.
func solanaSPLTransferData(amount *big.Int, decimals int) ([]byte, error) {
	if amount == nil || amount.Sign() <= 0 {
		return nil, fmt.Errorf("%w: a Solana SPL sweep needs a positive amount",
			ErrSolanaSPLPlanNode)
	}
	// The u64 boundary, checked BEFORE the conversion. big.Int.Uint64 on a wider
	// value is undefined and in practice truncates, so a balance above
	// MaxUint64 would silently become a small number and be swept as that.
	if !amount.IsUint64() {
		return nil, ErrSolanaSPLAmountRange
	}
	if decimals < 0 || decimals > math.MaxUint8 {
		return nil, fmt.Errorf(
			"%w: a mint scale of %d is not a u8", ErrSolanaSPLPlanNode, decimals)
	}
	return solanaoutbound.SPLTransferCheckedData(amount.Uint64(), uint8(decimals))
}
