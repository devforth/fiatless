package evmsweep

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/sweeps"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const outboundFeeBasisPoints = uint64(10_000)

var (
	ErrNoNativePlanItem   = errors.New("no eligible EVM native sweep item to plan")
	ErrNativePlanStale    = errors.New("EVM native sweep plan became stale")
	ErrNativePlanConflict = errors.New(
		"EVM native sweep plan conflicts with persisted evidence",
	)
)

type NativePlanningNetwork struct {
	blockchainID uuid.UUID
	chainID      int64
	provider     string
	node         NativePlanningRPC
	policy       evmoutbound.NetworkPolicy
	feePolicy    models.WithdrawalFeePolicy
	policyDigest string
	opStack      bool
}

// Its legs also hold the L1 data fee the GasPriceOracle prices.
func (n NativePlanningNetwork) OnOPStack() NativePlanningNetwork {
	n.opStack = true
	return n
}

func (n NativePlanningNetwork) pricing() sweeps.EVMNetwork {
	return sweeps.EVMNetwork{
		BlockchainID: n.blockchainID, ChainID: n.chainID, Policy: n.policy, FeePolicy: n.feePolicy, OPStack: n.opStack,
	}
}

func NewNativePlanningNetwork(
	blockchainID uuid.UUID,
	chainID int64,
	provider string,
	node NativePlanningRPC,
	policy evmoutbound.NetworkPolicy,
	feePolicy models.WithdrawalFeePolicy,
) (NativePlanningNetwork, error) {
	provider = strings.TrimSpace(provider)
	if blockchainID == uuid.Nil || chainID <= 0 || node == nil ||
		!validObservationProvider(provider) {
		return NativePlanningNetwork{}, errors.New("invalid EVM native planning network")
	}
	policyDigest, err := evmoutbound.NetworkPolicyDigest(policy, feePolicy)
	if err != nil {
		return NativePlanningNetwork{}, errors.New("invalid EVM native planning network")
	}
	policy.MaximumFeePerGasAtomic = new(big.Int).Set(policy.MaximumFeePerGasAtomic)
	policy.MaximumTotalFeeAtomic = new(big.Int).Set(policy.MaximumTotalFeeAtomic)
	return NativePlanningNetwork{
		blockchainID: blockchainID, chainID: chainID, provider: provider,
		node: node, policy: policy, feePolicy: feePolicy, policyDigest: policyDigest,
	}, nil
}

type nativePlanItem struct {
	ItemID          uuid.UUID `gorm:"column:item_id"`
	DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
	WalletID        uuid.UUID `gorm:"column:wallet_id"`
	SourceAddress   string    `gorm:"column:source_address"`
	WalletAddress   string    `gorm:"column:wallet_address"`
	TreasuryAddress string    `gorm:"column:treasury_address"`
	DerivationPath  string    `gorm:"column:derivation_path"`
	Decimals        int       `gorm:"column:decimals"`
	Namespace       string    `gorm:"column:namespace"`
	Reference       string    `gorm:"column:reference"`
	ChainID         int64
	Status          models.EVMSweepItemStatus `gorm:"column:status"`
	SkipReasonCode  *string                   `gorm:"column:skip_reason_code"`
}

type nativePlanClaim struct {
	Session       planningSessionRow
	Item          nativePlanItem
	Observation   models.EVMSweepBalanceObservation
	MinimumAtomic *big.Int
	RetainAtomic  *big.Int
	CeilingAtomic *big.Int
	Freshness     planningFreshness
}

// Node calls run between two short, fully revalidated transactions, never inside one.
func (s *Store) PlanNativeLeg(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network NativePlanningNetwork,
) (models.EVMSweepNativePlan, bool, error) {
	policyDigest, policyErr := evmoutbound.NetworkPolicyDigest(network.policy, network.feePolicy)
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		observationID == uuid.Nil || network.blockchainID == uuid.Nil ||
		network.chainID <= 0 || network.node == nil ||
		!validObservationProvider(network.provider) || policyErr != nil ||
		network.policyDigest != policyDigest {
		return models.EVMSweepNativePlan{}, false,
			errors.New("invalid EVM native leg planning request")
	}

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
	if claim.Session.BlockchainID != network.blockchainID || claim.Item.ChainID != network.chainID {
		return models.EVMSweepNativePlan{}, false, ErrNativePlanNode
	}
	if existing != nil {
		if err := nativePlanQuoteFreshness(*existing, claim); err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		if !validNativePlan(*existing, claim, network) {
			return models.EVMSweepNativePlan{}, false, ErrNativePlanConflict
		}
		if existing.Outcome == models.EVMSweepNativePlanOutcomeTransfer {
			if err := probeNativeReplay(ctx, network, claim, *existing); err != nil {
				return models.EVMSweepNativePlan{}, false, err
			}
		}
		var revalidated models.EVMSweepNativePlan
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			current, persisted, err := s.prepareNativePlan(tx, itemID, observationID, true)
			if err != nil {
				return err
			}
			if !sameNativePlanClaim(current, claim) {
				return ErrNativePlanStale
			}
			if persisted == nil || !sameNativePlanEvidence(*persisted, *existing) ||
				!samePlanningEvidenceTimes(
					persisted.FeeQuoteStartedAt, existing.FeeQuoteStartedAt,
					persisted.PlannedAt, existing.PlannedAt,
				) {
				return ErrNativePlanConflict
			}
			if err := nativePlanQuoteFreshness(*persisted, current); err != nil {
				return err
			}
			if !validNativePlan(*persisted, current, network) {
				return ErrNativePlanConflict
			}
			revalidated = *persisted
			return nil
		})
		if err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		return revalidated, true, nil
	}

	priced, err := sweeps.PriceEVMNative(
		ctx, network.node, network.pricing(), nativeHolding(claim, claim.RetainAtomic), planningClock(ctx, s.db),
	)
	if err != nil {
		return models.EVMSweepNativePlan{}, false, err
	}
	proposed, err := buildNativePlan(claim, network, priced)
	if err != nil {
		return models.EVMSweepNativePlan{}, false, err
	}

	var planned models.EVMSweepNativePlan
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		current, existingPlan, err := s.prepareNativePlan(tx, itemID, observationID, true)
		if err != nil {
			return err
		}
		if !sameNativePlanClaim(current, claim) {
			return ErrNativePlanStale
		}
		if priced.Quote != nil {
			if err := validatePendingQuoteFreshness(current.Freshness, priced.Quote.StartedAt); err != nil {
				return err
			}
		}
		if existingPlan != nil {
			if err := nativePlanQuoteFreshness(*existingPlan, current); err != nil {
				return err
			}
			proposed.PlanGeneration = existingPlan.PlanGeneration
			if !validNativePlan(*existingPlan, current, network) ||
				!sameNativePlanEvidence(*existingPlan, proposed) {
				return ErrNativePlanConflict
			}
			planned, replayed = *existingPlan, true
			return nil
		}
		generation, err := nextNativePlanGeneration(
			tx, current.Item.ItemID, current.Observation,
		)
		if err != nil {
			return err
		}
		proposed.PlanGeneration = generation
		persisted, wasReplay, err := persistNativePlan(tx, current, proposed)
		if err != nil {
			return err
		}
		current.Freshness.databaseNow, err = loadPlanningDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := validatePlanningObservationFreshness(
			tx, current.Freshness, current.Observation.ObservedAt,
			current.Observation.BlockPosition, current.Observation.BlockID,
		); err != nil {
			if errors.Is(err, ErrPlanningEvidenceExpired) {
				return err
			}
			return ErrNativePlanStale
		}
		if err := nativePlanQuoteFreshness(persisted, current); err != nil {
			return err
		}
		if !validNativePlan(persisted, current, network) {
			return ErrNativePlanConflict
		}
		planned, replayed = persisted, wasReplay
		return nil
	})
	return planned, replayed, err
}

