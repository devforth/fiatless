package evmsweep

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/sqlfrag"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoNativeObservationItem   = errors.New("no eligible EVM native sweep item")
	ErrConfirmationPolicy        = errors.New("EVM confirmation policy is unavailable for balance observation")
	ErrNativeBalanceProjection   = errors.New("invalid confirmed EVM native balance projection")
	ErrNativeObservationStale    = errors.New("EVM native balance observation became stale")
	ErrNativeObservationConflict = errors.New(
		"EVM native balance observation conflicts with persisted evidence",
	)
	ErrNativeObservationNode = errors.New("EVM native balance observation node identity is invalid")
)

type NativeBalanceRPC interface {
	ChainID(context.Context) (*big.Int, error)
	BalanceAtCanonicalHash(context.Context, common.Address, common.Hash) (*big.Int, error)
}

type NativeObservationNetwork = sweepChainIDObservationNetwork[NativeBalanceRPC]

func NewNativeObservationNetwork(
	blockchainID uuid.UUID,
	chainID int64,
	provider string,
	node NativeBalanceRPC,
) (NativeObservationNetwork, error) {
	return newSweepChainIDObservationNetwork(
		blockchainID, chainID, provider, node,
		errors.New("invalid EVM native observation network"),
	)
}

// Log-safe: Error() omits the cause so no endpoint or response body reaches a log.
type NativeObservationRPCError struct{ cause error }

func (e *NativeObservationRPCError) Error() string {
	return "EVM native balance observation RPC failed"
}

func (e *NativeObservationRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

type nativeObservationClaim struct {
	Session              planningSessionRow
	ItemID               uuid.UUID
	DepositWalletID      uuid.UUID
	WalletID             uuid.UUID
	SourceAddress        string
	DerivationPath       string
	Decimals             int
	Namespace            string
	ChainID              int64
	CheckpointID         uuid.UUID
	CheckpointVersion    int64
	ConfirmationPolicyID uuid.UUID
	ConfirmationVersion  int64
	ReferenceBlockID     uuid.UUID
	ReferencePosition    int64
	// As stored, in the family's spelling (bare on Tron): never re-render it through common.Hash.Hex().
	ReferenceHash   string
	ConfirmedAtomic *big.Int
	// A reserved item observed again before its leg signs: its amounts were fixed at reservation.
	Reserved bool
}

type nativeObservationReference struct {
	CheckpointID         uuid.UUID                     `gorm:"column:checkpoint_id"`
	CheckpointVersion    int64                         `gorm:"column:checkpoint_version"`
	NextPosition         int64                         `gorm:"column:next_position"`
	SafePosition         *int64                        `gorm:"column:safe_position"`
	SafeHash             *string                       `gorm:"column:safe_hash"`
	FinalizedPosition    *int64                        `gorm:"column:finalized_position"`
	FinalizedHash        *string                       `gorm:"column:finalized_hash"`
	ConfirmationPolicyID uuid.UUID                     `gorm:"column:confirmation_policy_id"`
	ConfirmationVersion  int64                         `gorm:"column:confirmation_policy_version"`
	Mode                 models.ConfirmationPolicyMode `gorm:"column:confirmation_mode"`
	RequiredCount        *int64                        `gorm:"column:required_confirmation_count"`
}

type nativeObservationItem struct {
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
}

// A reserved item whose hold is still active: its leg observes the wallet again before it signs.
const heldItem = `EXISTS (
	SELECT 1 FROM evm_sweep_fee_reservations AS reservation
	 WHERE reservation.evm_sweep_item_id = item.id AND reservation.status = 'active')`

type nativeObservationBlock struct {
	ID        uuid.UUID `gorm:"column:id"`
	Position  int64     `gorm:"column:position"`
	BlockHash string    `gorm:"column:block_hash"`
}

func (s *Store) ObserveNativeBalance(
	ctx context.Context,
	itemID uuid.UUID,
	network NativeObservationNetwork,
) (models.EVMSweepBalanceObservation, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		network.blockchainID == uuid.Nil || network.chainID <= 0 || network.node == nil ||
		!validObservationProvider(network.provider) {
		return models.EVMSweepBalanceObservation{}, false,
			errors.New("invalid EVM native balance observation request")
	}

	var claim nativeObservationClaim
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		prepared, err := s.prepareNativeObservation(tx, itemID)
		if err != nil {
			return err
		}
		claim = prepared
		return nil
	})
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	if claim.Session.BlockchainID != network.blockchainID || claim.ChainID != network.chainID {
		return models.EVMSweepBalanceObservation{}, false, ErrNativeObservationNode
	}

	if err := onceABurst(ctx, network.blockchainID, func() error {
		observedChainID, err := network.node.ChainID(ctx)
		if err != nil {
			return &NativeObservationRPCError{cause: err}
		}
		if observedChainID == nil || !observedChainID.IsInt64() || observedChainID.Int64() != network.chainID {
			return ErrNativeObservationNode
		}
		return nil
	}); err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	nodeBalance, err := network.node.BalanceAtCanonicalHash(
		ctx, common.HexToAddress(claim.SourceAddress), common.HexToHash(claim.ReferenceHash),
	)
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, &NativeObservationRPCError{cause: err}
	}
	if nodeBalance == nil || nodeBalance.Sign() < 0 || nodeBalance.BitLen() > 256 {
		return models.EVMSweepBalanceObservation{}, false, ErrNativeObservationNode
	}
	nodeBalance = new(big.Int).Set(nodeBalance)

	var observation models.EVMSweepBalanceObservation
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		persisted, wasReplay, err := s.persistNativeObservation(
			tx, claim, network.provider, nodeBalance,
		)
		if err != nil {
			return err
		}
		observation, replayed = persisted, wasReplay
		return nil
	})
	return observation, replayed, err
}

