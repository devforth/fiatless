package evmsweep

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoERC20ObservationItem   = errors.New("no eligible EVM ERC-20 sweep item")
	ErrERC20BalanceProjection   = errors.New("invalid confirmed EVM ERC-20 balance projection")
	ErrERC20ObservationStale    = errors.New("EVM ERC-20 balance observation became stale")
	ErrERC20ObservationConflict = errors.New(
		"EVM ERC-20 balance observation conflicts with persisted evidence",
	)
	ErrERC20ObservationNode = errors.New("EVM ERC-20 balance observation node identity is invalid")
)

type ERC20BalanceRPC interface {
	ChainID(context.Context) (*big.Int, error)
	BalanceAtCanonicalHash(context.Context, common.Address, common.Hash) (*big.Int, error)
	ERC20BalanceAtCanonicalHash(
		context.Context,
		common.Address,
		common.Address,
		common.Hash,
	) (*big.Int, error)
}

type ERC20ObservationNetwork = sweepChainIDObservationNetwork[ERC20BalanceRPC]

func NewERC20ObservationNetwork(
	blockchainID uuid.UUID,
	chainID int64,
	provider string,
	node ERC20BalanceRPC,
) (ERC20ObservationNetwork, error) {
	return newSweepChainIDObservationNetwork(
		blockchainID, chainID, provider, node,
		errors.New("invalid EVM ERC-20 observation network"),
	)
}

// Log-safe: Error() omits the cause so no endpoint or response body reaches a log.
type ERC20ObservationRPCError struct{ cause error }

func (e *ERC20ObservationRPCError) Error() string {
	return "EVM ERC-20 balance observation RPC failed"
}

func (e *ERC20ObservationRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

type erc20ObservationClaim struct {
	Session              planningSessionRow
	ItemID               uuid.UUID
	DepositWalletID      uuid.UUID
	WalletID             uuid.UUID
	TokenChainAssetID    uuid.UUID
	NativeChainAssetID   uuid.UUID
	SourceAddress        string
	DerivationPath       string
	TokenContractAddress string
	TokenDecimals        int
	NativeDecimals       int
	ChainID              int64
	CheckpointID         uuid.UUID
	CheckpointVersion    int64
	ConfirmationPolicyID uuid.UUID
	ConfirmationVersion  int64
	ReferenceBlockID     uuid.UUID
	ReferencePosition    int64
	// Exactly as stored in chain_blocks.block_hash: compare the stored string, never a re-rendered hash.
	ReferenceHash         string
	ConfirmedTokenAtomic  *big.Int
	ConfirmedNativeAtomic *big.Int
	// A reserved item observed again before its leg signs: its amounts were fixed at reservation.
	Reserved bool
}

type erc20ObservationItem struct {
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
	ChainID              int64
}

func (s *Store) ObserveERC20Balances(
	ctx context.Context,
	itemID uuid.UUID,
	network ERC20ObservationNetwork,
) (models.EVMSweepERC20BalanceObservation, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		network.blockchainID == uuid.Nil || network.chainID <= 0 || network.node == nil ||
		!validObservationProvider(network.provider) {
		return models.EVMSweepERC20BalanceObservation{}, false,
			errors.New("invalid EVM ERC-20 balance observation request")
	}

	var claim erc20ObservationClaim
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		prepared, err := s.prepareERC20Observation(tx, itemID)
		if err != nil {
			return err
		}
		claim = prepared
		return nil
	})
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if claim.Session.BlockchainID != network.blockchainID || claim.ChainID != network.chainID {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrERC20ObservationNode
	}

	if err := onceABurst(ctx, network.blockchainID, func() error {
		observedChainID, err := network.node.ChainID(ctx)
		if err != nil {
			return &ERC20ObservationRPCError{cause: err}
		}
		if observedChainID == nil || !observedChainID.IsInt64() ||
			observedChainID.Int64() != network.chainID {
			return ErrERC20ObservationNode
		}
		return nil
	}); err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}

	source := common.HexToAddress(claim.SourceAddress)
	blockHash := common.HexToHash(claim.ReferenceHash)
	tokenBalance, err := network.node.ERC20BalanceAtCanonicalHash(
		ctx, source, common.HexToAddress(claim.TokenContractAddress), blockHash,
	)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false,
			&ERC20ObservationRPCError{cause: err}
	}
	if !validObservedAtomic(tokenBalance) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrERC20ObservationNode
	}
	tokenBalance = new(big.Int).Set(tokenBalance)

	nativeBalance, err := network.node.BalanceAtCanonicalHash(ctx, source, blockHash)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false,
			&ERC20ObservationRPCError{cause: err}
	}
	if !validObservedAtomic(nativeBalance) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrERC20ObservationNode
	}
	nativeBalance = new(big.Int).Set(nativeBalance)

	var observation models.EVMSweepERC20BalanceObservation
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		persisted, wasReplay, err := s.persistERC20Observation(
			tx, claim, network.provider, tokenBalance, nativeBalance,
		)
		if err != nil {
			return err
		}
		observation, replayed = persisted, wasReplay
		return nil
	})
	return observation, replayed, err
}