func probeNativeReplay(
	ctx context.Context,
	network NativePlanningNetwork,
	claim nativePlanClaim,
	existing models.EVMSweepNativePlan,
) error {
	if err := sweeps.OnceABurst(ctx, network.blockchainID, func() error {
		observedChainID, err := network.node.ChainID(ctx)
		if err != nil {
			return &NativePlanningRPCError{Cause: err}
		}
		if observedChainID == nil || !observedChainID.IsInt64() ||
			observedChainID.Int64() != network.chainID {
			return ErrNativePlanNode
		}
		return nil
	}); err != nil {
		return err
	}
	if err := sweeps.RequireCodeFreeAccounts(
		ctx, network.node, common.HexToHash(claim.Observation.BlockHash),
		common.HexToAddress(existing.SourceAddress),
		common.HexToAddress(existing.DestinationAddress),
	); err != nil {
		if errors.Is(err, ErrUnsupportedSweepAccount) {
			return err
		}
		return &NativePlanningRPCError{Cause: err}
	}
	return nil
}

// The claim's holding as sweeps prices it; retain is XRPL's reserve-inclusive one there.
func nativeHolding(claim nativePlanClaim, retain *big.Int) sweeps.Holding {
	return sweeps.Holding{
		Source: claim.Item.SourceAddress, Treasury: claim.Session.TreasuryAddress,
		BlockHash: claim.Observation.BlockHash, BlockPosition: claim.Observation.BlockPosition,
		Ceiling: claim.CeilingAtomic, Minimum: claim.MinimumAtomic, Retain: retain,
	}
}

// The database's clock, which stamps a quote's start.
func planningClock(ctx context.Context, db *gorm.DB) sweeps.Clock {
	return func() (time.Time, error) { return loadPlanningDatabaseTime(db.WithContext(ctx)) }
}