func (s *Store) prepareNativeObservation(
	tx *gorm.DB,
	itemID uuid.UUID,
) (nativeObservationClaim, error) {
	// Table lock first: without it a migration downgrade can deadlock with this read on the session row.
	if err := tx.Exec(`LOCK TABLE evm_sweep_sessions IN ROW SHARE MODE`).Error; err != nil {
		return nativeObservationClaim{}, fmt.Errorf("lock EVM sweep observation sessions: %w", err)
	}
	var locator struct {
		SessionID uuid.UUID `gorm:"column:session_id"`
		Status    string    `gorm:"column:status"`
	}
	result := tx.Raw(`SELECT session_id, status FROM evm_sweep_items WHERE id = ?`, itemID).Scan(&locator)
	if result.Error != nil {
		return nativeObservationClaim{}, fmt.Errorf("locate EVM sweep item session: %w", result.Error)
	}
	if result.RowsAffected != 1 || locator.SessionID == uuid.Nil {
		return nativeObservationClaim{}, ErrNoNativeObservationItem
	}
	// A hint only: lockNativeObservationItem admits a reserved item solely while its hold is active.
	reserved := locator.Status == string(models.EVMSweepItemStatusReserved)

	session, err := lockNativeObservationSession(tx, locator.SessionID, false)
	if err != nil {
		return nativeObservationClaim{}, err
	}
	if err := lockSweepPolicy(tx, session, s.policies.current(), !reserved); err != nil {
		return nativeObservationClaim{}, err
	}
	reference, block, err := lockNativeObservationReference(tx, session)
	if err != nil {
		return nativeObservationClaim{}, err
	}
	item, err := lockNativeObservationItem(tx, session, itemID)
	if err != nil {
		return nativeObservationClaim{}, err
	}
	confirmedAtomic, err := loadConfirmedNativeAtomic(tx, session, item, block.Position)
	if err != nil {
		return nativeObservationClaim{}, err
	}
	return nativeObservationClaim{
		Session: session, ItemID: item.ItemID, DepositWalletID: item.DepositWalletID,
		WalletID: item.WalletID, SourceAddress: item.SourceAddress,
		DerivationPath: item.DerivationPath, Decimals: item.Decimals,
		Namespace: item.Namespace, ChainID: item.ChainID,
		CheckpointID: reference.CheckpointID, CheckpointVersion: reference.CheckpointVersion,
		ConfirmationPolicyID: reference.ConfirmationPolicyID,
		ConfirmationVersion:  reference.ConfirmationVersion,
		ReferenceBlockID:     block.ID, ReferencePosition: block.Position,
		ReferenceHash: block.BlockHash, ConfirmedAtomic: confirmedAtomic,
		Reserved: reserved,
	}, nil
}

