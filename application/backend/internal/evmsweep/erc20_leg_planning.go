package evmsweep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoERC20PlanItem   = errors.New("no eligible EVM ERC-20 sweep item to plan")
	ErrERC20PlanStale    = errors.New("EVM ERC-20 sweep plan became stale")
	ErrERC20PlanConflict = errors.New(
		"EVM ERC-20 sweep plan conflicts with persisted evidence",
	)
	ErrERC20PlanNode = errors.New("EVM ERC-20 sweep planning node identity is invalid")
)

// ERC20PlanningRPC is read-only: no pending nonce, signing, keys, holds, or send.
type ERC20PlanningRPC interface {
	ChainID(context.Context) (*big.Int, error)
	CanonicalHeaderAtHash(context.Context, common.Hash, int64) (int64, *big.Int, error)
	CodeAtCanonicalHash(context.Context, common.Address, common.Hash) ([]byte, error)
	CallAtCanonicalHash(context.Context, ethereum.CallMsg, common.Hash) ([]byte, error)
	EstimateGasAtCanonicalHash(context.Context, ethereum.CallMsg, common.Hash) (uint64, error)
	evmoutbound.TransferFeeQuoteRPC
}

type ERC20PlanningNetwork struct {
	blockchainID uuid.UUID
	chainID      int64
	provider     string
	node         ERC20PlanningRPC
	policy       evmoutbound.NetworkPolicy
	feePolicy    models.WithdrawalFeePolicy
	policyDigest string
}

func NewERC20PlanningNetwork(
	blockchainID uuid.UUID,
	chainID int64,
	provider string,
	node ERC20PlanningRPC,
	policy evmoutbound.NetworkPolicy,
	feePolicy models.WithdrawalFeePolicy,
) (ERC20PlanningNetwork, error) {
	provider = strings.TrimSpace(provider)
	digest, err := evmoutbound.NetworkPolicyDigest(policy, feePolicy)
	if blockchainID == uuid.Nil || chainID <= 0 || node == nil ||
		!validObservationProvider(provider) || err != nil {
		return ERC20PlanningNetwork{}, errors.New("invalid EVM ERC-20 planning network")
	}
	policy.MaximumFeePerGasAtomic = new(big.Int).Set(policy.MaximumFeePerGasAtomic)
	policy.MaximumTotalFeeAtomic = new(big.Int).Set(policy.MaximumTotalFeeAtomic)
	return ERC20PlanningNetwork{
		blockchainID: blockchainID, chainID: chainID, provider: provider, node: node,
		policy: policy, feePolicy: feePolicy, policyDigest: digest,
	}, nil
}

type ERC20PlanningRPCError struct{ cause error }

func (e *ERC20PlanningRPCError) Error() string { return "EVM ERC-20 sweep planning RPC failed" }

func (e *ERC20PlanningRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

type erc20PlanItem struct {
	ItemID               uuid.UUID `gorm:"column:item_id"`
	DepositWalletID      uuid.UUID `gorm:"column:deposit_wallet_id"`
	WalletID             uuid.UUID `gorm:"column:wallet_id"`
	TokenChainAssetID    uuid.UUID `gorm:"column:token_chain_asset_id"`
	NativeChainAssetID   uuid.UUID `gorm:"column:native_chain_asset_id"`
	SourceAddress        string    `gorm:"column:source_address"`
	WalletAddress        string    `gorm:"column:wallet_address"`
	TreasuryAddress      string    `gorm:"column:treasury_address"`
	DerivationPath       string    `gorm:"column:derivation_path"`
	TokenAssetKey        string    `gorm:"column:token_asset_key"`
	TokenContractAddress string    `gorm:"column:token_contract_address"`
	TokenDecimals        int       `gorm:"column:token_decimals"`
	NativeDecimals       int       `gorm:"column:native_decimals"`
	Namespace            string    `gorm:"column:namespace"`
	Reference            string    `gorm:"column:reference"`
	// Derived from Reference in Go; zero off EIP-155.
	ChainID        int64
	Status         models.EVMSweepItemStatus `gorm:"column:status"`
	SkipReasonCode *string                   `gorm:"column:skip_reason_code"`
}

type erc20PlanClaim struct {
	Session       planningSessionRow
	Item          erc20PlanItem
	Observation   models.EVMSweepERC20BalanceObservation
	MinimumAtomic *big.Int
	RetainAtomic  *big.Int
	TokenCeiling  *big.Int
	NativeCeiling *big.Int
	Freshness     planningFreshness
}

type erc20PlanEvidence struct {
	plan models.EVMSweepERC20Plan
	legs []models.EVMSweepERC20PlanLeg
}

// PlanERC20Legs persists a deterministic skip or an exact token transaction
// shape with an optional preceding treasury gas top-up. It cannot move money.
func (s *Store) PlanERC20Legs(
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	network ERC20PlanningNetwork,
) (models.EVMSweepERC20Plan, []models.EVMSweepERC20PlanLeg, bool, error) {
	digest, policyErr := evmoutbound.NetworkPolicyDigest(network.policy, network.feePolicy)
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		observationID == uuid.Nil || network.blockchainID == uuid.Nil ||
		network.chainID <= 0 || network.node == nil ||
		!validObservationProvider(network.provider) || policyErr != nil ||
		network.policyDigest != digest {
		return models.EVMSweepERC20Plan{}, nil, false,
			errors.New("invalid EVM ERC-20 leg planning request")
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
	if claim.Session.BlockchainID != network.blockchainID || claim.Item.ChainID != network.chainID {
		return models.EVMSweepERC20Plan{}, nil, false, ErrERC20PlanNode
	}
	if existing != nil {
		if err := erc20PlanQuoteFreshness(*existing, claim); err != nil {
			return models.EVMSweepERC20Plan{}, nil, false, err
		}
		if !validERC20Plan(*existing, claim, network) {
			return models.EVMSweepERC20Plan{}, nil, false, ErrERC20PlanConflict
		}
		if existing.plan.Outcome == models.EVMSweepERC20PlanOutcomeTransfer {
			observedChainID, err := network.node.ChainID(ctx)
			if err != nil {
				return models.EVMSweepERC20Plan{}, nil, false, &ERC20PlanningRPCError{cause: err}
			}
			if observedChainID == nil || !observedChainID.IsInt64() ||
				observedChainID.Int64() != network.chainID {
				return models.EVMSweepERC20Plan{}, nil, false, ErrERC20PlanNode
			}
			canonicalHash := common.HexToHash(claim.Observation.BlockHash)
			if err := requireCodeFreeSweepAccounts(
				ctx, network.node, canonicalHash,
				common.HexToAddress(existing.plan.SourceAddress),
				common.HexToAddress(existing.plan.TreasuryAddress),
			); err != nil {
				if errors.Is(err, ErrUnsupportedSweepAccount) {
					return models.EVMSweepERC20Plan{}, nil, false, err
				}
				return models.EVMSweepERC20Plan{}, nil, false, &ERC20PlanningRPCError{cause: err}
			}
			transferData, err := erc20TransferCalldata(
				common.HexToAddress(existing.plan.TreasuryAddress),
				existing.plan.TokenAmountAtomic.Coefficient(),
			)
			if err != nil {
				return models.EVMSweepERC20Plan{}, nil, false, err
			}
			callOutput, err := network.node.CallAtCanonicalHash(ctx, ethereum.CallMsg{
				From:  common.HexToAddress(existing.plan.SourceAddress),
				To:    addressPointer(common.HexToAddress(existing.plan.TokenContractAddress)),
				Value: new(big.Int), Data: transferData,
			}, canonicalHash)
			if err != nil {
				return models.EVMSweepERC20Plan{}, nil, false, &ERC20PlanningRPCError{cause: err}
			}
			if err := requireCanonicalERC20True(callOutput); err != nil {
				return models.EVMSweepERC20Plan{}, nil, false, err
			}
		}
		var revalidated erc20PlanEvidence
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			current, persisted, err := s.prepareERC20Plan(tx, itemID, observationID, true)
			if err != nil {
				return err
			}
			if !sameERC20PlanClaim(current, claim) {
				return ErrERC20PlanStale
			}
			if persisted == nil || !sameERC20PlanEvidence(*persisted, *existing) ||
				!samePlanningEvidenceTimes(
					persisted.plan.FeeQuoteStartedAt, existing.plan.FeeQuoteStartedAt,
					persisted.plan.PlannedAt, existing.plan.PlannedAt,
				) {
				return ErrERC20PlanConflict
			}
			if err := erc20PlanQuoteFreshness(*persisted, current); err != nil {
				return err
			}
			if !validERC20Plan(*persisted, current, network) {
				return ErrERC20PlanConflict
			}
			revalidated = *persisted
			return nil
		})
		if err != nil {
			return models.EVMSweepERC20Plan{}, nil, false, err
		}
		return revalidated.plan, cloneERC20PlanLegs(revalidated.legs), true, nil
	}

	proposed, err := buildERC20PlanWithoutFees(claim)
	if err != nil {
		return models.EVMSweepERC20Plan{}, nil, false, err
	}
	if proposed.plan.Outcome == models.EVMSweepERC20PlanOutcomeTransfer {
		proposed, err = priceERC20Plan(
			ctx, s.db.WithContext(ctx), claim, proposed, network,
		)
		if err != nil {
			return models.EVMSweepERC20Plan{}, nil, false, err
		}
	}

	var planned erc20PlanEvidence
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		current, persisted, err := s.prepareERC20Plan(tx, itemID, observationID, true)
		if err != nil {
			return err
		}
		if !sameERC20PlanClaim(current, claim) {
			return ErrERC20PlanStale
		}
		if proposed.plan.FeeQuoteStartedAt != nil {
			if err := validatePendingQuoteFreshness(
				current.Freshness, *proposed.plan.FeeQuoteStartedAt,
			); err != nil {
				return err
			}
		}
		if persisted != nil {
			if err := erc20PlanQuoteFreshness(*persisted, current); err != nil {
				return err
			}
			proposed.plan.PlanGeneration = persisted.plan.PlanGeneration
			if !validERC20Plan(*persisted, current, network) ||
				!sameERC20PlanEvidence(*persisted, proposed) {
				return ErrERC20PlanConflict
			}
			planned, replayed = *persisted, true
			return nil
		}
		generation, err := nextERC20PlanGeneration(
			tx, current.Item.ItemID, current.Observation,
		)
		if err != nil {
			return err
		}
		proposed.plan.PlanGeneration = generation
		stored, wasReplay, err := persistERC20Plan(tx, current, proposed)
		if err != nil {
			return err
		}
		current.Freshness.databaseNow, err = loadPlanningDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := validatePlanningObservationFreshness(
			current.Freshness, current.Observation.ObservedAt,
			current.Observation.BlockPosition,
		); err != nil {
			if errors.Is(err, ErrPlanningEvidenceExpired) {
				return err
			}
			return ErrERC20PlanStale
		}
		if err := erc20PlanQuoteFreshness(stored, current); err != nil {
			return err
		}
		if !validERC20Plan(stored, current, network) {
			return ErrERC20PlanConflict
		}
		planned, replayed = stored, wasReplay
		return nil
	})
	if err != nil {
		return models.EVMSweepERC20Plan{}, nil, false, err
	}
	return planned.plan, cloneERC20PlanLegs(planned.legs), replayed, nil
}