func (s *Store) prepareNativePlan(
	tx *gorm.DB,
	itemID uuid.UUID,
	observationID uuid.UUID,
	update bool,
) (nativePlanClaim, *models.EVMSweepNativePlan, error) {
	if err := tx.Exec(`LOCK TABLE evm_sweep_sessions IN ROW SHARE MODE`).Error; err != nil {
		return nativePlanClaim{}, nil, fmt.Errorf("lock EVM native planning sessions: %w", err)
	}
	var locator struct {
		SessionID uuid.UUID `gorm:"column:session_id"`
	}
	result := tx.Raw(`SELECT session_id FROM evm_sweep_items WHERE id = ?`, itemID).Scan(&locator)
	if result.Error != nil {
		return nativePlanClaim{}, nil, fmt.Errorf("locate EVM native planning session: %w", result.Error)
	}
	if result.RowsAffected != 1 || locator.SessionID == uuid.Nil {
		return nativePlanClaim{}, nil, ErrNoNativePlanItem
	}

	session, err := lockNativeObservationSession(tx, locator.SessionID, update)
	if err != nil {
		return nativePlanClaim{}, nil, err
	}
	authority, profile, err := lockPlanningAuthority(tx, session)
	if err != nil {
		return nativePlanClaim{}, nil, err
	}
	policy, digest, err := s.policies.Current().Resolve(
		profile.Namespace, authority.Reference,
		authority.AssetKey, authority.Standard, authority.Decimals,
	)
	if err != nil {
		return nativePlanClaim{}, nil, err
	}
	if digest != session.SweepPolicyDigest || authority.Standard != models.AssetStandardNative ||
		authority.Decimals == nil {
		return nativePlanClaim{}, nil, ErrPolicyUnavailable
	}
	reference, referenceBlock, err := lockNativeObservationReference(tx, session)
	if err != nil {
		return nativePlanClaim{}, nil, err
	}
	if err := requireNoEvidenceAboveReference(tx, itemID, referenceBlock); err != nil {
		return nativePlanClaim{}, nil, err
	}
	item, err := lockNativePlanItem(tx, session, itemID, update)
	if err != nil {
		return nativePlanClaim{}, nil, err
	}
	observation, err := lockNativePlanObservation(
		tx, session, item, observationID, reference, referenceBlock,
	)
	if err != nil {
		return nativePlanClaim{}, nil, err
	}
	existing, err := lockExistingNativePlan(tx, itemID, observationID, update)
	if err != nil {
		return nativePlanClaim{}, nil, err
	}
	if existing == nil {
		if item.Status != models.EVMSweepItemStatusQueued || item.SkipReasonCode != nil {
			return nativePlanClaim{}, nil, ErrNoNativePlanItem
		}
	} else {
		if !nativePlanMatchesItemState(*existing, item) {
			return nativePlanClaim{}, nil, ErrNativePlanConflict
		}
		latest, err := lockLatestNativePlanObservation(tx, itemID)
		if err != nil {
			return nativePlanClaim{}, nil, err
		}
		if latest.PlanGeneration != existing.PlanGeneration ||
			latest.ObservationID != existing.BalanceObservationID {
			return nativePlanClaim{}, nil, ErrNativePlanStale
		}
	}

	minimum, err := sweeps.PolicyAmountAtomic(policy.MinimumSweepAmount, *authority.Decimals)
	if err != nil || minimum.Sign() <= 0 {
		return nativePlanClaim{}, nil, ErrPolicyUnavailable
	}
	retain, err := sweeps.PolicyAmountAtomic(policy.RetainAmount, *authority.Decimals)
	if err != nil || retain.Sign() < 0 {
		return nativePlanClaim{}, nil, ErrPolicyUnavailable
	}
	confirmed := observation.ConfirmedEffectsBalanceAtomic.Coefficient()
	node := observation.NodeBalanceAtomic.Coefficient()
	ceiling := new(big.Int).Set(confirmed)
	if node.Cmp(ceiling) < 0 {
		ceiling.Set(node)
	}
	databaseNow, err := loadPlanningDatabaseTime(tx)
	if err != nil {
		return nativePlanClaim{}, nil, err
	}
	freshness := planningFreshness{
		databaseNow: databaseNow, referencePosition: referenceBlock.Position,
		referenceBlockID: referenceBlock.ID, policy: policy,
	}
	if err := validatePlanningObservationFreshness(
		tx, freshness, observation.ObservedAt, observation.BlockPosition, observation.BlockID,
	); err != nil {
		if errors.Is(err, ErrPlanningEvidenceExpired) {
			return nativePlanClaim{}, nil, err
		}
		return nativePlanClaim{}, nil, ErrNativePlanStale
	}
	return nativePlanClaim{
		Session: session, Item: item, Observation: observation,
		MinimumAtomic: minimum, RetainAtomic: retain, CeilingAtomic: ceiling,
		Freshness: freshness,
	}, existing, nil
}

func lockNativePlanItem(
	tx *gorm.DB,
	session planningSessionRow,
	itemID uuid.UUID,
	update bool,
) (nativePlanItem, error) {
	lock := "FOR SHARE"
	if update {
		lock = "FOR UPDATE OF item FOR SHARE OF deposit, wallet, metadata, asset, runtime"
	}
	profile, _, err := readNetworkProfile(tx, session.BlockchainID)
	if err != nil {
		return nativePlanItem{}, err
	}
	var item nativePlanItem
	result := tx.Raw(`
		SELECT item.id AS item_id, item.deposit_wallet_id, deposit.wallet_id,
		       `+profile.custodyAddressColumns()+`,
		       item.derivation_path, asset.decimals,
		       runtime.namespace, runtime.reference,
		       item.status, item.skip_reason_code
		  FROM evm_sweep_items AS item
		  JOIN deposit_wallets AS deposit
		    ON deposit.id = item.deposit_wallet_id
		   AND deposit.blockchain_id = item.blockchain_id
		  JOIN wallets AS wallet ON wallet.id = deposit.wallet_id
		  JOIN wallet_meta AS metadata
		    ON metadata.id = wallet.meta_id AND metadata.blockchain_id = deposit.blockchain_id
		  JOIN chain_assets AS asset
		    ON asset.id = item.chain_asset_id AND asset.blockchain_id = item.blockchain_id
		  JOIN chain_runtime_identities AS runtime
		    ON runtime.blockchain_id = item.blockchain_id
		 WHERE item.id = ? AND item.session_id = ?
		   AND item.blockchain_id = ? AND item.chain_asset_id = ?
		   AND item.status IN ('queued','skipped')
		   AND deposit.status = 'active' AND deposit.history_sync_status = 'completed'
		   AND deposit.history_sync_completed_at IS NOT NULL
		   AND asset.standard = 'native' AND asset.amount_model = 'atomic_integer'
		   AND asset.decimals BETWEEN 0 AND 255
		 `+lock, itemID, session.SessionID,
		session.BlockchainID, session.ChainAssetID).Scan(&item)
	if result.Error != nil {
		return nativePlanItem{}, fmt.Errorf("lock native sweep planning item: %w", result.Error)
	}
	// Derived in Go: a SQL cast raises 22P02 on a Tron reference.
	item.ChainID, err = profile.chainIDFrom(item.Reference)
	if err != nil {
		return nativePlanItem{}, err
	}
	if result.RowsAffected != 1 || item.ItemID == uuid.Nil || item.WalletID == uuid.Nil ||
		(item.ChainID > 0) != (profile.Namespace == EIP155Profile.Namespace) ||
		!profile.canonicalStoredAddress(item.SourceAddress) {
		return nativePlanItem{}, ErrNoNativePlanItem
	}
	if err := validatePlanningCandidate(profile, session, planningCandidate{
		DepositWalletID: item.DepositWalletID, SourceAddress: item.SourceAddress,
		WalletAddress: item.WalletAddress, TreasuryAddress: item.TreasuryAddress,
		DerivationPath: item.DerivationPath,
	}); err != nil {
		return nativePlanItem{}, err
	}
	return item, nil
}