func (s *Store) persistNativeObservation(
	tx *gorm.DB,
	claim nativeObservationClaim,
	provider string,
	nodeBalance *big.Int,
) (models.EVMSweepBalanceObservation, bool, error) {
	session, err := lockNativeObservationSession(tx, claim.Session.SessionID, true)
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	if !sameNativeObservationSession(session, claim.Session) {
		return models.EVMSweepBalanceObservation{}, false, ErrNativeObservationStale
	}
	if err := lockSweepPolicy(tx, session, s.policies.current(), !claim.Reserved); err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	currentReference, currentReferenceBlock, err := lockNativeObservationReference(tx, session)
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	if currentReference.CheckpointID != claim.CheckpointID ||
		currentReference.CheckpointVersion < claim.CheckpointVersion ||
		currentReference.ConfirmationPolicyID != claim.ConfirmationPolicyID ||
		currentReference.ConfirmationVersion != claim.ConfirmationVersion {
		return models.EVMSweepBalanceObservation{}, false, ErrNativeObservationStale
	}
	block, err := lockNativeObservationBlock(
		tx, session.BlockchainID, claim.ReferencePosition, claim.ReferenceHash,
	)
	if err != nil || block.ID != claim.ReferenceBlockID {
		if err != nil && !errors.Is(err, ErrCheckpointUnavailable) {
			return models.EVMSweepBalanceObservation{}, false, err
		}
		return models.EVMSweepBalanceObservation{}, false, ErrNativeObservationStale
	}
	// Still canonical, but a rewind inside the count moved the reference below it: back-pressure, not stale.
	if currentReferenceBlock.Position < claim.ReferencePosition {
		return models.EVMSweepBalanceObservation{}, false, ErrCheckpointUnavailable
	}
	item, err := lockNativeObservationItem(tx, session, claim.ItemID)
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	if !sameNativeObservationItem(item, claim) {
		return models.EVMSweepBalanceObservation{}, false, ErrNativeObservationStale
	}
	confirmedAtomic, err := loadConfirmedNativeAtomic(tx, session, item, claim.ReferencePosition)
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	// Still canonical, so a confirmation landed mid-observation: back-pressure, the next tick reads again.
	if confirmedAtomic.Cmp(claim.ConfirmedAtomic) != 0 {
		return models.EVMSweepBalanceObservation{}, false, ErrCheckpointUnavailable
	}

	observationID := nativeObservationID(
		claim.ItemID, claim.ReferenceBlockID,
		claim.ConfirmationPolicyID, claim.ConfirmationVersion,
	)
	insert := tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO evm_sweep_balance_observations (
			id, evm_sweep_item_id, blockchain_id, checkpoint_id, checkpoint_version,
			confirmation_policy_id, confirmation_policy_version, block_id,
			block_position, block_hash, source_address, eip155_chain_id, provider,
			confirmed_effects_balance_atomic,
			node_balance_atomic, observed_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, db_time.now
		  FROM db_time
		ON CONFLICT DO NOTHING
	`, observationID, claim.ItemID, session.BlockchainID,
		claim.CheckpointID, claim.CheckpointVersion,
		claim.ConfirmationPolicyID, claim.ConfirmationVersion, claim.ReferenceBlockID,
		claim.ReferencePosition, claim.ReferenceHash, claim.SourceAddress,
		storedReplayFence(claim.ChainID), provider,
		claim.ConfirmedAtomic.String(), nodeBalance.String())
	if insert.Error != nil {
		return models.EVMSweepBalanceObservation{}, false,
			fmt.Errorf("persist EVM native balance observation: %w", insert.Error)
	}

	var persisted models.EVMSweepBalanceObservation
	result := tx.Raw(`
		SELECT *
		  FROM evm_sweep_balance_observations
		 WHERE evm_sweep_item_id = ? AND block_id = ?
		   AND confirmation_policy_id = ? AND confirmation_policy_version = ?
		 FOR SHARE
	`, claim.ItemID, claim.ReferenceBlockID,
		claim.ConfirmationPolicyID, claim.ConfirmationVersion).Scan(&persisted)
	if result.Error != nil {
		return models.EVMSweepBalanceObservation{}, false,
			fmt.Errorf("load EVM native balance observation: %w", result.Error)
	}
	if result.RowsAffected != 1 || !sameNativeBalanceObservation(
		persisted, observationID, claim, currentReference.CheckpointVersion, nodeBalance,
	) {
		// Written at this block before a confirmation landed in it: back-pressure until the reference moves on.
		written := claim
		written.ConfirmedAtomic = persisted.ConfirmedEffectsBalanceAtomic.Coefficient()
		if result.RowsAffected == 1 && sameNativeBalanceObservation(
			persisted, observationID, written, currentReference.CheckpointVersion, nodeBalance,
		) {
			return models.EVMSweepBalanceObservation{}, false, ErrCheckpointUnavailable
		}
		return models.EVMSweepBalanceObservation{}, false, ErrNativeObservationConflict
	}
	return persisted, insert.RowsAffected == 0, nil
}

func lockNativeObservationSession(
	tx *gorm.DB,
	sessionID uuid.UUID,
	update bool,
) (planningSessionRow, error) {
	lock := "FOR SHARE"
	if update {
		lock = "FOR UPDATE"
	}
	var session planningSessionRow
	result := tx.Raw(`
		SELECT id AS session_id, blockchain_id, chain_asset_id,
		       allowlist_revision, sweep_policy_digest, treasury_address,
		       planning_cutoff_at, planning_cursor
		  FROM evm_sweep_sessions
		 WHERE id = ? AND status = 'planned'
		 `+lock, sessionID).Scan(&session)
	if result.Error != nil {
		return planningSessionRow{}, fmt.Errorf("lock EVM native observation session: %w", result.Error)
	}
	if result.RowsAffected != 1 || session.SessionID == uuid.Nil {
		return planningSessionRow{}, ErrNoNativeObservationItem
	}
	return session, nil
}

func lockNativeObservationReference(
	tx *gorm.DB,
	session planningSessionRow,
) (nativeObservationReference, nativeObservationBlock, error) {
	profile, _, err := readNetworkProfile(tx, session.BlockchainID)
	if err != nil {
		return nativeObservationReference{}, nativeObservationBlock{}, err
	}
	var reference nativeObservationReference
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT checkpoint.id AS checkpoint_id, checkpoint.version AS checkpoint_version,
		       checkpoint.next_position, checkpoint.safe_position, checkpoint.safe_hash,
		       checkpoint.finalized_position, checkpoint.finalized_hash,
		       policy.id AS confirmation_policy_id,
		       policy.version AS confirmation_policy_version,
		       policy.mode AS confirmation_mode,
		       policy.required_confirmation_count
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN confirmation_policy_heads AS head
		    ON head.blockchain_id = checkpoint.blockchain_id
		  JOIN confirmation_policies AS policy
		    ON policy.id = head.policy_id
		   AND policy.version = head.policy_version
		   AND policy.blockchain_id = head.blockchain_id
		 CROSS JOIN db_time
		 WHERE checkpoint.blockchain_id = ?
		   AND checkpoint.stream = ?
		   AND checkpoint.allowlist_revision >= ?
		   AND `+sqlfrag.HealthyCheckpoint+`
		   AND head.activated_at <= db_time.now AND policy.activated_at <= db_time.now
		   AND policy.mode IN ('count','safe_tag','finalized_tag')
		 FOR KEY SHARE OF checkpoint FOR SHARE OF head, policy
	`, session.BlockchainID, profile.CheckpointStream,
		session.AllowlistRevision).Scan(&reference)
	if result.Error != nil {
		return nativeObservationReference{}, nativeObservationBlock{},
			fmt.Errorf("lock EVM native observation checkpoint: %w", result.Error)
	}
	if result.RowsAffected != 1 || reference.CheckpointID == uuid.Nil ||
		reference.ConfirmationPolicyID == uuid.Nil {
		return nativeObservationReference{}, nativeObservationBlock{}, ErrCheckpointUnavailable
	}

	var position int64
	var expectedHash string
	switch reference.Mode {
	case models.ConfirmationPolicyModeCount:
		if reference.RequiredCount == nil || *reference.RequiredCount <= 0 ||
			reference.NextPosition < *reference.RequiredCount {
			return nativeObservationReference{}, nativeObservationBlock{}, ErrConfirmationPolicy
		}
		position = reference.NextPosition - *reference.RequiredCount
	case models.ConfirmationPolicyModeSafeTag:
		if reference.SafePosition == nil || reference.SafeHash == nil || *reference.SafePosition < 0 ||
			!common.IsHexHash(*reference.SafeHash) {
			return nativeObservationReference{}, nativeObservationBlock{}, ErrCheckpointUnavailable
		}
		position, expectedHash = *reference.SafePosition, *reference.SafeHash
		if common.HexToHash(expectedHash) == (common.Hash{}) {
			return nativeObservationReference{}, nativeObservationBlock{}, ErrCheckpointUnavailable
		}
	case models.ConfirmationPolicyModeFinalizedTag:
		if reference.FinalizedPosition == nil || reference.FinalizedHash == nil ||
			*reference.FinalizedPosition < 0 || !common.IsHexHash(*reference.FinalizedHash) {
			return nativeObservationReference{}, nativeObservationBlock{}, ErrCheckpointUnavailable
		}
		position, expectedHash = *reference.FinalizedPosition, *reference.FinalizedHash
		if common.HexToHash(expectedHash) == (common.Hash{}) {
			return nativeObservationReference{}, nativeObservationBlock{}, ErrCheckpointUnavailable
		}
	default:
		return nativeObservationReference{}, nativeObservationBlock{}, ErrConfirmationPolicy
	}
	block, err := lockNativeObservationBlock(tx, session.BlockchainID, position, expectedHash)
	if err != nil {
		return nativeObservationReference{}, nativeObservationBlock{}, err
	}
	// The locked checkpoint is the tag authority: chain_blocks rows are not upgraded as those heads advance.
	return reference, block, nil
}