func (s *Store) prepareERC20Plan(
	tx *gorm.DB,
	itemID uuid.UUID,
	observationID uuid.UUID,
	update bool,
) (erc20PlanClaim, *erc20PlanEvidence, error) {
	if err := tx.Exec(`LOCK TABLE evm_sweep_sessions IN ROW SHARE MODE`).Error; err != nil {
		return erc20PlanClaim{}, nil, fmt.Errorf("lock EVM ERC-20 planning sessions: %w", err)
	}
	var locator struct {
		SessionID uuid.UUID `gorm:"column:session_id"`
	}
	result := tx.Raw(`SELECT session_id FROM evm_sweep_items WHERE id = ?`, itemID).Scan(&locator)
	if result.Error != nil {
		return erc20PlanClaim{}, nil, fmt.Errorf("locate EVM ERC-20 planning session: %w", result.Error)
	}
	if result.RowsAffected != 1 || locator.SessionID == uuid.Nil {
		return erc20PlanClaim{}, nil, ErrNoERC20PlanItem
	}

	session, err := lockNativeObservationSession(tx, locator.SessionID, update)
	if err != nil {
		if errors.Is(err, ErrNoNativeObservationItem) {
			return erc20PlanClaim{}, nil, ErrNoERC20PlanItem
		}
		return erc20PlanClaim{}, nil, err
	}
	authority, profile, err := lockPlanningAuthority(tx, session)
	if err != nil {
		return erc20PlanClaim{}, nil, err
	}
	policy, digest, err := s.policies.resolve(
		profile.Namespace, authority.Reference,
		authority.AssetKey, authority.Standard, authority.Decimals,
	)
	if err != nil {
		return erc20PlanClaim{}, nil, err
	}
	// The token standard must be this family's, not a constant: ERC-20 on Tron
	// would encode a call the chain cannot execute.
	if digest != session.SweepPolicyDigest ||
		authority.Standard != tokenStandardFor(profile) || authority.Decimals == nil {
		return erc20PlanClaim{}, nil, ErrPolicyUnavailable
	}
	reference, referenceBlock, err := lockNativeObservationReference(tx, session)
	if err != nil {
		return erc20PlanClaim{}, nil, err
	}
	item, err := lockERC20PlanItem(tx, session, itemID, update)
	if err != nil {
		return erc20PlanClaim{}, nil, err
	}
	// The fence the authority implies must be the one the observation recorded;
	// off EIP-155 both are zero, paired by assert_sweep_chain_identity_pairing.
	authorityChainID, err := profile.chainIDFrom(authority.Reference)
	if err != nil {
		return erc20PlanClaim{}, nil, err
	}
	if authorityChainID != item.ChainID || authority.AssetKey != item.TokenAssetKey ||
		*authority.Decimals != item.TokenDecimals {
		return erc20PlanClaim{}, nil, ErrPolicyUnavailable
	}
	observation, err := lockERC20PlanObservation(
		tx, session, item, observationID, reference, referenceBlock,
	)
	if err != nil {
		return erc20PlanClaim{}, nil, err
	}
	existing, err := lockExistingERC20Plan(tx, itemID, observationID, update)
	if err != nil {
		return erc20PlanClaim{}, nil, err
	}
	if existing == nil {
		if item.Status != models.EVMSweepItemStatusQueued || item.SkipReasonCode != nil {
			return erc20PlanClaim{}, nil, ErrNoERC20PlanItem
		}
	} else {
		if !erc20PlanMatchesItemState(existing.plan, item) {
			return erc20PlanClaim{}, nil, ErrERC20PlanConflict
		}
		latest, err := lockLatestERC20PlanObservation(tx, itemID)
		if err != nil {
			return erc20PlanClaim{}, nil, err
		}
		if latest.PlanGeneration != existing.plan.PlanGeneration ||
			latest.ObservationID != existing.plan.ERC20BalanceObservationID {
			return erc20PlanClaim{}, nil, ErrERC20PlanStale
		}
	}

	minimum, err := policyAmountAtomic(policy.MinimumSweepAmount, item.TokenDecimals)
	if err != nil || minimum.Sign() <= 0 {
		return erc20PlanClaim{}, nil, ErrPolicyUnavailable
	}
	retain, err := policyAmountAtomic(policy.RetainAmount, item.TokenDecimals)
	if err != nil || retain.Sign() < 0 {
		return erc20PlanClaim{}, nil, ErrPolicyUnavailable
	}
	tokenCeiling := lowerAtomic(
		observation.ConfirmedEffectsTokenBalanceAtomic.Coefficient(),
		observation.NodeTokenBalanceAtomic.Coefficient(),
	)
	nativeCeiling := lowerAtomic(
		observation.ConfirmedEffectsNativeBalanceAtomic.Coefficient(),
		observation.NodeNativeBalanceAtomic.Coefficient(),
	)
	databaseNow, err := loadPlanningDatabaseTime(tx)
	if err != nil {
		return erc20PlanClaim{}, nil, err
	}
	freshness := planningFreshness{
		databaseNow: databaseNow, referencePosition: referenceBlock.Position, policy: policy,
	}
	if err := validatePlanningObservationFreshness(
		freshness, observation.ObservedAt, observation.BlockPosition,
	); err != nil {
		if errors.Is(err, ErrPlanningEvidenceExpired) {
			return erc20PlanClaim{}, nil, err
		}
		return erc20PlanClaim{}, nil, ErrERC20PlanStale
	}
	return erc20PlanClaim{
		Session: session, Item: item, Observation: observation,
		MinimumAtomic: minimum, RetainAtomic: retain,
		TokenCeiling: tokenCeiling, NativeCeiling: nativeCeiling,
		Freshness: freshness,
	}, existing, nil
}