func lockNativePlanObservation(
	tx *gorm.DB,
	session planningSessionRow,
	item nativePlanItem,
	observationID uuid.UUID,
	reference nativeObservationReference,
	referenceBlock nativeObservationBlock,
) (models.EVMSweepBalanceObservation, error) {
	var observation models.EVMSweepBalanceObservation
	result := tx.Raw(`
		SELECT *
		  FROM evm_sweep_balance_observations
		 WHERE id = ? AND evm_sweep_item_id = ? AND blockchain_id = ?
		 FOR SHARE
	`, observationID, item.ItemID, session.BlockchainID).Scan(&observation)
	if result.Error != nil {
		return models.EVMSweepBalanceObservation{},
			fmt.Errorf("lock EVM native planning observation: %w", result.Error)
	}
	if result.RowsAffected != 1 || observation.ID == uuid.Nil ||
		observation.CheckpointID != reference.CheckpointID ||
		observation.CheckpointVersion > reference.CheckpointVersion ||
		observation.ConfirmationPolicyID != reference.ConfirmationPolicyID ||
		observation.ConfirmationPolicyVersion != reference.ConfirmationVersion ||
		observation.BlockPosition > referenceBlock.Position ||
		observation.SourceAddress != item.SourceAddress ||
		!sameReplayFence(observation.EIP155ChainID, item.ChainID) ||
		observation.ConfirmedEffectsBalanceAtomic.Exponent() != 0 ||
		observation.NodeBalanceAtomic.Exponent() != 0 ||
		observation.ConfirmedEffectsBalanceAtomic.Cmp(exactAtomic(big.NewInt(0))) < 0 ||
		observation.NodeBalanceAtomic.Cmp(exactAtomic(big.NewInt(0))) < 0 ||
		!validObservationProvider(observation.Provider) {
		return models.EVMSweepBalanceObservation{}, ErrNativePlanStale
	}
	block, err := lockNativeObservationBlock(
		tx, session.BlockchainID, observation.BlockPosition, observation.BlockHash,
	)
	if err != nil || block.ID != observation.BlockID || block.BlockHash != observation.BlockHash {
		if err != nil && !errors.Is(err, ErrCheckpointUnavailable) {
			return models.EVMSweepBalanceObservation{}, err
		}
		return models.EVMSweepBalanceObservation{}, ErrNativePlanStale
	}
	confirmed, err := loadConfirmedNativeAtomic(tx, session, nativeObservationItem{
		ItemID: item.ItemID, DepositWalletID: item.DepositWalletID, WalletID: item.WalletID,
		SourceAddress: item.SourceAddress, DerivationPath: item.DerivationPath,
		Decimals: item.Decimals, ChainID: item.ChainID,
	}, observation.BlockPosition)
	if err != nil {
		return models.EVMSweepBalanceObservation{}, err
	}
	// Still canonical, so a confirmation landed since the observation: back-pressure, the lane observes again.
	if confirmed.Cmp(observation.ConfirmedEffectsBalanceAtomic.Coefficient()) != 0 {
		return models.EVMSweepBalanceObservation{}, ErrCheckpointUnavailable
	}
	return observation, nil
}