func lockNativeObservationBlock(
	tx *gorm.DB,
	blockchainID uuid.UUID,
	position int64,
	expectedHash string,
) (nativeObservationBlock, error) {
	if blockchainID == uuid.Nil || position < 0 {
		return nativeObservationBlock{}, ErrCheckpointUnavailable
	}
	query := `
		SELECT id, position, block_hash
		  FROM chain_blocks
		 WHERE blockchain_id = ? AND position = ? AND status = 'canonical'`
	args := []any{blockchainID, position}
	// Exact, in the stored spelling: the hash comes from this table or the scanner's checkpoint.
	if expectedHash != "" {
		query += " AND block_hash = ?"
		args = append(args, expectedHash)
	}
	query += " FOR SHARE"
	var block nativeObservationBlock
	result := tx.Raw(query, args...).Scan(&block)
	if result.Error != nil {
		return nativeObservationBlock{}, fmt.Errorf("lock EVM native observation block: %w", result.Error)
	}
	if result.RowsAffected != 1 || block.ID == uuid.Nil || strings.TrimSpace(block.BlockHash) == "" {
		return nativeObservationBlock{}, ErrCheckpointUnavailable
	}
	return block, nil
}

// Whether any of the item's balance observations sits above position; item and position are SQL expressions.
func observedAbove(item, position string) string {
	return `(EXISTS (SELECT 1 FROM evm_sweep_balance_observations AS above
	                  WHERE above.evm_sweep_item_id = ` + item + ` AND above.block_position > ` + position + `)
	      OR EXISTS (SELECT 1 FROM evm_sweep_erc20_balance_observations AS above
	                  WHERE above.evm_sweep_item_id = ` + item + ` AND above.block_position > ` + position + `))`
}