func lockERC20PlanItem(
	tx *gorm.DB,
	session planningSessionRow,
	itemID uuid.UUID,
	update bool,
) (erc20PlanItem, error) {
	lock := "FOR SHARE"
	if update {
		lock = "FOR UPDATE OF item FOR SHARE OF deposit, wallet, metadata, token_asset, native_asset, runtime"
	}
	profile, _, err := readNetworkProfile(tx, session.BlockchainID)
	if err != nil {
		return erc20PlanItem{}, err
	}
	var item erc20PlanItem
	result := tx.Raw(`
		SELECT item.id AS item_id, item.deposit_wallet_id, deposit.wallet_id,
		       token_asset.id AS token_chain_asset_id,
		       native_asset.id AS native_chain_asset_id,
		       `+profile.custodyAddressColumns()+`,
		       item.derivation_path, token_asset.asset_key AS token_asset_key,
		       token_asset.identity->>'contract_address' AS token_contract_address,
		       token_asset.decimals AS token_decimals,
		       native_asset.decimals AS native_decimals,
		       runtime.namespace, runtime.reference,
		       item.status, item.skip_reason_code
		  FROM evm_sweep_items AS item
		  JOIN deposit_wallets AS deposit
		    ON deposit.id = item.deposit_wallet_id
		   AND deposit.project_id = item.project_id
		   AND deposit.blockchain_id = item.blockchain_id
		  JOIN wallets AS wallet ON wallet.id = deposit.wallet_id
		  JOIN wallet_meta AS metadata
		    ON metadata.id = wallet.meta_id AND metadata.blockchain_id = deposit.blockchain_id
		  JOIN chain_assets AS token_asset
		    ON token_asset.id = item.chain_asset_id
		   AND token_asset.blockchain_id = item.blockchain_id
		  JOIN blockchains AS blockchain ON blockchain.id = item.blockchain_id
		  JOIN chains AS chain ON chain.id = blockchain.chain_id
		  JOIN chain_assets AS native_asset
		    ON native_asset.blockchain_id = blockchain.id
		   AND native_asset.coin_id = chain.native_coin_id
		   AND native_asset.standard = 'native'
		  JOIN chain_runtime_identities AS runtime
		    ON runtime.blockchain_id = item.blockchain_id
		 WHERE item.id = ? AND item.session_id = ? AND item.project_id = ?
		   AND item.blockchain_id = ? AND item.chain_asset_id = ?
		   AND item.status IN ('queued','skipped')
		   AND deposit.status = 'active' AND deposit.history_sync_status = 'completed'
		   AND deposit.history_sync_completed_at IS NOT NULL
		   AND token_asset.standard = ?
		   AND token_asset.amount_model = 'atomic_integer'
		   AND token_asset.decimals BETWEEN 0 AND 255
		   AND token_asset.identity->>'contract_address' IS NOT NULL
		   AND native_asset.amount_model = 'atomic_integer'
		   AND native_asset.decimals BETWEEN 0 AND 255
		 `+lock, itemID, session.SessionID, session.ProjectID,
		session.BlockchainID, session.ChainAssetID,
		tokenStandardFor(profile)).Scan(&item)
	if result.Error != nil {
		return erc20PlanItem{}, fmt.Errorf("lock ERC-20 sweep planning item: %w", result.Error)
	}
	// Derived in Go: `reference::bigint` raises 22P02 on a non-numeric
	// reference and aborts the transaction. Zero off EIP-155.
	item.ChainID, err = profile.chainIDFrom(item.Reference)
	if err != nil {
		return erc20PlanItem{}, err
	}
	// Both addresses and the asset key are checked against the item's own family.
	if result.RowsAffected != 1 || item.ItemID == uuid.Nil || item.WalletID == uuid.Nil ||
		item.TokenChainAssetID == uuid.Nil || item.NativeChainAssetID == uuid.Nil ||
		item.TokenChainAssetID == item.NativeChainAssetID ||
		!validReplayFenceForProfile(profile, item.ChainID) ||
		!profile.canonicalStoredAddress(item.SourceAddress) ||
		!profile.canonicalStoredAddress(item.TokenContractAddress) ||
		item.TokenAssetKey != profile.tokenAssetKey(item.TokenContractAddress) {
		return erc20PlanItem{}, ErrNoERC20PlanItem
	}
	if err := validatePlanningCandidate(profile, session, planningCandidate{
		DepositWalletID: item.DepositWalletID, SourceAddress: item.SourceAddress,
		WalletAddress: item.WalletAddress, TreasuryAddress: item.TreasuryAddress,
		DerivationPath: item.DerivationPath,
	}); err != nil {
		return erc20PlanItem{}, err
	}
	return item, nil
}

func lockERC20PlanObservation(
	tx *gorm.DB,
	session planningSessionRow,
	item erc20PlanItem,
	observationID uuid.UUID,
	reference nativeObservationReference,
	referenceBlock nativeObservationBlock,
) (models.EVMSweepERC20BalanceObservation, error) {
	var observation models.EVMSweepERC20BalanceObservation
	result := tx.Raw(`
		SELECT *
		  FROM evm_sweep_erc20_balance_observations
		 WHERE id = ? AND evm_sweep_item_id = ? AND blockchain_id = ?
		 FOR SHARE
	`, observationID, item.ItemID, session.BlockchainID).Scan(&observation)
	if result.Error != nil {
		return models.EVMSweepERC20BalanceObservation{},
			fmt.Errorf("lock EVM ERC-20 planning observation: %w", result.Error)
	}
	zero := exactAtomic(new(big.Int))
	if result.RowsAffected != 1 || observation.ID == uuid.Nil ||
		observation.TokenChainAssetID != item.TokenChainAssetID ||
		observation.NativeChainAssetID != item.NativeChainAssetID ||
		observation.CheckpointID != reference.CheckpointID ||
		observation.CheckpointVersion <= 0 ||
		observation.CheckpointVersion > reference.CheckpointVersion ||
		observation.ConfirmationPolicyID != reference.ConfirmationPolicyID ||
		observation.ConfirmationPolicyVersion != reference.ConfirmationVersion ||
		observation.BlockPosition > referenceBlock.Position ||
		observation.SourceAddress != item.SourceAddress ||
		observation.TokenContractAddress != item.TokenContractAddress ||
		!sameReplayFence(observation.EIP155ChainID, item.ChainID) ||
		observation.ConfirmedEffectsTokenBalanceAtomic.Exponent() != 0 ||
		observation.NodeTokenBalanceAtomic.Exponent() != 0 ||
		observation.ConfirmedEffectsNativeBalanceAtomic.Exponent() != 0 ||
		observation.NodeNativeBalanceAtomic.Exponent() != 0 ||
		observation.ConfirmedEffectsTokenBalanceAtomic.Cmp(zero) < 0 ||
		observation.NodeTokenBalanceAtomic.Cmp(zero) < 0 ||
		observation.ConfirmedEffectsNativeBalanceAtomic.Cmp(zero) < 0 ||
		observation.NodeNativeBalanceAtomic.Cmp(zero) < 0 ||
		!validObservationProvider(observation.Provider) || observation.ObservedAt.IsZero() {
		return models.EVMSweepERC20BalanceObservation{}, ErrERC20PlanStale
	}
	for _, amount := range []*big.Int{
		observation.ConfirmedEffectsTokenBalanceAtomic.Coefficient(),
		observation.NodeTokenBalanceAtomic.Coefficient(),
		observation.ConfirmedEffectsNativeBalanceAtomic.Coefficient(),
		observation.NodeNativeBalanceAtomic.Coefficient(),
	} {
		if amount.Sign() < 0 || amount.BitLen() > 256 {
			return models.EVMSweepERC20BalanceObservation{}, ErrERC20PlanStale
		}
	}
	block, err := lockNativeObservationBlock(
		tx, session.BlockchainID, observation.BlockPosition,
		common.HexToHash(observation.BlockHash),
	)
	if err != nil || block.ID != observation.BlockID ||
		block.BlockHash != strings.ToLower(observation.BlockHash) {
		if err != nil && !errors.Is(err, ErrCheckpointUnavailable) {
			return models.EVMSweepERC20BalanceObservation{}, err
		}
		return models.EVMSweepERC20BalanceObservation{}, ErrERC20PlanStale
	}
	confirmedToken, err := loadConfirmedSweepAtomic(
		tx, session.BlockchainID, item.TokenChainAssetID, item.WalletID,
		item.SourceAddress, observation.BlockPosition, item.TokenDecimals, false,
	)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, err
	}
	confirmedNative, err := loadConfirmedSweepAtomic(
		tx, session.BlockchainID, item.NativeChainAssetID, item.WalletID,
		item.SourceAddress, observation.BlockPosition, item.NativeDecimals, true,
	)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, err
	}
	if confirmedToken.Cmp(observation.ConfirmedEffectsTokenBalanceAtomic.Coefficient()) != 0 ||
		confirmedNative.Cmp(observation.ConfirmedEffectsNativeBalanceAtomic.Coefficient()) != 0 {
		return models.EVMSweepERC20BalanceObservation{}, ErrERC20PlanStale
	}
	return observation, nil
}