func (s *Store) prepareERC20Observation(
	tx *gorm.DB,
	itemID uuid.UUID,
) (erc20ObservationClaim, error) {
	if err := tx.Exec(`LOCK TABLE evm_sweep_sessions IN ROW SHARE MODE`).Error; err != nil {
		return erc20ObservationClaim{}, fmt.Errorf("lock EVM ERC-20 observation sessions: %w", err)
	}
	var locator struct {
		SessionID uuid.UUID `gorm:"column:session_id"`
		Status    string    `gorm:"column:status"`
	}
	result := tx.Raw(`SELECT session_id, status FROM evm_sweep_items WHERE id = ?`, itemID).Scan(&locator)
	if result.Error != nil {
		return erc20ObservationClaim{}, fmt.Errorf("locate EVM ERC-20 sweep item session: %w", result.Error)
	}
	if result.RowsAffected != 1 || locator.SessionID == uuid.Nil {
		return erc20ObservationClaim{}, ErrNoERC20ObservationItem
	}
	// A hint only: lockERC20ObservationItem admits a reserved item solely while its hold is active.
	reserved := locator.Status == string(models.EVMSweepItemStatusReserved)

	session, err := lockNativeObservationSession(tx, locator.SessionID, false)
	if err != nil {
		if errors.Is(err, ErrNoNativeObservationItem) {
			return erc20ObservationClaim{}, ErrNoERC20ObservationItem
		}
		return erc20ObservationClaim{}, err
	}
	if err := lockSweepPolicy(tx, session, s.policies.current(), !reserved); err != nil {
		return erc20ObservationClaim{}, err
	}
	reference, block, err := lockNativeObservationReference(tx, session)
	if err != nil {
		return erc20ObservationClaim{}, err
	}
	item, err := lockERC20ObservationItem(tx, session, itemID)
	if err != nil {
		return erc20ObservationClaim{}, err
	}
	tokenAtomic, err := loadConfirmedSweepAtomic(
		tx, session.BlockchainID, item.TokenChainAssetID, item.WalletID,
		item.SourceAddress, block.Position, item.TokenDecimals, false,
	)
	if err != nil {
		return erc20ObservationClaim{}, err
	}
	nativeAtomic, err := loadConfirmedSweepAtomic(
		tx, session.BlockchainID, item.NativeChainAssetID, item.WalletID,
		item.SourceAddress, block.Position, item.NativeDecimals, true,
	)
	if err != nil {
		return erc20ObservationClaim{}, err
	}
	return erc20ObservationClaim{
		Session: session, ItemID: item.ItemID, DepositWalletID: item.DepositWalletID,
		WalletID: item.WalletID, TokenChainAssetID: item.TokenChainAssetID,
		NativeChainAssetID: item.NativeChainAssetID, SourceAddress: item.SourceAddress,
		DerivationPath: item.DerivationPath, TokenContractAddress: item.TokenContractAddress,
		TokenDecimals: item.TokenDecimals, NativeDecimals: item.NativeDecimals,
		ChainID: item.ChainID, CheckpointID: reference.CheckpointID,
		CheckpointVersion:    reference.CheckpointVersion,
		ConfirmationPolicyID: reference.ConfirmationPolicyID,
		ConfirmationVersion:  reference.ConfirmationVersion,
		ReferenceBlockID:     block.ID, ReferencePosition: block.Position,
		ReferenceHash:        block.BlockHash,
		ConfirmedTokenAtomic: tokenAtomic, ConfirmedNativeAtomic: nativeAtomic,
		Reserved: reserved,
	}, nil
}