// A rewind inside the count left the item's evidence above the reference: back-pressure until the scanner passes it.
func requireNoEvidenceAboveReference(tx *gorm.DB, itemID uuid.UUID, reference nativeObservationBlock) error {
	var above bool
	if err := tx.Raw(`SELECT `+observedAbove("?", "?"),
		itemID, reference.Position, itemID, reference.Position).Scan(&above).Error; err != nil {
		return fmt.Errorf("read the sweep item's evidence above the reference: %w", err)
	}
	if above {
		return ErrCheckpointUnavailable
	}
	return nil
}

func lockNativeObservationItem(
	tx *gorm.DB,
	session planningSessionRow,
	itemID uuid.UUID,
) (nativeObservationItem, error) {
	profile, _, err := readNetworkProfile(tx, session.BlockchainID)
	if err != nil {
		return nativeObservationItem{}, err
	}
	var item nativeObservationItem
	result := tx.Raw(`
		SELECT item.id AS item_id, item.deposit_wallet_id, deposit.wallet_id,
		       `+profile.custodyAddressColumns()+`,
		       item.derivation_path, asset.decimals,
		       runtime.namespace, runtime.reference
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
		   AND (item.status = 'queued' OR (item.status = 'reserved' AND `+heldItem+`))
		   AND deposit.status = 'active' AND deposit.history_sync_status = 'completed'
		   AND deposit.history_sync_completed_at IS NOT NULL
		   AND asset.standard = 'native' AND asset.amount_model = 'atomic_integer'
		   AND asset.decimals BETWEEN 0 AND 255
		 FOR SHARE OF item, deposit, wallet, metadata, asset, runtime
	`, itemID, session.SessionID,
		session.BlockchainID, session.ChainAssetID).Scan(&item)
	if result.Error != nil {
		return nativeObservationItem{}, fmt.Errorf("lock native sweep observation item: %w", result.Error)
	}
	item.ChainID, err = profile.chainIDFrom(item.Reference)
	if err != nil {
		return nativeObservationItem{}, err
	}
	if result.RowsAffected != 1 || item.ItemID == uuid.Nil || item.WalletID == uuid.Nil ||
		(item.ChainID > 0) != (profile.Namespace == EIP155Profile.Namespace) ||
		!profile.canonicalStoredAddress(item.SourceAddress) {
		return nativeObservationItem{}, ErrNoNativeObservationItem
	}
	candidate := planningCandidate{
		DepositWalletID: item.DepositWalletID, SourceAddress: item.SourceAddress,
		WalletAddress: item.WalletAddress, TreasuryAddress: item.TreasuryAddress,
		DerivationPath: item.DerivationPath,
	}
	if err := validatePlanningCandidate(profile, session, candidate); err != nil {
		return nativeObservationItem{}, err
	}
	return item, nil
}