func lockExistingNativePlan(
	tx *gorm.DB,
	itemID uuid.UUID,
	observationID uuid.UUID,
	update bool,
) (*models.EVMSweepNativePlan, error) {
	lock := "FOR SHARE"
	if update {
		lock = "FOR UPDATE"
	}
	var plan models.EVMSweepNativePlan
	result := tx.Raw(`
		SELECT * FROM evm_sweep_native_plans
		 WHERE evm_sweep_item_id = ? AND balance_observation_id = ? `+lock,
		itemID, observationID).Scan(&plan)
	if result.Error != nil {
		return nil, fmt.Errorf("load existing EVM native plan: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	if result.RowsAffected != 1 || plan.ID == uuid.Nil {
		return nil, ErrNativePlanConflict
	}
	return &plan, nil
}

func nextNativePlanGeneration(
	tx *gorm.DB,
	itemID uuid.UUID,
	observation models.EVMSweepBalanceObservation,
) (int64, error) {
	latest, err := lockLatestNativePlanObservation(tx, itemID)
	if err != nil {
		return 0, err
	}
	generation, ok := nextPlanGenerationForObservation(
		latest, observation.ID, observation.BlockID,
		observation.BlockPosition, observation.CheckpointVersion,
	)
	if !ok {
		return 0, ErrNativePlanStale
	}
	return generation, nil
}

func lockLatestNativePlanObservation(
	tx *gorm.DB,
	itemID uuid.UUID,
) (latestPlanObservation, error) {
	return lockLatestPlanObservation(
		tx, itemID, "EVM native",
		"evm_sweep_native_plans", "evm_sweep_balance_observations",
		"balance_observation_id", ErrNativePlanConflict,
	)
}

func persistNativePlan(
	tx *gorm.DB,
	claim nativePlanClaim,
	proposed models.EVMSweepNativePlan,
) (models.EVMSweepNativePlan, bool, error) {
	insert := tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO evm_sweep_native_plans (
			id, evm_sweep_item_id, balance_observation_id, blockchain_id, chain_asset_id,
			plan_generation,
			outcome, source_address, destination_address, eip155_chain_id,
			sweep_policy_digest, balance_ceiling_atomic, minimum_sweep_amount_atomic,
			retain_amount_atomic, fee_policy, fee_mode, fee_provider,
			fee_policy_digest, fee_observed_block_position, fee_observed_block_hash,
			fee_observed_base_fee_atomic, gas_limit, legacy_gas_price_atomic,
			max_priority_fee_atomic, max_fee_per_gas_atomic, maximum_fee_atomic, rollup_fee_atomic,
			amount_atomic, fee_quote_started_at, planned_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, db_time.now
		  FROM db_time
		ON CONFLICT DO NOTHING
	`, proposed.ID, proposed.EVMSweepItemID, proposed.BalanceObservationID,
		proposed.BlockchainID, proposed.ChainAssetID, proposed.PlanGeneration, proposed.Outcome,
		proposed.SourceAddress, proposed.DestinationAddress, proposed.EIP155ChainID,
		proposed.SweepPolicyDigest, proposed.BalanceCeilingAtomic.String(),
		proposed.MinimumSweepAmountAtomic.String(), proposed.RetainAmountAtomic.String(),
		proposed.FeePolicy, proposed.FeeMode, proposed.FeeProvider,
		proposed.FeePolicyDigest, proposed.FeeObservedBlockPosition,
		proposed.FeeObservedBlockHash, proposed.FeeObservedBaseFeeAtomic.String(), proposed.GasLimit,
		proposed.LegacyGasPriceAtomic.String(), proposed.MaxPriorityFeeAtomic.String(),
		proposed.MaxFeePerGasAtomic.String(), proposed.MaximumFeeAtomic.String(),
		proposed.RollupFeeAtomic.String(), proposed.AmountAtomic.String(), proposed.FeeQuoteStartedAt)
	if insert.Error != nil {
		return models.EVMSweepNativePlan{}, false,
			fmt.Errorf("persist EVM native plan: %w", insert.Error)
	}
	if insert.RowsAffected == 1 && proposed.Outcome != models.EVMSweepNativePlanOutcomeTransfer {
		result := tx.Exec(`
			UPDATE evm_sweep_items
			   SET status = 'skipped', skip_reason_code = ?, updated_at = clock_timestamp()
			 WHERE id = ? AND session_id = ? AND status = 'queued' AND skip_reason_code IS NULL
		`, proposed.Outcome, proposed.EVMSweepItemID, claim.Session.SessionID)
		if err := requireOneRow(
			result, "skip EVM native sweep item", ErrNativePlanStale,
		); err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
	}

	var persisted models.EVMSweepNativePlan
	result := tx.Raw(`
		SELECT * FROM evm_sweep_native_plans
		 WHERE evm_sweep_item_id = ? AND balance_observation_id = ? FOR SHARE
	`, proposed.EVMSweepItemID, proposed.BalanceObservationID).Scan(&persisted)
	if result.Error != nil {
		return models.EVMSweepNativePlan{}, false,
			fmt.Errorf("load persisted EVM native plan: %w", result.Error)
	}
	if result.RowsAffected != 1 || !sameNativePlanEvidence(persisted, proposed) ||
		persisted.PlannedAt.IsZero() {
		return models.EVMSweepNativePlan{}, false, ErrNativePlanConflict
	}
	return persisted, insert.RowsAffected == 0, nil
}

func newNativePlanShell(
	claim nativePlanClaim,
	outcome models.EVMSweepNativePlanOutcome,
	amount *big.Int,
	retain *big.Int,
) models.EVMSweepNativePlan {
	return models.EVMSweepNativePlan{
		ID:             nativePlanID(claim.Item.ItemID, claim.Observation.ID),
		EVMSweepItemID: claim.Item.ItemID, BalanceObservationID: claim.Observation.ID,
		BlockchainID: claim.Session.BlockchainID, ChainAssetID: claim.Session.ChainAssetID,
		Outcome: outcome, SourceAddress: claim.Item.SourceAddress,
		DestinationAddress:       claim.Session.TreasuryAddress,
		EIP155ChainID:            storedReplayFence(claim.Item.ChainID),
		SweepPolicyDigest:        claim.Session.SweepPolicyDigest,
		BalanceCeilingAtomic:     exactAtomic(claim.CeilingAtomic),
		MinimumSweepAmountAtomic: exactAtomic(claim.MinimumAtomic),
		RetainAmountAtomic:       exactAtomic(retain),
		FeePolicy:                "none", FeeMode: models.EVMSweepFeeModeNone,
		FeeObservedBaseFeeAtomic: exactAtomic(big.NewInt(0)),
		LegacyGasPriceAtomic:     exactAtomic(big.NewInt(0)),
		MaxPriorityFeeAtomic:     exactAtomic(big.NewInt(0)),
		MaxFeePerGasAtomic:       exactAtomic(big.NewInt(0)),
		MaximumFeeAtomic:         exactAtomic(big.NewInt(0)), AmountAtomic: exactAtomic(amount),
	}
}

// The plan row of a priced holding: its verdict and amount, and the fee it holds once one was priced.
func buildNativePlan(
	claim nativePlanClaim,
	network NativePlanningNetwork,
	priced sweeps.Plan,
) (models.EVMSweepNativePlan, error) {
	plan := newNativePlanShell(claim, nativeOutcome(priced.Verdict), priced.Amount, claim.RetainAtomic)
	if priced.Quote == nil {
		return plan, nil
	}
	estimate := priced.Legs[0].EVM
	plan.FeePolicy = string(network.feePolicy)
	plan.FeeProvider = network.provider
	plan.FeePolicyDigest = network.policyDigest
	quoteStartedAt := priced.Quote.StartedAt
	plan.FeeQuoteStartedAt = &quoteStartedAt
	plan.FeeObservedBlockPosition = priced.Quote.BlockPosition
	plan.FeeObservedBlockHash = priced.Quote.BlockHash
	plan.FeeObservedBaseFeeAtomic = exactAtomic(priced.Quote.BaseFee)
	plan.GasLimit = int64(estimate.GasLimit)
	plan.MaximumFeeAtomic = exactAtomic(priced.MaxFee)
	plan.RollupFeeAtomic = exactAtomic(priced.Legs[0].RollupFee)
	if estimate.LegacyGasPrice != nil {
		plan.FeeMode = models.EVMSweepFeeModeLegacy
		plan.LegacyGasPriceAtomic = exactAtomic(estimate.LegacyGasPrice)
	} else {
		plan.FeeMode = models.EVMSweepFeeModeEIP1559
		plan.MaxPriorityFeeAtomic = exactAtomic(estimate.MaxPriorityFeePerGas)
		plan.MaxFeePerGasAtomic = exactAtomic(estimate.MaxFeePerGas)
	}
	return plan, nil
}

// The row's spelling of a verdict: a native transfer is "native_transfer".
func nativeOutcome(verdict sweeps.Verdict) models.EVMSweepNativePlanOutcome {
	if verdict == sweeps.VerdictTransfer {
		return models.EVMSweepNativePlanOutcomeTransfer
	}
	return models.EVMSweepNativePlanOutcome(verdict)
}

// The amount rule, sweeps.Amount, in the row's outcomes; a nil maximumFee means no fee term.
func calculateNativePlan(
	ceiling *big.Int,
	minimum *big.Int,
	retain *big.Int,
	maximumFee *big.Int,
) (models.EVMSweepNativePlanOutcome, *big.Int) {
	verdict, amount := sweeps.Amount(ceiling, minimum, retain, maximumFee)
	return nativeOutcome(verdict), amount
}

// retain is a parameter: XRPL must compare its reserve-inclusive retain, not the policy's.
func sameNativePlanIdentity(
	plan models.EVMSweepNativePlan, claim nativePlanClaim, retain *big.Int,
) bool {
	return plan.ID == nativePlanID(claim.Item.ItemID, claim.Observation.ID) &&
		plan.EVMSweepItemID == claim.Item.ItemID &&
		plan.BalanceObservationID == claim.Observation.ID &&
		plan.PlanGeneration > 0 &&
		plan.BlockchainID == claim.Session.BlockchainID &&
		plan.ChainAssetID == claim.Session.ChainAssetID &&
		plan.SourceAddress == claim.Item.SourceAddress &&
		// Exact: the session treasury is already canonical; re-folding corrupts a base58 address.
		plan.DestinationAddress == claim.Session.TreasuryAddress &&
		sameReplayFence(plan.EIP155ChainID, claim.Item.ChainID) &&
		plan.SweepPolicyDigest == claim.Session.SweepPolicyDigest &&
		plan.BalanceCeilingAtomic.Cmp(exactAtomic(claim.CeilingAtomic)) == 0 &&
		plan.MinimumSweepAmountAtomic.Cmp(exactAtomic(claim.MinimumAtomic)) == 0 &&
		plan.RetainAmountAtomic.Cmp(exactAtomic(retain)) == 0
}

func validNativePlan(
	plan models.EVMSweepNativePlan,
	claim nativePlanClaim,
	network NativePlanningNetwork,
) bool {
	if !sameNativePlanIdentity(plan, claim, claim.RetainAtomic) ||
		plan.PlannedAt.IsZero() || claim.Freshness.databaseNow.IsZero() ||
		plan.PlannedAt.After(claim.Freshness.databaseNow) {
		return false
	}
	var fee *evmoutbound.TransferFeeEstimate
	switch plan.FeeMode {
	case models.EVMSweepFeeModeNone:
		if plan.FeeQuoteStartedAt != nil || plan.FeePolicy != "none" || plan.FeeProvider != "" ||
			plan.FeePolicyDigest != "" || plan.FeeObservedBlockHash != "" ||
			plan.FeeObservedBlockPosition != 0 || plan.GasLimit != 0 ||
			!plan.FeeObservedBaseFeeAtomic.IsZero() ||
			!plan.LegacyGasPriceAtomic.IsZero() || !plan.MaxPriorityFeeAtomic.IsZero() ||
			!plan.MaxFeePerGasAtomic.IsZero() || !plan.MaximumFeeAtomic.IsZero() {
			return false
		}
	case models.EVMSweepFeeModeLegacy, models.EVMSweepFeeModeEIP1559:
		if plan.FeeQuoteStartedAt == nil || plan.FeeQuoteStartedAt.After(plan.PlannedAt) ||
			plan.FeePolicy != string(network.feePolicy) ||
			plan.FeePolicyDigest != network.policyDigest ||
			!validObservationProvider(plan.FeeProvider) || plan.GasLimit <= 0 ||
			plan.FeeObservedBlockPosition != claim.Observation.BlockPosition ||
			plan.FeeObservedBlockHash != strings.ToLower(claim.Observation.BlockHash) ||
			plan.FeeObservedBaseFeeAtomic.Exponent() != 0 ||
			uint64(plan.GasLimit) > network.policy.MaximumGasLimit ||
			plan.MaximumFeeAtomic.Cmp(exactAtomic(network.policy.MaximumTotalFeeAtomic)) > 0 ||
			!validRollupFee(plan.RollupFeeAtomic, network.opStack) {
			return false
		}
		fee = &evmoutbound.TransferFeeEstimate{
			ObservedBlockPosition: plan.FeeObservedBlockPosition,
			GasLimit:              uint64(plan.GasLimit), MaximumFeeAtomic: plan.MaximumFeeAtomic.Coefficient(),
		}
		// The gas maximum the plan signs, beside the L1 fee it holds.
		gasMaximum := new(big.Int).Sub(fee.MaximumFeeAtomic, plan.RollupFeeAtomic.Coefficient())
		if plan.FeeMode == models.EVMSweepFeeModeLegacy {
			fee.LegacyGasPrice = plan.LegacyGasPriceAtomic.Coefficient()
			if !plan.FeeObservedBaseFeeAtomic.IsZero() ||
				!plan.MaxPriorityFeeAtomic.IsZero() || !plan.MaxFeePerGasAtomic.IsZero() ||
				fee.LegacyGasPrice.Sign() <= 0 ||
				fee.LegacyGasPrice.Cmp(network.policy.MaximumFeePerGasAtomic) > 0 {
				return false
			}
			calculated := new(big.Int).Mul(new(big.Int).SetUint64(fee.GasLimit), fee.LegacyGasPrice)
			if calculated.Cmp(gasMaximum) != 0 {
				return false
			}
		} else {
			baseFee := plan.FeeObservedBaseFeeAtomic.Coefficient()
			fee.MaxPriorityFeePerGas = plan.MaxPriorityFeeAtomic.Coefficient()
			fee.MaxFeePerGas = plan.MaxFeePerGasAtomic.Coefficient()
			if !plan.LegacyGasPriceAtomic.IsZero() || baseFee.Sign() < 0 || baseFee.BitLen() > 256 ||
				fee.MaxPriorityFeePerGas.Sign() <= 0 ||
				fee.MaxFeePerGas.Cmp(fee.MaxPriorityFeePerGas) < 0 ||
				fee.MaxFeePerGas.Cmp(network.policy.MaximumFeePerGasAtomic) > 0 {
				return false
			}
			expectedFeeCap := new(big.Int).Mul(
				baseFee, new(big.Int).SetUint64(network.policy.BaseFeeHeadroomBPS),
			)
			expectedFeeCap.Add(expectedFeeCap, new(big.Int).SetUint64(outboundFeeBasisPoints-1))
			expectedFeeCap.Div(expectedFeeCap, new(big.Int).SetUint64(outboundFeeBasisPoints))
			expectedFeeCap.Add(expectedFeeCap, fee.MaxPriorityFeePerGas)
			if expectedFeeCap.Cmp(fee.MaxFeePerGas) != 0 {
				return false
			}
			calculated := new(big.Int).Mul(new(big.Int).SetUint64(fee.GasLimit), fee.MaxFeePerGas)
			if calculated.Cmp(gasMaximum) != 0 {
				return false
			}
		}
	default:
		return false
	}
	var maximumFee *big.Int
	if fee != nil {
		maximumFee = fee.MaximumFeeAtomic
	}
	outcome, amount := calculateNativePlan(
		claim.CeilingAtomic, claim.MinimumAtomic, claim.RetainAtomic, maximumFee,
	)
	return plan.Outcome == outcome && plan.AmountAtomic.Cmp(exactAtomic(amount)) == 0
}

func nativePlanQuoteFreshness(
	plan models.EVMSweepNativePlan,
	claim nativePlanClaim,
) error {
	if plan.FeeMode == models.EVMSweepFeeModeNone {
		if plan.FeeQuoteStartedAt != nil {
			return ErrNativePlanConflict
		}
		return nil
	}
	err := validatePlanningQuoteFreshness(
		claim.Freshness, plan.FeeQuoteStartedAt, plan.PlannedAt,
	)
	if err == nil || errors.Is(err, ErrPlanningEvidenceExpired) {
		return err
	}
	return ErrNativePlanConflict
}

func nativePlanMatchesItemState(plan models.EVMSweepNativePlan, item nativePlanItem) bool {
	if plan.Outcome == models.EVMSweepNativePlanOutcomeTransfer {
		return item.Status == models.EVMSweepItemStatusQueued && item.SkipReasonCode == nil
	}
	return item.Status == models.EVMSweepItemStatusSkipped && item.SkipReasonCode != nil &&
		*item.SkipReasonCode == string(plan.Outcome)
}

func sameNativePlanClaim(left, right nativePlanClaim) bool {
	return sameNativeObservationSession(left.Session, right.Session) &&
		left.Item.ItemID == right.Item.ItemID &&
		left.Item.DepositWalletID == right.Item.DepositWalletID &&
		left.Item.WalletID == right.Item.WalletID &&
		left.Item.SourceAddress == right.Item.SourceAddress &&
		left.Item.DerivationPath == right.Item.DerivationPath &&
		left.Item.Decimals == right.Item.Decimals && left.Item.ChainID == right.Item.ChainID &&
		left.Observation.ID == right.Observation.ID &&
		left.Observation.BlockID == right.Observation.BlockID &&
		left.Observation.BlockHash == right.Observation.BlockHash &&
		left.Observation.CheckpointID == right.Observation.CheckpointID &&
		left.Observation.CheckpointVersion == right.Observation.CheckpointVersion &&
		left.Observation.ConfirmedEffectsBalanceAtomic.Cmp(
			right.Observation.ConfirmedEffectsBalanceAtomic,
		) == 0 && left.Observation.NodeBalanceAtomic.Cmp(right.Observation.NodeBalanceAtomic) == 0 &&
		left.MinimumAtomic.Cmp(right.MinimumAtomic) == 0 &&
		left.RetainAtomic.Cmp(right.RetainAtomic) == 0 &&
		left.CeilingAtomic.Cmp(right.CeilingAtomic) == 0
}

func sameNativePlanEvidence(left, right models.EVMSweepNativePlan) bool {
	return left.ID == right.ID && left.EVMSweepItemID == right.EVMSweepItemID &&
		left.BalanceObservationID == right.BalanceObservationID &&
		left.PlanGeneration == right.PlanGeneration &&
		left.BlockchainID == right.BlockchainID && left.ChainAssetID == right.ChainAssetID &&
		left.Outcome == right.Outcome && left.SourceAddress == right.SourceAddress &&
		left.DestinationAddress == right.DestinationAddress &&
		sameOptionalFence(left.EIP155ChainID, right.EIP155ChainID) &&
		left.SweepPolicyDigest == right.SweepPolicyDigest &&
		left.BalanceCeilingAtomic.Cmp(right.BalanceCeilingAtomic) == 0 &&
		left.MinimumSweepAmountAtomic.Cmp(right.MinimumSweepAmountAtomic) == 0 &&
		left.RetainAmountAtomic.Cmp(right.RetainAmountAtomic) == 0 &&
		left.FeePolicy == right.FeePolicy && left.FeeMode == right.FeeMode &&
		left.FeeProvider == right.FeeProvider &&
		left.FeePolicyDigest == right.FeePolicyDigest &&
		left.FeeObservedBlockPosition == right.FeeObservedBlockPosition &&
		left.FeeObservedBlockHash == right.FeeObservedBlockHash &&
		left.FeeObservedBaseFeeAtomic.Cmp(right.FeeObservedBaseFeeAtomic) == 0 &&
		left.GasLimit == right.GasLimit &&
		left.LegacyGasPriceAtomic.Cmp(right.LegacyGasPriceAtomic) == 0 &&
		left.MaxPriorityFeeAtomic.Cmp(right.MaxPriorityFeeAtomic) == 0 &&
		left.MaxFeePerGasAtomic.Cmp(right.MaxFeePerGasAtomic) == 0 &&
		left.MaximumFeeAtomic.Cmp(right.MaximumFeeAtomic) == 0 &&
		left.RollupFeeAtomic.Cmp(right.RollupFeeAtomic) == 0 &&
		left.AmountAtomic.Cmp(right.AmountAtomic) == 0
}

// Only an OP-stack network holds one; a plan from before the fee was held carries zero.
func validRollupFee(rollupFee ledger.ExactAmount, opStack bool) bool {
	value := rollupFee.Coefficient()
	return rollupFee.Exponent() == 0 && value.Sign() >= 0 && value.BitLen() <= 256 &&
		(value.Sign() == 0 || opStack)
}

func nativePlanID(itemID, observationID uuid.UUID) uuid.UUID {
	name := make([]byte, 0, 24)
	name = append(name, observationID[:]...)
	version := make([]byte, 8)
	binary.BigEndian.PutUint64(version, 1)
	name = append(name, version...)
	return uuid.NewSHA1(itemID, name)
}

func addressPointer(address common.Address) *common.Address { return &address }

type referenceNativeLegPlanner[C nativePlanClaimant] struct {
	blockchainID uuid.UUID
	profile      ProtocolProfile
	nodeErr      error
	badRequest   string
	validNetwork func() bool
	prepare      nativePlanPreparer[C]
	validate     func(models.EVMSweepNativePlan, C) bool
	sameClaim    func(quoted, revalidated C) bool
	// The family's pricing in internal/sweeps, at the database's clock.
	price func(ctx context.Context, claim C, now sweeps.Clock) (sweeps.Plan, error)
	build func(C, sweeps.Plan) (models.EVMSweepNativePlan, error)
}

// Order matters: a replay re-checks quote freshness before returning, or an aged quote gets signed.
// Not folded into EVM's PlanNativeLeg, whose replay also re-proves the chain id and code-free accounts.
func planReferenceNativeLeg[C nativePlanClaimant](
	s *Store,
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	chain referenceNativeLegPlanner[C],
) (models.EVMSweepNativePlan, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		observationID == uuid.Nil || !chain.validNetwork() {
		return models.EVMSweepNativePlan{}, false, errors.New(chain.badRequest)
	}

	var claim C
	var existing *models.EVMSweepNativePlan
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		prepared, persisted, err := chain.prepare(tx, itemID, observationID, false)
		if err != nil {
			return err
		}
		claim, existing = prepared, persisted
		return nil
	})
	if err != nil {
		return models.EVMSweepNativePlan{}, false, err
	}
	base := claim.baseNativePlanClaim()
	if base.Session.BlockchainID != chain.blockchainID ||
		base.Item.Namespace != chain.profile.Namespace ||
		base.Item.ChainID != 0 {
		return models.EVMSweepNativePlan{}, false, chain.nodeErr
	}
	if existing != nil {
		if err := nativePlanQuoteFreshness(*existing, base); err != nil {
			return models.EVMSweepNativePlan{}, false, err
		}
		if !chain.validate(*existing, claim) {
			return models.EVMSweepNativePlan{}, false, ErrNativePlanConflict
		}
		return *existing, true, nil
	}

	priced, err := chain.price(ctx, claim, planningClock(ctx, s.db))
	if err != nil {
		return models.EVMSweepNativePlan{}, false, err
	}

	proposed, err := chain.build(claim, priced)
	if err != nil {
		return models.EVMSweepNativePlan{}, false, err
	}

	var plan models.EVMSweepNativePlan
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		revalidated, persisted, err := chain.prepare(tx, itemID, observationID, true)
		if err != nil {
			return err
		}
		revalidatedBase := revalidated.baseNativePlanClaim()
		if persisted != nil {
			if err := nativePlanQuoteFreshness(*persisted, revalidatedBase); err != nil {
				return err
			}
			if !chain.validate(*persisted, revalidated) {
				return ErrNativePlanConflict
			}
			plan, replayed = *persisted, true
			return nil
		}
		if !chain.sameClaim(claim, revalidated) {
			return ErrNativePlanStale
		}
		if priced.Quote != nil {
			if err := validatePendingQuoteFreshness(
				revalidatedBase.Freshness, priced.Quote.StartedAt,
			); err != nil {
				return err
			}
		}
		generation, err := nextNativePlanGeneration(
			tx, itemID, revalidatedBase.Observation,
		)
		if err != nil {
			return err
		}
		proposed.PlanGeneration = generation
		written, wasReplay, err := persistNativePlan(tx, revalidatedBase, proposed)
		if err != nil {
			return err
		}
		plan, replayed = written, wasReplay
		return nil
	})
	return plan, replayed, err
}