func (s *Store) persistERC20Observation(
	tx *gorm.DB,
	claim erc20ObservationClaim,
	provider string,
	tokenBalance *big.Int,
	nativeBalance *big.Int,
) (models.EVMSweepERC20BalanceObservation, bool, error) {
	session, err := lockNativeObservationSession(tx, claim.Session.SessionID, true)
	if err != nil {
		if errors.Is(err, ErrNoNativeObservationItem) {
			return models.EVMSweepERC20BalanceObservation{}, false, ErrERC20ObservationStale
		}
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if !sameNativeObservationSession(session, claim.Session) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrERC20ObservationStale
	}
	if err := lockSweepPolicy(tx, session, s.policies.current(), !claim.Reserved); err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	currentReference, currentBlock, err := lockNativeObservationReference(tx, session)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if currentReference.CheckpointID != claim.CheckpointID ||
		currentReference.CheckpointVersion < claim.CheckpointVersion ||
		currentReference.ConfirmationPolicyID != claim.ConfirmationPolicyID ||
		currentReference.ConfirmationVersion != claim.ConfirmationVersion {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrERC20ObservationStale
	}
	block, err := lockNativeObservationBlock(
		tx, session.BlockchainID, claim.ReferencePosition, claim.ReferenceHash,
	)
	if err != nil || block.ID != claim.ReferenceBlockID {
		if err != nil && !errors.Is(err, ErrCheckpointUnavailable) {
			return models.EVMSweepERC20BalanceObservation{}, false, err
		}
		return models.EVMSweepERC20BalanceObservation{}, false, ErrERC20ObservationStale
	}
	// Still canonical, but a rewind inside the count moved the reference below it: back-pressure, not stale.
	if currentBlock.Position < claim.ReferencePosition {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrCheckpointUnavailable
	}
	item, err := lockERC20ObservationItem(tx, session, claim.ItemID)
	if err != nil {
		if errors.Is(err, ErrNoERC20ObservationItem) {
			return models.EVMSweepERC20BalanceObservation{}, false, ErrERC20ObservationStale
		}
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if !sameERC20ObservationItem(item, claim) {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrERC20ObservationStale
	}
	tokenAtomic, err := loadConfirmedSweepAtomic(
		tx, session.BlockchainID, item.TokenChainAssetID, item.WalletID,
		item.SourceAddress, claim.ReferencePosition, item.TokenDecimals, false,
	)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	nativeAtomic, err := loadConfirmedSweepAtomic(
		tx, session.BlockchainID, item.NativeChainAssetID, item.WalletID,
		item.SourceAddress, claim.ReferencePosition, item.NativeDecimals, true,
	)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	// Still canonical, so a confirmation landed mid-observation: back-pressure, the next tick reads again.
	if tokenAtomic.Cmp(claim.ConfirmedTokenAtomic) != 0 ||
		nativeAtomic.Cmp(claim.ConfirmedNativeAtomic) != 0 {
		return models.EVMSweepERC20BalanceObservation{}, false, ErrCheckpointUnavailable
	}

	observationID := erc20ObservationID(
		claim.ItemID, claim.ReferenceBlockID,
		claim.ConfirmationPolicyID, claim.ConfirmationVersion,
	)
	insert := tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO evm_sweep_erc20_balance_observations (
			id, evm_sweep_item_id, blockchain_id, token_chain_asset_id,
			native_chain_asset_id, checkpoint_id, checkpoint_version,
			confirmation_policy_id, confirmation_policy_version, block_id,
			block_position, block_hash, source_address, token_contract_address,
			eip155_chain_id, provider, confirmed_effects_token_balance_atomic,
			node_token_balance_atomic, confirmed_effects_native_balance_atomic,
			node_native_balance_atomic, observed_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, db_time.now
		  FROM db_time
		ON CONFLICT DO NOTHING
	`, observationID, claim.ItemID, session.BlockchainID, claim.TokenChainAssetID,
		claim.NativeChainAssetID, claim.CheckpointID, claim.CheckpointVersion,
		claim.ConfirmationPolicyID, claim.ConfirmationVersion, claim.ReferenceBlockID,
		claim.ReferencePosition, claim.ReferenceHash, claim.SourceAddress,
		claim.TokenContractAddress, storedReplayFence(claim.ChainID), provider,
		claim.ConfirmedTokenAtomic.String(), tokenBalance.String(),
		claim.ConfirmedNativeAtomic.String(), nativeBalance.String())
	if insert.Error != nil {
		return models.EVMSweepERC20BalanceObservation{}, false,
			fmt.Errorf("persist EVM ERC-20 balance observation: %w", insert.Error)
	}

	var persisted models.EVMSweepERC20BalanceObservation
	result := tx.Raw(`
		SELECT *
		  FROM evm_sweep_erc20_balance_observations
		 WHERE evm_sweep_item_id = ? AND block_id = ?
		   AND confirmation_policy_id = ? AND confirmation_policy_version = ?
		 FOR SHARE
	`, claim.ItemID, claim.ReferenceBlockID,
		claim.ConfirmationPolicyID, claim.ConfirmationVersion).Scan(&persisted)
	if result.Error != nil {
		return models.EVMSweepERC20BalanceObservation{}, false,
			fmt.Errorf("load EVM ERC-20 balance observation: %w", result.Error)
	}
	if result.RowsAffected != 1 || !sameERC20BalanceObservation(
		persisted, observationID, claim, currentReference.CheckpointVersion,
		tokenBalance, nativeBalance,
	) {
		// Written at this block before a confirmation landed in it: back-pressure until the reference moves on.
		written := claim
		written.ConfirmedTokenAtomic = persisted.ConfirmedEffectsTokenBalanceAtomic.Coefficient()
		written.ConfirmedNativeAtomic = persisted.ConfirmedEffectsNativeBalanceAtomic.Coefficient()
		if result.RowsAffected == 1 && sameERC20BalanceObservation(
			persisted, observationID, written, currentReference.CheckpointVersion, tokenBalance, nativeBalance,
		) {
			return models.EVMSweepERC20BalanceObservation{}, false, ErrCheckpointUnavailable
		}
		return models.EVMSweepERC20BalanceObservation{}, false, ErrERC20ObservationConflict
	}
	return persisted, insert.RowsAffected == 0, nil
}

func lockERC20ObservationItem(
	tx *gorm.DB,
	session planningSessionRow,
	itemID uuid.UUID,
) (erc20ObservationItem, error) {
	profile, _, err := readNetworkProfile(tx, session.BlockchainID)
	if err != nil {
		return erc20ObservationItem{}, err
	}
	var item erc20ObservationItem
	result := tx.Raw(`
		SELECT item.id AS item_id, item.deposit_wallet_id, deposit.wallet_id,
		       token_asset.id AS token_chain_asset_id,
		       native_asset.id AS native_chain_asset_id,
		       `+profile.custodyAddressColumns()+`,
		       item.derivation_path, token_asset.asset_key AS token_asset_key,
		       -- An EVM or Tron token names its contract; a Solana token its mint.
		       COALESCE(token_asset.identity->>'contract_address', token_asset.identity->>'mint')
		           AS token_contract_address,
		       token_asset.decimals AS token_decimals,
		       native_asset.decimals AS native_decimals,
		       runtime.namespace, runtime.reference
		  FROM evm_sweep_items AS item
		  JOIN deposit_wallets AS deposit
		    ON deposit.id = item.deposit_wallet_id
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
		 WHERE item.id = ? AND item.session_id = ?
		   AND item.blockchain_id = ? AND item.chain_asset_id = ?
		   AND (
		       item.status = 'queued'
		       -- Observed again before a leg signs: the token leg after its top-up, a first leg on an aged plan.
		       OR (item.status = 'reserved' AND `+heldItem+`)
		   )
		   AND deposit.status = 'active' AND deposit.history_sync_status = 'completed'
		   AND deposit.history_sync_completed_at IS NOT NULL
		   AND token_asset.standard = ?
		   AND token_asset.amount_model = 'atomic_integer'
		   AND token_asset.decimals BETWEEN 0 AND 255
		   AND COALESCE(token_asset.identity->>'contract_address', token_asset.identity->>'mint') IS NOT NULL
		   AND native_asset.amount_model = 'atomic_integer'
		   AND native_asset.decimals BETWEEN 0 AND 255
		 FOR SHARE OF item, deposit, wallet, metadata, token_asset, native_asset, runtime
	`, itemID, session.SessionID,
		session.BlockchainID, session.ChainAssetID,
		tokenStandardFor(profile)).Scan(&item)
	if result.Error != nil {
		return erc20ObservationItem{}, fmt.Errorf("lock ERC-20 sweep observation item: %w", result.Error)
	}
	// Derived in Go: a SQL cast raises 22P02 on a Tron reference.
	item.ChainID, err = profile.chainIDFrom(item.Reference)
	if err != nil {
		return erc20ObservationItem{}, err
	}
	if result.RowsAffected != 1 || item.ItemID == uuid.Nil || item.WalletID == uuid.Nil ||
		item.TokenChainAssetID == uuid.Nil || item.NativeChainAssetID == uuid.Nil ||
		item.TokenChainAssetID == item.NativeChainAssetID ||
		!validReplayFenceForProfile(profile, item.ChainID) ||
		!profile.canonicalStoredAddress(item.SourceAddress) ||
		!profile.canonicalStoredAddress(item.TokenContractAddress) ||
		item.TokenAssetKey != profile.tokenAssetKey(item.TokenContractAddress) {
		return erc20ObservationItem{}, ErrNoERC20ObservationItem
	}
	candidate := planningCandidate{
		DepositWalletID: item.DepositWalletID,
		SourceAddress:   item.SourceAddress,
		WalletAddress:   item.WalletAddress,
		TreasuryAddress: item.TreasuryAddress,
		DerivationPath:  item.DerivationPath,
	}
	if err := validatePlanningCandidate(profile, session, candidate); err != nil {
		return erc20ObservationItem{}, err
	}
	return item, nil
}

func loadConfirmedSweepAtomic(
	tx *gorm.DB,
	blockchainID uuid.UUID,
	chainAssetID uuid.UUID,
	walletID uuid.UUID,
	address string,
	referencePosition int64,
	decimals int,
	includeFee bool,
) (*big.Int, error) {
	// Fold both sides by family: a one-sided fold matches nothing and durably skips a funded wallet.
	profile, _, err := readNetworkProfile(tx, blockchainID)
	if err != nil {
		return nil, err
	}
	var raw string
	result := tx.Raw(`
		-- The linked part floors as it runs: a fee past what the project sent there spent money it never counted.
		SELECT (COALESCE(SUM(owned.amount), 0) - LEAST(COALESCE(MIN(owned.linked), 0), 0)
		        + `+creditedDepositGaps+`)::text
		  FROM (
		      SELECT effect.amount,
		             SUM(effect.amount) FILTER (WHERE effect.wallet_id IS NULL) OVER (
		                 ORDER BY event.block_position, event.chain_transaction_id, effect.id) AS linked
		        FROM (
		            SELECT id, blockchain_id, event_id, wallet_id, amount, kind
		              FROM chain_effects
		             WHERE wallet_id = ? AND chain_asset_id = ?
		               AND `+profile.addressExpression("address")+` = ?
		            UNION ALL
		            -- A leg's effect in an unrequested asset names no wallet: owned by its link, compared as stored, as the ledger does.
		            SELECT unnamed.id, unnamed.blockchain_id, unnamed.event_id, unnamed.wallet_id, unnamed.amount,
		                   unnamed.kind
		              FROM chain_effects AS unnamed
		             WHERE unnamed.wallet_id IS NULL AND unnamed.chain_asset_id = ? AND unnamed.address = ?
		               AND EXISTS (
		                   SELECT 1
		                     FROM chain_events AS linked_event
		                     JOIN evm_sweep_transaction_links AS link
		                       ON link.chain_transaction_id = linked_event.chain_transaction_id
		                    WHERE linked_event.id = unnamed.event_id
		               )
		        ) AS effect
		        JOIN chain_events AS event
		          ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		        JOIN chain_transactions AS chain_tx
		          ON chain_tx.id = event.chain_transaction_id
		         AND chain_tx.blockchain_id = event.blockchain_id
		       WHERE effect.blockchain_id = ?
		         AND (effect.kind = 'balance_delta' OR (? AND effect.kind = 'fee'))
		         AND event.status = 'canonical'
		         AND event.finality IN ('confirmed','finalized')
		         AND event.block_position <= ?
		         AND chain_tx.state = 'confirmed'
		  ) AS owned
	`, walletID, chainAssetID, referencePosition,
		walletID, chainAssetID, profile.comparableAddress(address),
		chainAssetID, profile.comparableAddress(address),
		blockchainID, includeFee, referencePosition).Scan(&raw)
	if result.Error != nil {
		return nil, fmt.Errorf("load confirmed EVM sweep balance: %w", result.Error)
	}
	amount, err := ledger.ParseExactAmount(raw)
	if err != nil || amount.Cmp(ledger.ExactAmount{}) < 0 || decimals < 0 || decimals > 255 {
		return nil, ErrERC20BalanceProjection
	}
	atomic, err := amount.AtomicUnits(uint32(decimals))
	if err != nil || atomic.Sign() < 0 || atomic.BitLen() > 256 {
		return nil, ErrERC20BalanceProjection
	}
	return atomic, nil
}

func sameERC20ObservationItem(item erc20ObservationItem, claim erc20ObservationClaim) bool {
	return item.ItemID == claim.ItemID && item.DepositWalletID == claim.DepositWalletID &&
		item.WalletID == claim.WalletID && item.TokenChainAssetID == claim.TokenChainAssetID &&
		item.NativeChainAssetID == claim.NativeChainAssetID &&
		item.SourceAddress == claim.SourceAddress && item.DerivationPath == claim.DerivationPath &&
		item.TokenContractAddress == claim.TokenContractAddress &&
		item.TokenDecimals == claim.TokenDecimals && item.NativeDecimals == claim.NativeDecimals &&
		item.ChainID == claim.ChainID
}

func sameERC20BalanceObservation(
	observation models.EVMSweepERC20BalanceObservation,
	id uuid.UUID,
	claim erc20ObservationClaim,
	currentCheckpointVersion int64,
	tokenBalance *big.Int,
	nativeBalance *big.Int,
) bool {
	return observation.ID == id && observation.EVMSweepItemID == claim.ItemID &&
		observation.BlockchainID == claim.Session.BlockchainID &&
		observation.TokenChainAssetID == claim.TokenChainAssetID &&
		observation.NativeChainAssetID == claim.NativeChainAssetID &&
		observation.CheckpointID == claim.CheckpointID &&
		observation.CheckpointVersion > 0 &&
		observation.CheckpointVersion <= currentCheckpointVersion &&
		observation.ConfirmationPolicyID == claim.ConfirmationPolicyID &&
		observation.ConfirmationPolicyVersion == claim.ConfirmationVersion &&
		observation.BlockID == claim.ReferenceBlockID &&
		observation.BlockPosition == claim.ReferencePosition &&
		observation.BlockHash == claim.ReferenceHash &&
		observation.SourceAddress == claim.SourceAddress &&
		observation.TokenContractAddress == claim.TokenContractAddress &&
		sameReplayFence(observation.EIP155ChainID, claim.ChainID) &&
		validObservationProvider(observation.Provider) &&
		observation.ConfirmedEffectsTokenBalanceAtomic.Cmp(
			exactAtomic(claim.ConfirmedTokenAtomic),
		) == 0 &&
		observation.NodeTokenBalanceAtomic.Cmp(exactAtomic(tokenBalance)) == 0 &&
		observation.ConfirmedEffectsNativeBalanceAtomic.Cmp(
			exactAtomic(claim.ConfirmedNativeAtomic),
		) == 0 &&
		observation.NodeNativeBalanceAtomic.Cmp(exactAtomic(nativeBalance)) == 0 &&
		!observation.ObservedAt.IsZero()
}

func erc20ObservationID(
	itemID, blockID, policyID uuid.UUID,
	policyVersion int64,
) uuid.UUID {
	name := append([]byte("evm-sweep-erc20-observation-v1"), blockID[:]...)
	name = append(name, policyID[:]...)
	version := make([]byte, 8)
	binary.BigEndian.PutUint64(version, uint64(policyVersion))
	name = append(name, version...)
	return uuid.NewSHA1(itemID, name)
}

func validObservedAtomic(value *big.Int) bool {
	return value != nil && value.Sign() >= 0 && value.BitLen() <= 256
}

type referenceTokenChain[N sweepReferenceNode] struct {
	profile ProtocolProfile
	// Tron's call takes (contract, holder), Solana's (owner, mint); reversed, either reads as an empty wallet.
	tokenBalanceAtHead func(
		ctx context.Context, node N, wallet, token string,
	) (*big.Int, error)
	// All the wallet holds of the token, beyond what tokenBalanceAtHead reads and the sweep moves; nil where that is all.
	tokenBalanceHeld    func(ctx context.Context, node N, wallet, token string) (*big.Int, error)
	nativeBalanceAtHead func(N, context.Context, string) (*big.Int, error)
	badRequest          string
	nodeErr, behindErr  error
}

// The one-sided check covers the token only: the native balance moves with top-ups and earlier fees.
func observeReferenceTokenBalances[N sweepReferenceNode](
	ctx context.Context,
	s *Store,
	itemID uuid.UUID,
	network sweepReferenceObservationNetwork[N],
	chain referenceTokenChain[N],
) (models.EVMSweepERC20BalanceObservation, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		network.blockchainID == uuid.Nil || nilInterface(network.node) ||
		!validObservationProvider(network.provider) {
		return models.EVMSweepERC20BalanceObservation{}, false,
			errors.New(chain.badRequest)
	}

	var claim erc20ObservationClaim
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		prepared, err := s.prepareERC20Observation(tx, itemID)
		if err != nil {
			return err
		}
		claim = prepared
		return nil
	})
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	// Family checked too: asked about another family's address, a node answers like an empty wallet.
	if claim.Session.BlockchainID != network.blockchainID || claim.ChainID != 0 {
		return models.EVMSweepERC20BalanceObservation{}, false, chain.nodeErr
	}
	if !chain.profile.canonicalStoredAddress(claim.SourceAddress) ||
		!chain.profile.canonicalStoredAddress(claim.TokenContractAddress) {
		return models.EVMSweepERC20BalanceObservation{}, false, chain.nodeErr
	}

	if err := onceABurst(ctx, network.blockchainID, func() error {
		observedReference, err := network.node.NetworkReference(ctx)
		if err != nil {
			return err
		}
		if observedReference != network.reference {
			return chain.nodeErr
		}
		return nil
	}); err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}

	tokenBalance, err := chain.tokenBalanceAtHead(
		ctx, network.node, claim.SourceAddress, claim.TokenContractAddress,
	)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if !validObservedAtomic(tokenBalance) {
		return models.EVMSweepERC20BalanceObservation{}, false, chain.nodeErr
	}
	tokenBalance = new(big.Int).Set(tokenBalance)
	if !headBalanceIsConsistent(tokenBalance, claim.ConfirmedTokenAtomic) {
		if chain.tokenBalanceHeld == nil {
			return models.EVMSweepERC20BalanceObservation{}, false, chain.behindErr
		}
		// Not behind if the wallet holds the rest elsewhere: the plan moves what the head read holds, never more.
		held, err := chain.tokenBalanceHeld(ctx, network.node, claim.SourceAddress, claim.TokenContractAddress)
		if err != nil {
			return models.EVMSweepERC20BalanceObservation{}, false, err
		}
		if !validObservedAtomic(held) {
			return models.EVMSweepERC20BalanceObservation{}, false, chain.nodeErr
		}
		if !headBalanceIsConsistent(held, claim.ConfirmedTokenAtomic) {
			return models.EVMSweepERC20BalanceObservation{}, false, chain.behindErr
		}
	}

	nativeBalance, err := chain.nativeBalanceAtHead(
		network.node, ctx, claim.SourceAddress,
	)
	if err != nil {
		return models.EVMSweepERC20BalanceObservation{}, false, err
	}
	if !validObservedAtomic(nativeBalance) {
		return models.EVMSweepERC20BalanceObservation{}, false, chain.nodeErr
	}
	nativeBalance = new(big.Int).Set(nativeBalance)

	var observation models.EVMSweepERC20BalanceObservation
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		persisted, wasReplay, err := s.persistERC20Observation(
			tx, claim, network.provider, tokenBalance, nativeBalance,
		)
		if err != nil {
			return err
		}
		observation, replayed = persisted, wasReplay
		return nil
	})
	return observation, replayed, err
}