// A deposit gap an operator credited is the wallet's money as surely as a decoded deposit, so the sweep moves it.
// Binds the wallet row, the asset and the position.
const creditedDepositGaps = `COALESCE((
		    SELECT sum(gap.delta)
		      FROM deposit_gap_incidents AS gap
		      JOIN deposit_wallets AS credited ON credited.id = gap.deposit_wallet_id
		     WHERE credited.wallet_id = ? AND gap.chain_asset_id = ? AND gap.status = 'credited'
		       AND gap.position <= ?), 0)`

func loadConfirmedNativeAtomic(
	tx *gorm.DB,
	session planningSessionRow,
	item nativeObservationItem,
	referencePosition int64,
) (*big.Int, error) {
	// Fold both sides by family: a one-sided fold reads zero and durably skips a funded wallet.
	profile, _, err := readNetworkProfile(tx, session.BlockchainID)
	if err != nil {
		return nil, err
	}
	var raw string
	result := tx.Raw(`
		SELECT (COALESCE(SUM(effect.amount), 0) + `+creditedDepositGaps+`)::text
		  FROM chain_effects AS effect
		  JOIN chain_events AS event
		    ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		  JOIN chain_transactions AS chain_tx
		    ON chain_tx.id = event.chain_transaction_id
		   AND chain_tx.blockchain_id = event.blockchain_id
		 WHERE effect.blockchain_id = ? AND effect.chain_asset_id = ?
		   AND effect.wallet_id = ?
		   AND `+profile.addressExpression("effect.address")+` = ?
		   AND effect.kind IN ('balance_delta','fee')
		   AND event.status = 'canonical'
		   AND event.finality IN ('confirmed','finalized')
		   AND event.block_position <= ?
		   AND chain_tx.state = 'confirmed'
	`, item.WalletID, session.ChainAssetID, referencePosition,
		session.BlockchainID, session.ChainAssetID, item.WalletID,
		profile.comparableAddress(item.SourceAddress), referencePosition).Scan(&raw)
	if result.Error != nil {
		return nil, fmt.Errorf("load confirmed EVM native balance: %w", result.Error)
	}
	amount, err := ledger.ParseExactAmount(raw)
	if err != nil || amount.Cmp(ledger.ExactAmount{}) < 0 {
		return nil, ErrNativeBalanceProjection
	}
	atomic, err := amount.AtomicUnits(uint32(item.Decimals))
	if err != nil || atomic.Sign() < 0 || atomic.BitLen() > 256 {
		return nil, ErrNativeBalanceProjection
	}
	return atomic, nil
}