func lockExistingERC20Plan(
	tx *gorm.DB,
	itemID uuid.UUID,
	observationID uuid.UUID,
	update bool,
) (*erc20PlanEvidence, error) {
	lock := "FOR SHARE"
	if update {
		lock = "FOR UPDATE"
	}
	var plan models.EVMSweepERC20Plan
	result := tx.Raw(`
		SELECT * FROM evm_sweep_erc20_plans
		 WHERE evm_sweep_item_id = ? AND erc20_balance_observation_id = ? `+lock,
		itemID, observationID).Scan(&plan)
	if result.Error != nil {
		return nil, fmt.Errorf("load existing EVM ERC-20 plan: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	if result.RowsAffected != 1 || plan.ID == uuid.Nil {
		return nil, ErrERC20PlanConflict
	}
	legLock := "FOR SHARE"
	if update {
		legLock = "FOR UPDATE"
	}
	var legs []models.EVMSweepERC20PlanLeg
	result = tx.Raw(`
		SELECT * FROM evm_sweep_erc20_plan_legs
		 WHERE erc20_plan_id = ? ORDER BY ordinal `+legLock, plan.ID).Scan(&legs)
	if result.Error != nil {
		return nil, fmt.Errorf("load existing EVM ERC-20 plan legs: %w", result.Error)
	}
	if result.RowsAffected != int64(len(legs)) || len(legs) > 2 {
		return nil, ErrERC20PlanConflict
	}
	return &erc20PlanEvidence{plan: plan, legs: legs}, nil
}

func nextERC20PlanGeneration(
	tx *gorm.DB,
	itemID uuid.UUID,
	observation models.EVMSweepERC20BalanceObservation,
) (int64, error) {
	latest, err := lockLatestERC20PlanObservation(tx, itemID)
	if err != nil {
		return 0, err
	}
	generation, ok := nextPlanGenerationForObservation(
		latest, observation.ID, observation.BlockID,
		observation.BlockPosition, observation.CheckpointVersion,
	)
	if !ok {
		return 0, ErrERC20PlanStale
	}
	return generation, nil
}

func lockLatestERC20PlanObservation(
	tx *gorm.DB,
	itemID uuid.UUID,
) (latestPlanObservation, error) {
	var latest latestPlanObservation
	result := tx.Raw(`
		SELECT plan.plan_generation, observation.id AS observation_id,
		       observation.block_id, observation.block_position,
		       observation.checkpoint_version
		  FROM evm_sweep_erc20_plans AS plan
		  JOIN evm_sweep_erc20_balance_observations AS observation
		    ON observation.id = plan.erc20_balance_observation_id
		 WHERE plan.evm_sweep_item_id = ?
		 ORDER BY plan.plan_generation DESC
		 LIMIT 1
		 FOR SHARE OF plan, observation
	`, itemID).Scan(&latest)
	if result.Error != nil {
		return latestPlanObservation{},
			fmt.Errorf("read latest EVM ERC-20 plan observation: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return latestPlanObservation{}, nil
	} else if result.RowsAffected != 1 {
		return latestPlanObservation{}, ErrERC20PlanConflict
	}
	return latest, nil
}

func buildERC20PlanWithoutFees(claim erc20PlanClaim) (erc20PlanEvidence, error) {
	outcome, amount := calculateERC20Plan(
		claim.TokenCeiling, claim.MinimumAtomic, claim.RetainAtomic,
	)
	plan := models.EVMSweepERC20Plan{
		ID:                         erc20PlanID(claim.Item.ItemID, claim.Observation.ID),
		EVMSweepItemID:             claim.Item.ItemID,
		ERC20BalanceObservationID:  claim.Observation.ID,
		BlockchainID:               claim.Session.BlockchainID,
		TokenChainAssetID:          claim.Item.TokenChainAssetID,
		NativeChainAssetID:         claim.Item.NativeChainAssetID,
		TokenContractAddress:       claim.Item.TokenContractAddress,
		SourceAddress:              claim.Item.SourceAddress,
		TreasuryAddress:            claim.Session.TreasuryAddress,
		EIP155ChainID:              storedReplayFence(claim.Item.ChainID),
		SweepPolicyDigest:          claim.Session.SweepPolicyDigest,
		TokenBalanceCeilingAtomic:  exactAtomic(claim.TokenCeiling),
		NativeBalanceCeilingAtomic: exactAtomic(claim.NativeCeiling),
		MinimumSweepAmountAtomic:   exactAtomic(claim.MinimumAtomic),
		RetainAmountAtomic:         exactAtomic(claim.RetainAtomic),
		TokenAmountAtomic:          exactAtomic(amount),
		FeePolicy:                  "none", FeePolicyDigest: "", Outcome: outcome,
		AggregateMaximumFeeAtomic: exactAtomic(new(big.Int)),
	}
	return erc20PlanEvidence{plan: plan}, nil
}

func priceERC20Plan(
	ctx context.Context,
	db *gorm.DB,
	claim erc20PlanClaim,
	proposed erc20PlanEvidence,
	network ERC20PlanningNetwork,
) (erc20PlanEvidence, error) {
	chainID, err := network.node.ChainID(ctx)
	if err != nil {
		return erc20PlanEvidence{}, &ERC20PlanningRPCError{cause: err}
	}
	if chainID == nil || !chainID.IsInt64() || chainID.Int64() != network.chainID {
		return erc20PlanEvidence{}, ErrERC20PlanNode
	}
	blockHash := strings.ToLower(claim.Observation.BlockHash)
	position, baseFee, err := network.node.CanonicalHeaderAtHash(
		ctx, common.HexToHash(blockHash), claim.Observation.BlockPosition,
	)
	if err != nil {
		return erc20PlanEvidence{}, &ERC20PlanningRPCError{cause: err}
	}
	if position != claim.Observation.BlockPosition || position < 0 ||
		(baseFee != nil && (baseFee.Sign() < 0 || baseFee.BitLen() > 256)) {
		return erc20PlanEvidence{}, ErrERC20PlanNode
	}
	canonicalHash := common.HexToHash(blockHash)
	if err := requireCodeFreeSweepAccounts(
		ctx, network.node, canonicalHash,
		common.HexToAddress(claim.Item.SourceAddress),
		common.HexToAddress(proposed.plan.TreasuryAddress),
	); err != nil {
		if errors.Is(err, ErrUnsupportedSweepAccount) {
			return erc20PlanEvidence{}, err
		}
		return erc20PlanEvidence{}, &ERC20PlanningRPCError{cause: err}
	}
	header := &types.Header{Number: big.NewInt(position)}
	if baseFee != nil {
		header.BaseFee = new(big.Int).Set(baseFee)
	}
	tokenData, err := erc20TransferCalldata(
		common.HexToAddress(proposed.plan.TreasuryAddress),
		proposed.plan.TokenAmountAtomic.Coefficient(),
	)
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	tokenCall := ethereum.CallMsg{
		From:  common.HexToAddress(claim.Item.SourceAddress),
		To:    addressPointer(common.HexToAddress(claim.Item.TokenContractAddress)),
		Value: new(big.Int), Data: tokenData,
	}
	callOutput, err := network.node.CallAtCanonicalHash(ctx, tokenCall, canonicalHash)
	if err != nil {
		return erc20PlanEvidence{}, &ERC20PlanningRPCError{cause: err}
	}
	if err := requireCanonicalERC20True(callOutput); err != nil {
		return erc20PlanEvidence{}, err
	}
	tokenGas, err := network.node.EstimateGasAtCanonicalHash(
		ctx, tokenCall, canonicalHash,
	)
	if err != nil {
		return erc20PlanEvidence{}, &ERC20PlanningRPCError{cause: err}
	}
	quoteStartedAt, err := loadPlanningDatabaseTime(db)
	if err != nil {
		return erc20PlanEvidence{}, err
	}
	quote, err := evmoutbound.ObserveTransferFeeQuote(ctx, network.node, header)
	if err != nil {
		return erc20PlanEvidence{}, &ERC20PlanningRPCError{cause: err}
	}
	tokenFee, err := evmoutbound.PriceTransferFeeFromQuote(
		network.policy, network.feePolicy, tokenGas, header, quote,
	)
	if err != nil {
		return erc20PlanEvidence{}, &ERC20PlanningRPCError{cause: err}
	}
	if tokenFee.GasLimit > maxDatabaseGasLimit {
		return erc20PlanEvidence{}, ErrERC20PlanNode
	}

	proposed.plan.FeePolicy = string(network.feePolicy)
	proposed.plan.FeePolicyDigest = network.policyDigest
	proposed.plan.FeeQuoteStartedAt = &quoteStartedAt
	shortfall := new(big.Int).Sub(
		new(big.Int).Set(tokenFee.MaximumFeeAtomic), claim.NativeCeiling,
	)
	if shortfall.Sign() < 0 {
		shortfall.SetInt64(0)
	}
	tokenOrdinal := int16(0)
	var dependency *uuid.UUID
	aggregate := new(big.Int).Set(tokenFee.MaximumFeeAtomic)
	if shortfall.Sign() > 0 {
		topUpCall := ethereum.CallMsg{
			From:  common.HexToAddress(proposed.plan.TreasuryAddress),
			To:    addressPointer(common.HexToAddress(claim.Item.SourceAddress)),
			Value: new(big.Int).Set(shortfall),
		}
		topUpGas, estimateErr := network.node.EstimateGasAtCanonicalHash(
			ctx, topUpCall, canonicalHash,
		)
		if estimateErr != nil {
			return erc20PlanEvidence{}, &ERC20PlanningRPCError{cause: estimateErr}
		}
		topUpFee, priceErr := evmoutbound.PriceTransferFeeFromQuote(
			network.policy, network.feePolicy, topUpGas, header, quote,
		)
		if priceErr != nil {
			return erc20PlanEvidence{}, &ERC20PlanningRPCError{cause: priceErr}
		}
		if topUpFee.GasLimit > maxDatabaseGasLimit {
			return erc20PlanEvidence{}, ErrERC20PlanNode
		}
		topUp := buildERC20PlanLeg(
			proposed.plan.ID, proposed.plan.BlockchainID, 0,
			models.EVMSweepERC20PlanLegKindGasTopUp, nil,
			proposed.plan.TreasuryAddress, claim.Item.SourceAddress,
			shortfall, nil, blockHash, baseFee, network.provider, topUpFee,
		)
		proposed.legs = append(proposed.legs, topUp)
		dependency = &proposed.legs[0].ID
		tokenOrdinal = 1
		aggregate.Add(aggregate, topUpFee.MaximumFeeAtomic)
	}
	if aggregate.Sign() <= 0 || aggregate.BitLen() > 256 {
		return erc20PlanEvidence{}, ErrERC20PlanNode
	}
	proposed.legs = append(proposed.legs, buildERC20PlanLeg(
		proposed.plan.ID, proposed.plan.BlockchainID, tokenOrdinal,
		models.EVMSweepERC20PlanLegKindTokenTransfer, dependency,
		claim.Item.SourceAddress, claim.Item.TokenContractAddress,
		new(big.Int), tokenData, blockHash, baseFee, network.provider, tokenFee,
	))
	proposed.plan.AggregateMaximumFeeAtomic = exactAtomic(aggregate)
	return proposed, nil
}

func buildERC20PlanLeg(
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
	baseFee *big.Int,
	provider string,
	fee evmoutbound.TransferFeeEstimate,
) models.EVMSweepERC20PlanLeg {
	observedBaseFee := new(big.Int)
	if baseFee != nil {
		observedBaseFee.Set(baseFee)
	}
	if calldata == nil {
		calldata = []byte{}
	}
	leg := models.EVMSweepERC20PlanLeg{
		ID: erc20PlanLegID(planID, kind), ERC20PlanID: planID,
		BlockchainID: blockchainID, Ordinal: ordinal, Kind: kind,
		DependsOnLegID: dependency, FromAddress: from, ToAddress: to,
		ValueAtomic: exactAtomic(value), Calldata: bytes.Clone(calldata),
		CalldataDigest:           calldataDigest(calldata),
		FeeObservedBlockPosition: fee.ObservedBlockPosition,
		FeeObservedBlockHash:     blockHash,
		FeeObservedBaseFeeAtomic: exactAtomic(observedBaseFee),
		FeeProvider:              provider, GasLimit: int64(fee.GasLimit),
		LegacyGasPriceAtomic: exactAtomic(new(big.Int)),
		MaxPriorityFeeAtomic: exactAtomic(new(big.Int)),
		MaxFeePerGasAtomic:   exactAtomic(new(big.Int)),
		MaximumFeeAtomic:     exactAtomic(fee.MaximumFeeAtomic),
	}
	if fee.LegacyGasPrice != nil {
		leg.FeeMode = models.EVMSweepFeeModeLegacy
		leg.LegacyGasPriceAtomic = exactAtomic(fee.LegacyGasPrice)
	} else {
		leg.FeeMode = models.EVMSweepFeeModeEIP1559
		leg.MaxPriorityFeeAtomic = exactAtomic(fee.MaxPriorityFeePerGas)
		leg.MaxFeePerGasAtomic = exactAtomic(fee.MaxFeePerGas)
	}
	return leg
}

func persistERC20Plan(
	tx *gorm.DB,
	claim erc20PlanClaim,
	proposed erc20PlanEvidence,
) (erc20PlanEvidence, bool, error) {
	insert := tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO evm_sweep_erc20_plans (
			id, evm_sweep_item_id, erc20_balance_observation_id, blockchain_id,
			plan_generation,
			token_chain_asset_id, native_chain_asset_id, token_contract_address,
			source_address, treasury_address, eip155_chain_id, sweep_policy_digest,
			token_balance_ceiling_atomic, native_balance_ceiling_atomic,
			minimum_sweep_amount_atomic, retain_amount_atomic, token_amount_atomic,
			fee_policy, fee_policy_digest, outcome, aggregate_maximum_fee_atomic,
			fee_quote_started_at, planned_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, db_time.now
		  FROM db_time
		ON CONFLICT DO NOTHING
	`, proposed.plan.ID, proposed.plan.EVMSweepItemID,
		proposed.plan.ERC20BalanceObservationID, proposed.plan.BlockchainID,
		proposed.plan.PlanGeneration,
		proposed.plan.TokenChainAssetID, proposed.plan.NativeChainAssetID,
		proposed.plan.TokenContractAddress, proposed.plan.SourceAddress,
		proposed.plan.TreasuryAddress, proposed.plan.EIP155ChainID,
		proposed.plan.SweepPolicyDigest, proposed.plan.TokenBalanceCeilingAtomic.String(),
		proposed.plan.NativeBalanceCeilingAtomic.String(),
		proposed.plan.MinimumSweepAmountAtomic.String(), proposed.plan.RetainAmountAtomic.String(),
		proposed.plan.TokenAmountAtomic.String(), proposed.plan.FeePolicy,
		proposed.plan.FeePolicyDigest, proposed.plan.Outcome,
		proposed.plan.AggregateMaximumFeeAtomic.String(), proposed.plan.FeeQuoteStartedAt)
	if insert.Error != nil {
		return erc20PlanEvidence{}, false, fmt.Errorf("persist EVM ERC-20 plan: %w", insert.Error)
	}
	if insert.RowsAffected == 1 {
		for _, leg := range proposed.legs {
			result := tx.Exec(`
				INSERT INTO evm_sweep_erc20_plan_legs (
					id, erc20_plan_id, blockchain_id, ordinal, kind, depends_on_leg_id,
					from_address, to_address, value_atomic, calldata, calldata_digest,
					fee_observed_block_position, fee_observed_block_hash,
					fee_observed_base_fee_atomic, fee_provider, fee_mode, gas_limit,
					legacy_gas_price_atomic, max_priority_fee_atomic,
					max_fee_per_gas_atomic, maximum_fee_atomic
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, leg.ID, leg.ERC20PlanID, leg.BlockchainID, leg.Ordinal, leg.Kind,
				leg.DependsOnLegID, leg.FromAddress, leg.ToAddress, leg.ValueAtomic.String(),
				leg.Calldata, leg.CalldataDigest, leg.FeeObservedBlockPosition,
				leg.FeeObservedBlockHash, leg.FeeObservedBaseFeeAtomic.String(),
				leg.FeeProvider, leg.FeeMode, leg.GasLimit, leg.LegacyGasPriceAtomic.String(),
				leg.MaxPriorityFeeAtomic.String(), leg.MaxFeePerGasAtomic.String(),
				leg.MaximumFeeAtomic.String())
			if err := requireOneRow(
				result, "persist EVM ERC-20 plan leg", ErrERC20PlanConflict,
			); err != nil {
				return erc20PlanEvidence{}, false, err
			}
		}
		if proposed.plan.Outcome != models.EVMSweepERC20PlanOutcomeTransfer {
			result := tx.Exec(`
				UPDATE evm_sweep_items
				   SET status = 'skipped', skip_reason_code = ?, updated_at = clock_timestamp()
				 WHERE id = ? AND session_id = ? AND status = 'queued' AND skip_reason_code IS NULL
			`, proposed.plan.Outcome, proposed.plan.EVMSweepItemID, claim.Session.SessionID)
			if err := requireOneRow(
				result, "skip EVM ERC-20 sweep item", ErrERC20PlanStale,
			); err != nil {
				return erc20PlanEvidence{}, false, err
			}
		}
	}

	persisted, err := lockExistingERC20Plan(
		tx, proposed.plan.EVMSweepItemID, proposed.plan.ERC20BalanceObservationID, false,
	)
	if err != nil {
		return erc20PlanEvidence{}, false, err
	}
	if persisted == nil || persisted.plan.PlannedAt.IsZero() ||
		!sameERC20PlanEvidence(*persisted, proposed) {
		return erc20PlanEvidence{}, false, ErrERC20PlanConflict
	}
	return *persisted, insert.RowsAffected == 0, nil
}

// referenceTokenLegPlanner is what one account-model chain contributes to
// planReferenceTokenLegs below.
type referenceTokenLegPlanner struct {
	blockchainID uuid.UUID
	// profile pins the family the claimed item must belong to.
	profile ProtocolProfile
	// nodeErr answers a claim that belongs to another network or family.
	nodeErr error
	// badRequest is the programming-error message for a malformed call.
	badRequest   string
	validNetwork func() bool
	// price fills in the fee legs of a transfer plan; it is the only step
	// that talks to a node, and it is skipped entirely for a plan that will
	// not transfer.
	price func(
		ctx context.Context, claim erc20PlanClaim, proposed erc20PlanEvidence,
	) (erc20PlanEvidence, error)
	// validate re-checks persisted evidence against the claim it must match.
	validate func(erc20PlanEvidence, erc20PlanClaim) bool
}

// planReferenceTokenLegs fixes one immutable token consolidation plan, and the
// fee legs it is made of, for one observed item on an account-model chain. The
// pricing runs between two short, fully revalidated database transactions, and
// no key, hold, nonce, signature or send capability is used.
//
// The order of the guards is load-bearing, and the same as the native
// planner's: a plan is immutable once written, so a replay is handed back only
// after its quote's freshness; pricing happens only for a plan that will
// actually transfer; and the second transaction refuses a claim that moved
// before re-checking the pending quote against its own database clock.
//
// EVM's PlanERC20Legs is not folded in: it re-reads the chain id and proves
// the accounts code-free on the replay path, which these chains do not do.
func planReferenceTokenLegs(
	s *Store,
	ctx context.Context,
	itemID uuid.UUID,
	observationID uuid.UUID,
	chain referenceTokenLegPlanner,
) (models.EVMSweepERC20Plan, []models.EVMSweepERC20PlanLeg, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		observationID == uuid.Nil || !chain.validNetwork() {
		return models.EVMSweepERC20Plan{}, nil, false, errors.New(chain.badRequest)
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
	if claim.Session.BlockchainID != chain.blockchainID ||
		claim.Item.Namespace != chain.profile.Namespace || claim.Item.ChainID != 0 {
		return models.EVMSweepERC20Plan{}, nil, false, chain.nodeErr
	}

	// A plan is immutable once written; a replay must not re-quote.
	if existing != nil {
		if err := erc20PlanQuoteFreshness(*existing, claim); err != nil {
			return models.EVMSweepERC20Plan{}, nil, false, err
		}
		if !chain.validate(*existing, claim) {
			return models.EVMSweepERC20Plan{}, nil, false, ErrERC20PlanConflict
		}
		return existing.plan, cloneERC20PlanLegs(existing.legs), true, nil
	}

	proposed, err := buildERC20PlanWithoutFees(claim)
	if err != nil {
		return models.EVMSweepERC20Plan{}, nil, false, err
	}
	if proposed.plan.Outcome == models.EVMSweepERC20PlanOutcomeTransfer {
		proposed, err = chain.price(ctx, claim, proposed)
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
			if !chain.validate(*persisted, revalidated) {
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

// sameERC20PlanIdentity reports that a persisted token plan is the plan this
// claim describes: the same deterministic row id, item and observation, the
// same network, the same token and native assets, the same token contract,
// the same two addresses, the same policy digest, the same four amounts, and
// the outcome and token amount the conservation arithmetic recomputed. It is
// the identity half of validERC20Plan and its Tron and Solana twins, which
// differ only in the fee shape they check on top of it.
//
// wantOutcome and wantAmount are passed rather than recomputed here because
// each chain calls its own calculator, and recomputing with the wrong one
// would be exactly the divergence this predicate exists to catch.
func sameERC20PlanIdentity(
	plan models.EVMSweepERC20Plan,
	claim erc20PlanClaim,
	wantOutcome models.EVMSweepERC20PlanOutcome,
	wantAmount *big.Int,
) bool {
	return plan.ID == erc20PlanID(claim.Item.ItemID, claim.Observation.ID) &&
		plan.EVMSweepItemID == claim.Item.ItemID &&
		plan.ERC20BalanceObservationID == claim.Observation.ID &&
		plan.PlanGeneration > 0 &&
		plan.BlockchainID == claim.Session.BlockchainID &&
		plan.TokenChainAssetID == claim.Item.TokenChainAssetID &&
		plan.NativeChainAssetID == claim.Item.NativeChainAssetID &&
		plan.TokenContractAddress == claim.Item.TokenContractAddress &&
		plan.SourceAddress == claim.Item.SourceAddress &&
		// The session's treasury is already in canonical stored form;
		// re-folding corrupts a base58check address.
		plan.TreasuryAddress == claim.Session.TreasuryAddress &&
		// Off EIP-155 there is no fence, in both directions.
		sameReplayFence(plan.EIP155ChainID, claim.Item.ChainID) &&
		plan.SweepPolicyDigest == claim.Session.SweepPolicyDigest &&
		plan.TokenBalanceCeilingAtomic.Cmp(exactAtomic(claim.TokenCeiling)) == 0 &&
		plan.NativeBalanceCeilingAtomic.Cmp(exactAtomic(claim.NativeCeiling)) == 0 &&
		plan.MinimumSweepAmountAtomic.Cmp(exactAtomic(claim.MinimumAtomic)) == 0 &&
		plan.RetainAmountAtomic.Cmp(exactAtomic(claim.RetainAtomic)) == 0 &&
		plan.TokenAmountAtomic.Cmp(exactAtomic(wantAmount)) == 0 &&
		plan.Outcome == wantOutcome
}

func validERC20Plan(
	evidence erc20PlanEvidence,
	claim erc20PlanClaim,
	network ERC20PlanningNetwork,
) bool {
	plan := evidence.plan
	wantOutcome, wantAmount := calculateERC20Plan(
		claim.TokenCeiling, claim.MinimumAtomic, claim.RetainAtomic,
	)
	if !sameERC20PlanIdentity(plan, claim, wantOutcome, wantAmount) ||
		plan.PlannedAt.IsZero() || claim.Freshness.databaseNow.IsZero() ||
		plan.PlannedAt.After(claim.Freshness.databaseNow) {
		return false
	}
	if wantOutcome != models.EVMSweepERC20PlanOutcomeTransfer {
		return len(evidence.legs) == 0 && plan.FeeQuoteStartedAt == nil &&
			plan.FeePolicy == "none" &&
			plan.FeePolicyDigest == "" && plan.AggregateMaximumFeeAtomic.IsZero()
	}
	if plan.FeeQuoteStartedAt == nil || plan.FeeQuoteStartedAt.After(plan.PlannedAt) ||
		plan.FeePolicy != string(network.feePolicy) ||
		plan.FeePolicyDigest != network.policyDigest ||
		(len(evidence.legs) != 1 && len(evidence.legs) != 2) {
		return false
	}
	for _, leg := range evidence.legs {
		if !validERC20PlanFeeLeg(leg, plan, claim, network) {
			return false
		}
	}
	token := evidence.legs[len(evidence.legs)-1]
	data, err := erc20TransferCalldata(
		common.HexToAddress(plan.TreasuryAddress), plan.TokenAmountAtomic.Coefficient(),
	)
	if err != nil || token.Kind != models.EVMSweepERC20PlanLegKindTokenTransfer ||
		token.ID != erc20PlanLegID(plan.ID, token.Kind) ||
		token.FromAddress != plan.SourceAddress || token.ToAddress != plan.TokenContractAddress ||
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
		return len(evidence.legs) == 1 && token.Ordinal == 0 && token.DependsOnLegID == nil &&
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

func erc20PlanQuoteFreshness(
	evidence erc20PlanEvidence,
	claim erc20PlanClaim,
) error {
	if evidence.plan.Outcome != models.EVMSweepERC20PlanOutcomeTransfer {
		if evidence.plan.FeeQuoteStartedAt != nil {
			return ErrERC20PlanConflict
		}
		return nil
	}
	err := validatePlanningQuoteFreshness(
		claim.Freshness, evidence.plan.FeeQuoteStartedAt, evidence.plan.PlannedAt,
	)
	if err == nil || errors.Is(err, ErrPlanningEvidenceExpired) {
		return err
	}
	return ErrERC20PlanConflict
}

func validERC20PlanFeeLeg(
	leg models.EVMSweepERC20PlanLeg,
	plan models.EVMSweepERC20Plan,
	claim erc20PlanClaim,
	network ERC20PlanningNetwork,
) bool {
	if leg.ERC20PlanID != plan.ID || leg.BlockchainID != plan.BlockchainID ||
		leg.FeeObservedBlockPosition != claim.Observation.BlockPosition ||
		leg.FeeObservedBlockHash != strings.ToLower(claim.Observation.BlockHash) ||
		!validObservationProvider(leg.FeeProvider) || leg.GasLimit <= 0 ||
		uint64(leg.GasLimit) > network.policy.MaximumGasLimit ||
		leg.FeeObservedBaseFeeAtomic.Exponent() != 0 ||
		leg.MaximumFeeAtomic.Exponent() != 0 ||
		leg.MaximumFeeAtomic.Cmp(exactAtomic(new(big.Int))) <= 0 ||
		leg.MaximumFeeAtomic.Cmp(exactAtomic(network.policy.MaximumTotalFeeAtomic)) > 0 {
		return false
	}
	switch leg.FeeMode {
	case models.EVMSweepFeeModeLegacy:
		price := leg.LegacyGasPriceAtomic.Coefficient()
		return leg.FeeObservedBaseFeeAtomic.IsZero() && price.Sign() > 0 &&
			price.Cmp(network.policy.MaximumFeePerGasAtomic) <= 0 &&
			leg.MaxPriorityFeeAtomic.IsZero() && leg.MaxFeePerGasAtomic.IsZero() &&
			new(big.Int).Mul(big.NewInt(int64(leg.GasLimit)), price).
				Cmp(leg.MaximumFeeAtomic.Coefficient()) == 0
	case models.EVMSweepFeeModeEIP1559:
		baseFee := leg.FeeObservedBaseFeeAtomic.Coefficient()
		tip := leg.MaxPriorityFeeAtomic.Coefficient()
		cap := leg.MaxFeePerGasAtomic.Coefficient()
		if !leg.LegacyGasPriceAtomic.IsZero() || baseFee.Sign() < 0 ||
			baseFee.BitLen() > 256 || tip.Sign() <= 0 || cap.Cmp(tip) < 0 ||
			cap.Cmp(network.policy.MaximumFeePerGasAtomic) > 0 {
			return false
		}
		expected := new(big.Int).Mul(
			baseFee, new(big.Int).SetUint64(network.policy.BaseFeeHeadroomBPS),
		)
		expected.Add(expected, new(big.Int).SetUint64(outboundFeeBasisPoints-1))
		expected.Div(expected, new(big.Int).SetUint64(outboundFeeBasisPoints))
		expected.Add(expected, tip)
		return expected.Cmp(cap) == 0 &&
			new(big.Int).Mul(big.NewInt(int64(leg.GasLimit)), cap).
				Cmp(leg.MaximumFeeAtomic.Coefficient()) == 0
	default:
		return false
	}
}

func sameERC20LegQuote(left, right models.EVMSweepERC20PlanLeg) bool {
	return left.FeeObservedBlockPosition == right.FeeObservedBlockPosition &&
		left.FeeObservedBlockHash == right.FeeObservedBlockHash &&
		left.FeeObservedBaseFeeAtomic.Cmp(right.FeeObservedBaseFeeAtomic) == 0 &&
		left.FeeProvider == right.FeeProvider && left.FeeMode == right.FeeMode &&
		left.LegacyGasPriceAtomic.Cmp(right.LegacyGasPriceAtomic) == 0 &&
		left.MaxPriorityFeeAtomic.Cmp(right.MaxPriorityFeeAtomic) == 0 &&
		left.MaxFeePerGasAtomic.Cmp(right.MaxFeePerGasAtomic) == 0
}

func sameERC20PlanClaim(left, right erc20PlanClaim) bool {
	return sameNativeObservationSession(left.Session, right.Session) &&
		left.Item.ItemID == right.Item.ItemID &&
		left.Item.DepositWalletID == right.Item.DepositWalletID &&
		left.Item.WalletID == right.Item.WalletID &&
		left.Item.TokenChainAssetID == right.Item.TokenChainAssetID &&
		left.Item.NativeChainAssetID == right.Item.NativeChainAssetID &&
		left.Item.SourceAddress == right.Item.SourceAddress &&
		left.Item.DerivationPath == right.Item.DerivationPath &&
		left.Item.TokenContractAddress == right.Item.TokenContractAddress &&
		left.Item.TokenDecimals == right.Item.TokenDecimals &&
		left.Item.NativeDecimals == right.Item.NativeDecimals &&
		left.Item.ChainID == right.Item.ChainID &&
		left.Observation.ID == right.Observation.ID &&
		left.Observation.BlockID == right.Observation.BlockID &&
		left.Observation.BlockHash == right.Observation.BlockHash &&
		left.Observation.CheckpointID == right.Observation.CheckpointID &&
		left.Observation.CheckpointVersion == right.Observation.CheckpointVersion &&
		left.Observation.ConfirmedEffectsTokenBalanceAtomic.Cmp(
			right.Observation.ConfirmedEffectsTokenBalanceAtomic,
		) == 0 && left.Observation.NodeTokenBalanceAtomic.Cmp(
		right.Observation.NodeTokenBalanceAtomic,
	) == 0 && left.Observation.ConfirmedEffectsNativeBalanceAtomic.Cmp(
		right.Observation.ConfirmedEffectsNativeBalanceAtomic,
	) == 0 && left.Observation.NodeNativeBalanceAtomic.Cmp(
		right.Observation.NodeNativeBalanceAtomic,
	) == 0 && left.MinimumAtomic.Cmp(right.MinimumAtomic) == 0 &&
		left.RetainAtomic.Cmp(right.RetainAtomic) == 0 &&
		left.TokenCeiling.Cmp(right.TokenCeiling) == 0 &&
		left.NativeCeiling.Cmp(right.NativeCeiling) == 0
}

func sameERC20PlanEvidence(left, right erc20PlanEvidence) bool {
	if left.plan.ID != right.plan.ID ||
		left.plan.EVMSweepItemID != right.plan.EVMSweepItemID ||
		left.plan.ERC20BalanceObservationID != right.plan.ERC20BalanceObservationID ||
		left.plan.PlanGeneration != right.plan.PlanGeneration ||
		left.plan.BlockchainID != right.plan.BlockchainID ||
		left.plan.TokenChainAssetID != right.plan.TokenChainAssetID ||
		left.plan.NativeChainAssetID != right.plan.NativeChainAssetID ||
		left.plan.TokenContractAddress != right.plan.TokenContractAddress ||
		left.plan.SourceAddress != right.plan.SourceAddress ||
		left.plan.TreasuryAddress != right.plan.TreasuryAddress ||
		!sameOptionalFence(left.plan.EIP155ChainID, right.plan.EIP155ChainID) ||
		left.plan.SweepPolicyDigest != right.plan.SweepPolicyDigest ||
		left.plan.TokenBalanceCeilingAtomic.Cmp(right.plan.TokenBalanceCeilingAtomic) != 0 ||
		left.plan.NativeBalanceCeilingAtomic.Cmp(right.plan.NativeBalanceCeilingAtomic) != 0 ||
		left.plan.MinimumSweepAmountAtomic.Cmp(right.plan.MinimumSweepAmountAtomic) != 0 ||
		left.plan.RetainAmountAtomic.Cmp(right.plan.RetainAmountAtomic) != 0 ||
		left.plan.TokenAmountAtomic.Cmp(right.plan.TokenAmountAtomic) != 0 ||
		left.plan.FeePolicy != right.plan.FeePolicy ||
		left.plan.FeePolicyDigest != right.plan.FeePolicyDigest ||
		left.plan.Outcome != right.plan.Outcome ||
		left.plan.AggregateMaximumFeeAtomic.Cmp(right.plan.AggregateMaximumFeeAtomic) != 0 ||
		len(left.legs) != len(right.legs) {
		return false
	}
	for index := range left.legs {
		if !sameERC20PlanLeg(left.legs[index], right.legs[index]) {
			return false
		}
	}
	return true
}

func sameERC20PlanLeg(left, right models.EVMSweepERC20PlanLeg) bool {
	return left.ID == right.ID && left.ERC20PlanID == right.ERC20PlanID &&
		left.BlockchainID == right.BlockchainID && left.Ordinal == right.Ordinal &&
		left.Kind == right.Kind && equalOptionalUUID(left.DependsOnLegID, right.DependsOnLegID) &&
		left.FromAddress == right.FromAddress && left.ToAddress == right.ToAddress &&
		left.ValueAtomic.Cmp(right.ValueAtomic) == 0 && bytes.Equal(left.Calldata, right.Calldata) &&
		left.CalldataDigest == right.CalldataDigest &&
		left.FeeObservedBlockPosition == right.FeeObservedBlockPosition &&
		left.FeeObservedBlockHash == right.FeeObservedBlockHash &&
		left.FeeObservedBaseFeeAtomic.Cmp(right.FeeObservedBaseFeeAtomic) == 0 &&
		left.FeeProvider == right.FeeProvider && left.FeeMode == right.FeeMode &&
		left.GasLimit == right.GasLimit &&
		left.LegacyGasPriceAtomic.Cmp(right.LegacyGasPriceAtomic) == 0 &&
		left.MaxPriorityFeeAtomic.Cmp(right.MaxPriorityFeeAtomic) == 0 &&
		left.MaxFeePerGasAtomic.Cmp(right.MaxFeePerGasAtomic) == 0 &&
		left.MaximumFeeAtomic.Cmp(right.MaximumFeeAtomic) == 0
}

func calculateERC20Plan(
	ceiling, minimum, retain *big.Int,
) (models.EVMSweepERC20PlanOutcome, *big.Int) {
	if ceiling.Sign() == 0 {
		return models.EVMSweepERC20PlanOutcomeZeroBalance, new(big.Int)
	}
	available := new(big.Int).Sub(new(big.Int).Set(ceiling), retain)
	if available.Sign() <= 0 || available.Cmp(minimum) <= 0 {
		return models.EVMSweepERC20PlanOutcomeBelowThreshold, new(big.Int)
	}
	return models.EVMSweepERC20PlanOutcomeTransfer, available
}

func lowerAtomic(left, right *big.Int) *big.Int {
	lower := new(big.Int).Set(left)
	if right.Cmp(lower) < 0 {
		lower.Set(right)
	}
	return lower
}

func erc20TransferCalldata(destination common.Address, amount *big.Int) ([]byte, error) {
	if destination == (common.Address{}) || amount == nil || amount.Sign() <= 0 ||
		amount.BitLen() > 256 {
		return nil, errors.New("invalid EVM ERC-20 transfer calldata")
	}
	data := make([]byte, 4+32+32)
	copy(data[:4], crypto.Keccak256([]byte("transfer(address,uint256)"))[:4])
	copy(data[4+12:4+32], destination[:])
	amount.FillBytes(data[4+32:])
	return data, nil
}

func calldataDigest(data []byte) string {
	digest := sha256.Sum256(data)
	return fmt.Sprintf("sha256:%x", digest)
}

func erc20PlanID(itemID, observationID uuid.UUID) uuid.UUID {
	name := append([]byte("evm-sweep-erc20-plan-v1"), observationID[:]...)
	return uuid.NewSHA1(itemID, name)
}

func erc20PlanLegID(planID uuid.UUID, kind models.EVMSweepERC20PlanLegKind) uuid.UUID {
	name := append([]byte("evm-sweep-erc20-plan-leg-v1"), []byte(kind)...)
	version := make([]byte, 8)
	binary.BigEndian.PutUint64(version, 1)
	name = append(name, version...)
	return uuid.NewSHA1(planID, name)
}

func erc20PlanMatchesItemState(
	plan models.EVMSweepERC20Plan,
	item erc20PlanItem,
) bool {
	if plan.Outcome == models.EVMSweepERC20PlanOutcomeTransfer {
		return item.Status == models.EVMSweepItemStatusQueued && item.SkipReasonCode == nil
	}
	return item.Status == models.EVMSweepItemStatusSkipped && item.SkipReasonCode != nil &&
		*item.SkipReasonCode == string(plan.Outcome)
}

func cloneERC20PlanLegs(legs []models.EVMSweepERC20PlanLeg) []models.EVMSweepERC20PlanLeg {
	cloned := make([]models.EVMSweepERC20PlanLeg, len(legs))
	copy(cloned, legs)
	for index := range cloned {
		cloned[index].Calldata = bytes.Clone(cloned[index].Calldata)
		if cloned[index].DependsOnLegID != nil {
			value := *cloned[index].DependsOnLegID
			cloned[index].DependsOnLegID = &value
		}
	}
	return cloned
}