func sameNativeObservationSession(left, right planningSessionRow) bool {
	return left.SessionID == right.SessionID &&
		left.BlockchainID == right.BlockchainID && left.ChainAssetID == right.ChainAssetID &&
		left.AllowlistRevision == right.AllowlistRevision &&
		left.SweepPolicyDigest == right.SweepPolicyDigest &&
		left.TreasuryAddress == right.TreasuryAddress &&
		left.PlanningCutoffAt.Equal(right.PlanningCutoffAt)
}

func sameNativeObservationItem(item nativeObservationItem, claim nativeObservationClaim) bool {
	return item.ItemID == claim.ItemID && item.DepositWalletID == claim.DepositWalletID &&
		item.WalletID == claim.WalletID && item.SourceAddress == claim.SourceAddress &&
		item.DerivationPath == claim.DerivationPath && item.Decimals == claim.Decimals &&
		item.ChainID == claim.ChainID
}

func sameNativeBalanceObservation(
	observation models.EVMSweepBalanceObservation,
	id uuid.UUID,
	claim nativeObservationClaim,
	currentCheckpointVersion int64,
	nodeBalance *big.Int,
) bool {
	return observation.ID == id && observation.EVMSweepItemID == claim.ItemID &&
		observation.BlockchainID == claim.Session.BlockchainID &&
		observation.CheckpointID == claim.CheckpointID &&
		observation.CheckpointVersion > 0 &&
		observation.CheckpointVersion <= currentCheckpointVersion &&
		observation.ConfirmationPolicyID == claim.ConfirmationPolicyID &&
		observation.ConfirmationPolicyVersion == claim.ConfirmationVersion &&
		observation.BlockID == claim.ReferenceBlockID &&
		observation.BlockPosition == claim.ReferencePosition &&
		observation.BlockHash == claim.ReferenceHash &&
		observation.SourceAddress == claim.SourceAddress &&
		sameReplayFence(observation.EIP155ChainID, claim.ChainID) &&
		validObservationProvider(observation.Provider) &&
		observation.ConfirmedEffectsBalanceAtomic.Cmp(exactAtomic(claim.ConfirmedAtomic)) == 0 &&
		observation.NodeBalanceAtomic.Cmp(exactAtomic(nodeBalance)) == 0 &&
		!observation.ObservedAt.IsZero()
}

func exactAtomic(value *big.Int) ledger.ExactAmount {
	amount, err := ledger.NewExactAmount(value, 0)
	if err != nil {
		panic(err)
	}
	return amount
}

func nativeObservationID(
	itemID, blockID, policyID uuid.UUID,
	policyVersion int64,
) uuid.UUID {
	name := make([]byte, 0, 40)
	name = append(name, blockID[:]...)
	name = append(name, policyID[:]...)
	version := make([]byte, 8)
	binary.BigEndian.PutUint64(version, uint64(policyVersion))
	name = append(name, version...)
	return uuid.NewSHA1(itemID, name)
}

// Must match the literal in the fee_provider CHECKs.
var observationProviderPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

func validObservationProvider(provider string) bool {
	return observationProviderPattern.MatchString(provider)
}

// One-sided: head may exceed confirmed (later deposits) but never fall short; the lane mutex owns spending.
func headBalanceIsConsistent(head, confirmed *big.Int) bool {
	if head == nil || confirmed == nil {
		return false
	}
	if head.Sign() < 0 || confirmed.Sign() < 0 {
		return false
	}
	return head.Cmp(confirmed) >= 0
}

type sweepReferenceNode interface {
	NetworkReference(context.Context) (string, error)
}

type referenceNativeChain[N sweepReferenceNode] struct {
	profile       ProtocolProfile
	validSource   func(string) bool
	balanceAtHead func(N, context.Context, string) (*big.Int, error)
	badRequest    string
	// Keep behindErr separate: a head balance below confirmed is a different fact from a bad node.
	nodeErr, behindErr error
}

// XRPL is deliberately not folded in: it also reads and persists reserve evidence in the same transaction.
func observeReferenceNativeBalance[N sweepReferenceNode](
	ctx context.Context,
	s *Store,
	itemID uuid.UUID,
	network sweepReferenceObservationNetwork[N],
	chain referenceNativeChain[N],
) (models.EVMSweepBalanceObservation, bool, error) {
	if s == nil || s.db == nil || ctx == nil || itemID == uuid.Nil ||
		network.blockchainID == uuid.Nil || nilInterface(network.node) ||
		!validObservationProvider(network.provider) {
		return models.EVMSweepBalanceObservation{}, false, errors.New(chain.badRequest)
	}

	var claim nativeObservationClaim
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		prepared, err := s.prepareNativeObservation(tx, itemID)
		if err != nil {
			return err
		}
		claim = prepared
		return nil
	})
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	// Family checked too: asked about another family's address, a node answers like an unfunded wallet.
	if claim.Session.BlockchainID != network.blockchainID ||
		claim.Namespace != chain.profile.Namespace {
		return models.EVMSweepBalanceObservation{}, false, chain.nodeErr
	}
	if claim.ChainID != 0 {
		return models.EVMSweepBalanceObservation{}, false, chain.nodeErr
	}
	if !chain.validSource(claim.SourceAddress) {
		return models.EVMSweepBalanceObservation{}, false, chain.nodeErr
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
		return models.EVMSweepBalanceObservation{}, false, err
	}

	headBalance, err := chain.balanceAtHead(network.node, ctx, claim.SourceAddress)
	if err != nil {
		return models.EVMSweepBalanceObservation{}, false, err
	}
	if !validObservedAtomic(headBalance) {
		return models.EVMSweepBalanceObservation{}, false, chain.nodeErr
	}
	headBalance = new(big.Int).Set(headBalance)
	// Refuse, never clamp: a lower head balance means the ledger believes in money the chain does not show.
	if !headBalanceIsConsistent(headBalance, claim.ConfirmedAtomic) {
		return models.EVMSweepBalanceObservation{}, false, chain.behindErr
	}

	var observation models.EVMSweepBalanceObservation
	var replayed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		persisted, wasReplay, err := s.persistNativeObservation(
			tx, claim, network.provider, headBalance,
		)
		if err != nil {
			return err
		}
		observation, replayed = persisted, wasReplay
		return nil
	})
	return observation, replayed, err
}
