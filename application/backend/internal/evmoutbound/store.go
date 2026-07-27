package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoWithdrawal           = errors.New("no eligible EVM withdrawal")
	ErrLeaseLost              = errors.New("EVM withdrawal lease lost")
	ErrReconciliationRequired = errors.New("persisted outbound evidence requires reconciliation")
	ErrAttemptsExhausted      = errors.New("EVM withdrawal attempts exhausted")
)

// Store owns only the database transitions before network broadcast.
type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, errors.New("EVM outbound store requires a database")
	}
	return &Store{db: db}, nil
}

// Lease is the monotonic ownership token for one signing attempt.
type Lease struct {
	WithdrawalID uuid.UUID
	Owner        string
	FencingToken int64
	AttemptCount int
	MaxAttempts  int
	AcquiredAt   time.Time
	ExpiresAt    time.Time
}

// Execution contains only immutable, non-secret preparation inputs plus its
// fenced lease. Endpoint credentials and signer key material are never loaded.
type Execution struct {
	Lease Lease

	ProjectID   uuid.UUID
	ProjectSlug string

	BlockchainID       uuid.UUID
	ChainCode          string
	Network            string
	NetworkName        string
	RuntimeNamespace   string
	RuntimeReference   string
	RuntimeActivatedAt time.Time

	ChainAssetID       uuid.UUID
	AssetKey           string
	AssetStandard      models.AssetStandard
	AssetDecimals      uint32
	AssetIdentityJSON  string
	AssetContract      *string
	NativeChainAssetID uuid.UUID
	NativeDecimals     uint32
	AllowlistRevision  int64

	Source             string
	Amount             string
	AmountAtomic       string
	DestinationType    models.WithdrawalDestinationType
	DestinationAddress string
	DestinationTag     *int64
	DestinationMemo    *string
	FeePolicy          models.WithdrawalFeePolicy
	RequestedBy        string

	SignerProfile      string
	DerivationScheme   string
	CoinType           int64
	MainAddress        string
	MainDerivationPath string
	SignerActivatedAt  time.Time
}

type claimedLeaseRow struct {
	WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
	Owner        string    `gorm:"column:lease_owner"`
	Fence        int64     `gorm:"column:lease_fencing_token"`
	Attempt      int       `gorm:"column:attempt_count"`
	MaxAttempts  int       `gorm:"column:max_attempts"`
	AcquiredAt   time.Time `gorm:"column:lease_acquired_at"`
	ExpiresAt    time.Time `gorm:"column:lease_expires_at"`
}

type claimCandidate struct {
	WithdrawalID  uuid.UUID `gorm:"column:withdrawal_id"`
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	SignerAddress string    `gorm:"column:signer_address"`
}

func (row claimedLeaseRow) lease() Lease {
	return Lease{
		WithdrawalID: row.WithdrawalID, Owner: row.Owner, FencingToken: row.Fence,
		AttemptCount: row.Attempt, MaxAttempts: row.MaxAttempts,
		AcquiredAt: row.AcquiredAt.UTC(), ExpiresAt: row.ExpiresAt.UTC(),
	}
}

// Claim leases one ready EVM withdrawal using PostgreSQL time and row locking.
// Expired signing rows are intentionally excluded: they require a separate
// reconciliation path and can never be turned back into ordinary signing work.
func (s *Store) Claim(ctx context.Context, owner string, leaseDuration time.Duration) (*Execution, error) {
	return s.claim(ctx, owner, leaseDuration, nil)
}

// ClaimForNetworks limits selection to the exact runtime networks owned by the
// caller. An empty allowlist is invalid; it must never mean "all networks".
func (s *Store) ClaimForNetworks(
	ctx context.Context,
	owner string,
	leaseDuration time.Duration,
	networkIDs []uuid.UUID,
) (*Execution, error) {
	if len(networkIDs) == 0 {
		return nil, errors.New("EVM withdrawal network allowlist is required")
	}
	allowed := make([]uuid.UUID, 0, len(networkIDs))
	seen := make(map[uuid.UUID]struct{}, len(networkIDs))
	for _, networkID := range networkIDs {
		if networkID == uuid.Nil {
			return nil, errors.New("invalid EVM withdrawal network allowlist")
		}
		if _, duplicate := seen[networkID]; duplicate {
			continue
		}
		seen[networkID] = struct{}{}
		allowed = append(allowed, networkID)
	}
	return s.claim(ctx, owner, leaseDuration, allowed)
}

func (s *Store) claim(
	ctx context.Context,
	owner string,
	leaseDuration time.Duration,
	networkIDs []uuid.UUID,
) (*Execution, error) {
	owner = strings.TrimSpace(owner)
	leaseMicros := leaseDuration.Microseconds()
	if owner == "" || len(owner) > 255 || leaseMicros <= 0 {
		return nil, errors.New("invalid EVM withdrawal lease claim")
	}
	allNetworks := len(networkIDs) == 0
	if allNetworks {
		// Keep the SQL shape identical for the compatibility Claim path without
		// relying on GORM's empty-slice expansion.
		networkIDs = []uuid.UUID{uuid.Nil}
	}

	var execution Execution
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate claimCandidate
		result := tx.Raw(`
			WITH db_time AS MATERIALIZED (
				SELECT clock_timestamp() AS now
			), candidate AS (
				SELECT withdrawal.id AS withdrawal_id,
				       withdrawal.blockchain_id,
				       lower(signer.main_address) AS signer_address
				  FROM withdrawals AS withdrawal
				  JOIN projects AS project
				    ON project.id = withdrawal.project_id
				   AND project.status = 'active'
				  JOIN blockchains AS blockchain
				    ON blockchain.id = withdrawal.blockchain_id
				  JOIN chains AS chain
				    ON chain.id = blockchain.chain_id
				   AND chain.is_active
				  JOIN chain_assets AS asset
				    ON asset.id = withdrawal.chain_asset_id
				   AND asset.blockchain_id = withdrawal.blockchain_id
				  JOIN chain_asset_states AS asset_state
				    ON asset_state.chain_asset_id = asset.id
				   AND asset_state.blockchain_id = asset.blockchain_id
				  JOIN chain_assets AS native_asset
				    ON native_asset.blockchain_id = withdrawal.blockchain_id
				   AND native_asset.coin_id = chain.native_coin_id
				   AND native_asset.standard = 'native'
				  JOIN chain_asset_states AS native_state
				    ON native_state.chain_asset_id = native_asset.id
				   AND native_state.blockchain_id = native_asset.blockchain_id
				  JOIN chain_runtime_identities AS runtime
				    ON runtime.blockchain_id = withdrawal.blockchain_id
				  JOIN chain_signer_bindings AS signer
				    ON signer.blockchain_id = withdrawal.blockchain_id
				  JOIN chain_sync_checkpoints AS checkpoint
				    ON checkpoint.blockchain_id = withdrawal.blockchain_id
				   AND checkpoint.stream = 'live:evm:canonical:v1'
				   AND checkpoint.allowlist_revision = withdrawal.allowlist_revision
				   AND checkpoint.version > 0
				   AND checkpoint.next_position > 0
				   AND checkpoint.last_block_id IS NOT NULL
				   AND checkpoint.last_block_hash IS NOT NULL
				   AND btrim(checkpoint.last_block_hash) <> ''
				   AND checkpoint.node_heads_observed_at IS NOT NULL
				   AND checkpoint.last_successful_scan_at IS NOT NULL
				   AND checkpoint.scanner_stale IS FALSE
				   AND checkpoint.scanner_lag = 0
				   AND checkpoint.halted_at IS NULL
				   AND checkpoint.halt_reason IS NULL
				   AND checkpoint.last_error IS NULL
				 CROSS JOIN db_time
				 WHERE withdrawal.status = 'queued'
				   AND (? OR withdrawal.blockchain_id IN ?)
				   AND withdrawal.next_attempt_at <= db_time.now
				   AND withdrawal.attempt_count < withdrawal.max_attempts
				   AND withdrawal.destination_type = 'address'
				   AND withdrawal.destination_tag IS NULL
				   AND withdrawal.destination_memo IS NULL
				   AND asset_state.state = 'active'
				   AND asset_state.withdraw_enabled
				   AND asset_state.allowlist_revision = withdrawal.allowlist_revision
				   AND withdrawal.allowlist_revision = (
					SELECT revision.revision
					  FROM asset_allowlist_revisions AS revision
					 WHERE revision.blockchain_id = withdrawal.blockchain_id
					   AND revision.activated_at <= db_time.now
					 ORDER BY revision.revision DESC
					 LIMIT 1
				   )
				   AND asset.standard IN ('native', 'evm_erc20')
				   AND asset.amount_model = 'atomic_integer'
				   AND asset.decimals IS NOT NULL
				   AND native_state.state = 'active'
				   AND native_state.withdraw_enabled
				   AND native_state.allowlist_revision = withdrawal.allowlist_revision
				   AND native_asset.amount_model = 'atomic_integer'
				   AND native_asset.decimals IS NOT NULL
				   AND runtime.namespace = 'eip155'
				   AND runtime.reference ~ '^[1-9][0-9]*$'
				   AND runtime.activated_at <= db_time.now
				   AND signer.activated_at <= db_time.now
				   AND lower(signer.main_address) ~ '^0x[0-9a-f]{40}$'
				   AND lower(signer.main_address) <> '0x0000000000000000000000000000000000000000'
				   AND (
					chain.code IN ('ethereum', 'bsc') OR
					(chain.code = 'evm-' || runtime.reference AND chain.code ~ '^evm-[1-9][0-9]*$')
				   )
				   AND NOT EXISTS (
					SELECT 1
					  FROM withdrawals AS signing_withdrawal
					 WHERE signing_withdrawal.blockchain_id = withdrawal.blockchain_id
					   AND signing_withdrawal.status = 'signing'
				   )
				   AND NOT EXISTS (
					SELECT 1
					  FROM evm_account_nonce_states AS nonce_state
					  JOIN evm_nonce_allocations AS allocation
					    ON allocation.nonce_state_id = nonce_state.id
					 WHERE nonce_state.blockchain_id = withdrawal.blockchain_id
					   AND nonce_state.address = lower(signer.main_address)
					   AND allocation.status IN (
						'allocated', 'signed', 'broadcast', 'reconciliation_required'
					   )
				   )
				   AND NOT EXISTS (
					SELECT 1
					  FROM active_evm_address_lanes AS lane
					 WHERE lane.blockchain_id = withdrawal.blockchain_id
					   AND lane.address = lower(signer.main_address)
				   )
				   AND NOT EXISTS (
					SELECT 1 FROM signed_transaction_intents AS intent
					 WHERE intent.withdrawal_id = withdrawal.id
				   )
				   AND NOT EXISTS (
					SELECT 1 FROM evm_nonce_allocations AS allocation
					 WHERE allocation.withdrawal_id = withdrawal.id
				   )
				   AND NOT EXISTS (
					SELECT 1 FROM withdrawal_reservations AS reservation
					 WHERE reservation.withdrawal_id = withdrawal.id
					   AND reservation.status = 'active'
				   )
				 ORDER BY withdrawal.next_attempt_at, withdrawal.created_at, withdrawal.id
				 FOR UPDATE OF withdrawal SKIP LOCKED
				 FOR SHARE OF checkpoint
				 LIMIT 1
			)
			SELECT withdrawal_id, blockchain_id, signer_address FROM candidate
		`, allNetworks, networkIDs).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("select EVM withdrawal claim candidate: %w", result.Error)
		}
		if result.RowsAffected != 1 || candidate.WithdrawalID == uuid.Nil ||
			candidate.BlockchainID == uuid.Nil || !canonicalLowerAddress(candidate.SignerAddress) {
			return ErrNoWithdrawal
		}

		laneKey := "evm-outbound-lane:" + candidate.BlockchainID.String() + ":" + candidate.SignerAddress
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", laneKey).Error; err != nil {
			return fmt.Errorf("lock EVM outbound signer lane: %w", err)
		}

		var claimed claimedLeaseRow
		result = tx.Raw(`
			WITH db_time AS MATERIALIZED (
				SELECT clock_timestamp() AS now
			)
			UPDATE withdrawals AS withdrawal
			   SET status = 'signing',
			       attempt_count = withdrawal.attempt_count + 1,
			       next_attempt_at = NULL,
			       last_attempt_at = db_time.now,
			       lease_owner = ?,
			       lease_acquired_at = db_time.now,
			       lease_expires_at = db_time.now + (? * INTERVAL '1 microsecond'),
			       lease_fencing_token = withdrawal.lease_fencing_token + 1,
			       updated_at = db_time.now
			  FROM db_time
			 WHERE withdrawal.id = ?
			   AND withdrawal.blockchain_id = ?
			   AND withdrawal.status = 'queued'
			   AND withdrawal.next_attempt_at <= db_time.now
			   AND withdrawal.attempt_count < withdrawal.max_attempts
			   AND EXISTS (
				SELECT 1
				  FROM chain_sync_checkpoints AS checkpoint
				 WHERE checkpoint.blockchain_id = withdrawal.blockchain_id
				   AND checkpoint.stream = 'live:evm:canonical:v1'
				   AND checkpoint.allowlist_revision = withdrawal.allowlist_revision
				   AND checkpoint.version > 0
				   AND checkpoint.next_position > 0
				   AND checkpoint.last_block_id IS NOT NULL
				   AND checkpoint.last_block_hash IS NOT NULL
				   AND btrim(checkpoint.last_block_hash) <> ''
				   AND checkpoint.node_heads_observed_at IS NOT NULL
				   AND checkpoint.last_successful_scan_at IS NOT NULL
				   AND checkpoint.scanner_stale IS FALSE
				   AND checkpoint.scanner_lag = 0
				   AND checkpoint.halted_at IS NULL
				   AND checkpoint.halt_reason IS NULL
				   AND checkpoint.last_error IS NULL
			   )
			   AND NOT EXISTS (
				SELECT 1
				  FROM withdrawals AS signing_withdrawal
				 WHERE signing_withdrawal.blockchain_id = withdrawal.blockchain_id
				   AND signing_withdrawal.status = 'signing'
				   AND signing_withdrawal.id <> withdrawal.id
			   )
			   AND NOT EXISTS (
				SELECT 1
				  FROM evm_nonce_allocations AS allocation
				 WHERE allocation.blockchain_id = withdrawal.blockchain_id
				   AND allocation.address = ?
				   AND allocation.status IN (
					'allocated', 'signed', 'broadcast', 'reconciliation_required'
				   )
			   )
			   AND NOT EXISTS (
				SELECT 1
				  FROM active_evm_address_lanes AS lane
				 WHERE lane.blockchain_id = withdrawal.blockchain_id
				   AND lane.address = ?
			   )
			 RETURNING withdrawal.id AS withdrawal_id,
			           withdrawal.lease_owner,
			           withdrawal.lease_fencing_token,
			           withdrawal.attempt_count,
			           withdrawal.max_attempts,
			           withdrawal.lease_acquired_at,
			           withdrawal.lease_expires_at
		`, owner, leaseMicros, candidate.WithdrawalID, candidate.BlockchainID,
			candidate.SignerAddress, candidate.SignerAddress).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim EVM withdrawal: %w", result.Error)
		}
		if result.RowsAffected != 1 || claimed.WithdrawalID == uuid.Nil {
			return ErrNoWithdrawal
		}

		loaded, err := loadExecution(tx, claimed.lease())
		if err != nil {
			return err
		}
		execution = loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &execution, nil
}

type executionRow struct {
	ProjectID          uuid.UUID `gorm:"column:project_id"`
	ProjectSlug        string    `gorm:"column:project_slug"`
	BlockchainID       uuid.UUID `gorm:"column:blockchain_id"`
	ChainCode          string    `gorm:"column:chain_code"`
	Network            string    `gorm:"column:network"`
	NetworkName        string    `gorm:"column:network_name"`
	RuntimeNamespace   string    `gorm:"column:runtime_namespace"`
	RuntimeReference   string    `gorm:"column:runtime_reference"`
	RuntimeActivatedAt time.Time `gorm:"column:runtime_activated_at"`
	ChainAssetID       uuid.UUID `gorm:"column:chain_asset_id"`
	AssetKey           string    `gorm:"column:asset_key"`
	AssetStandard      string    `gorm:"column:asset_standard"`
	AssetDecimals      int       `gorm:"column:asset_decimals"`
	AssetIdentityJSON  string    `gorm:"column:asset_identity_json"`
	AssetContract      *string   `gorm:"column:asset_contract"`
	NativeAssetID      uuid.UUID `gorm:"column:native_asset_id"`
	NativeDecimals     int       `gorm:"column:native_decimals"`
	AllowlistRevision  int64     `gorm:"column:allowlist_revision"`
	Source             string    `gorm:"column:source"`
	Amount             string    `gorm:"column:amount"`
	DestinationType    string    `gorm:"column:destination_type"`
	DestinationAddress string    `gorm:"column:destination_address"`
	DestinationTag     *int64    `gorm:"column:destination_tag"`
	DestinationMemo    *string   `gorm:"column:destination_memo"`
	FeePolicy          string    `gorm:"column:fee_policy"`
	RequestedBy        string    `gorm:"column:requested_by"`
	SignerProfile      string    `gorm:"column:signer_profile"`
	DerivationScheme   string    `gorm:"column:derivation_scheme"`
	CoinType           int64     `gorm:"column:coin_type"`
	MainAddress        string    `gorm:"column:main_address"`
	MainDerivationPath string    `gorm:"column:main_derivation_path"`
	SignerActivatedAt  time.Time `gorm:"column:signer_activated_at"`
}

func loadExecution(tx *gorm.DB, lease Lease) (Execution, error) {
	var row executionRow
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (
			SELECT clock_timestamp() AS now
		)
		SELECT withdrawal.project_id,
		       project.slug AS project_slug,
		       withdrawal.blockchain_id,
		       chain.code AS chain_code,
		       blockchain.network,
		       blockchain.name AS network_name,
		       runtime.namespace AS runtime_namespace,
		       runtime.reference AS runtime_reference,
		       runtime.activated_at AS runtime_activated_at,
		       withdrawal.chain_asset_id,
		       asset.asset_key,
		       asset.standard AS asset_standard,
		       asset.decimals AS asset_decimals,
		       asset.identity::text AS asset_identity_json,
		       CASE WHEN asset.standard = 'evm_erc20'
		            THEN asset.identity ->> 'contract_address'
		            ELSE NULL
		       END AS asset_contract,
		       native_asset.id AS native_asset_id,
		       native_asset.decimals AS native_decimals,
		       withdrawal.allowlist_revision,
		       withdrawal.source,
		       withdrawal.raw_amount AS amount,
		       withdrawal.destination_type,
		       withdrawal.destination_address,
		       withdrawal.destination_tag,
		       withdrawal.destination_memo,
		       withdrawal.fee_policy,
		       withdrawal.requested_by,
		       signer.signer_profile,
		       signer.derivation_scheme,
		       signer.coin_type,
		       lower(signer.main_address) AS main_address,
		       signer.main_derivation_path,
		       signer.activated_at AS signer_activated_at
		  FROM withdrawals AS withdrawal
		  JOIN projects AS project ON project.id = withdrawal.project_id
		  JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain ON chain.id = blockchain.chain_id
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id
		   AND asset.blockchain_id = withdrawal.blockchain_id
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.blockchain_id = asset.blockchain_id
		  JOIN chain_assets AS native_asset
		    ON native_asset.blockchain_id = withdrawal.blockchain_id
		   AND native_asset.coin_id = chain.native_coin_id
		   AND native_asset.standard = 'native'
		  JOIN chain_asset_states AS native_state
		    ON native_state.chain_asset_id = native_asset.id
		   AND native_state.blockchain_id = native_asset.blockchain_id
		  JOIN chain_runtime_identities AS runtime
		    ON runtime.blockchain_id = withdrawal.blockchain_id
		  JOIN chain_signer_bindings AS signer
		    ON signer.blockchain_id = withdrawal.blockchain_id
		 CROSS JOIN db_time
		 WHERE withdrawal.id = ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_owner = ?
		   AND withdrawal.lease_fencing_token = ?
		   AND withdrawal.lease_expires_at > db_time.now
		   AND project.status = 'active'
		   AND chain.is_active
		   AND asset_state.state = 'active'
		   AND asset_state.withdraw_enabled
		   AND asset_state.allowlist_revision = withdrawal.allowlist_revision
		   AND native_state.state = 'active'
		   AND native_state.withdraw_enabled
		   AND native_state.allowlist_revision = withdrawal.allowlist_revision
		   AND withdrawal.allowlist_revision = (
			SELECT revision.revision
			  FROM asset_allowlist_revisions AS revision
			 WHERE revision.blockchain_id = withdrawal.blockchain_id
			   AND revision.activated_at <= db_time.now
			 ORDER BY revision.revision DESC
			 LIMIT 1
		   )
		   AND runtime.activated_at <= db_time.now
		   AND signer.activated_at <= db_time.now
	`, lease.WithdrawalID, lease.Owner, lease.FencingToken).Scan(&row)
	if result.Error != nil {
		return Execution{}, fmt.Errorf("load EVM withdrawal execution input: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.ProjectID == uuid.Nil {
		return Execution{}, ErrLeaseLost
	}
	return row.execution(lease)
}

func (row executionRow) execution(lease Lease) (Execution, error) {
	if row.AssetDecimals < 0 || row.AssetDecimals > 255 || row.NativeDecimals < 0 || row.NativeDecimals > 255 {
		return Execution{}, errors.New("EVM withdrawal asset decimals are invalid")
	}
	chainID, err := strconv.ParseInt(row.RuntimeReference, 10, 64)
	if err != nil || chainID <= 0 || strconv.FormatInt(chainID, 10) != row.RuntimeReference {
		return Execution{}, errors.New("EVM withdrawal runtime identity is invalid")
	}
	amount, err := ledger.ParseExactAmount(row.Amount)
	if err != nil {
		return Execution{}, fmt.Errorf("parse EVM withdrawal amount: %w", err)
	}
	atomic, err := amount.AtomicUnits(uint32(row.AssetDecimals))
	if err != nil || atomic.Sign() <= 0 || atomic.BitLen() > 256 {
		return Execution{}, errors.New("EVM withdrawal amount is not a positive uint256 atomic value")
	}
	if err := validateCanonicalDestination(row.DestinationAddress); err != nil {
		return Execution{}, err
	}
	if !canonicalLowerAddress(row.MainAddress) {
		return Execution{}, errors.New("EVM withdrawal signer binding address is invalid")
	}
	standard := models.AssetStandard(row.AssetStandard)
	switch standard {
	case models.AssetStandardNative:
		if row.AssetContract != nil {
			return Execution{}, errors.New("native EVM withdrawal unexpectedly has a contract")
		}
	case models.AssetStandardEVMERC20:
		if row.AssetContract == nil || !canonicalLowerAddress(*row.AssetContract) {
			return Execution{}, errors.New("ERC-20 withdrawal contract is invalid")
		}
	default:
		return Execution{}, errors.New("unsupported EVM withdrawal asset standard")
	}

	return Execution{
		Lease:     lease,
		ProjectID: row.ProjectID, ProjectSlug: row.ProjectSlug,
		BlockchainID: row.BlockchainID, ChainCode: row.ChainCode,
		Network: row.Network, NetworkName: row.NetworkName,
		RuntimeNamespace: row.RuntimeNamespace, RuntimeReference: row.RuntimeReference,
		RuntimeActivatedAt: row.RuntimeActivatedAt.UTC(),
		ChainAssetID:       row.ChainAssetID, AssetKey: row.AssetKey,
		AssetStandard: standard, AssetDecimals: uint32(row.AssetDecimals),
		AssetIdentityJSON: row.AssetIdentityJSON, AssetContract: row.AssetContract,
		NativeChainAssetID: row.NativeAssetID, NativeDecimals: uint32(row.NativeDecimals),
		AllowlistRevision: row.AllowlistRevision,
		Source:            row.Source, Amount: amount.String(), AmountAtomic: atomic.String(),
		DestinationType:    models.WithdrawalDestinationType(row.DestinationType),
		DestinationAddress: row.DestinationAddress, DestinationTag: row.DestinationTag,
		DestinationMemo: row.DestinationMemo, FeePolicy: models.WithdrawalFeePolicy(row.FeePolicy),
		RequestedBy:   row.RequestedBy,
		SignerProfile: row.SignerProfile, DerivationScheme: row.DerivationScheme,
		CoinType: row.CoinType, MainAddress: row.MainAddress,
		MainDerivationPath: row.MainDerivationPath, SignerActivatedAt: row.SignerActivatedAt.UTC(),
	}, nil
}

func validateCanonicalDestination(value string) error {
	if len(value) != 42 || !strings.HasPrefix(value, "0x") || !common.IsHexAddress(value) {
		return errors.New("EVM withdrawal destination is invalid")
	}
	address := common.HexToAddress(value)
	if address == (common.Address{}) || address.Hex() != value {
		return errors.New("EVM withdrawal destination is not canonical EIP-55")
	}
	return nil
}

func canonicalLowerAddress(value string) bool {
	if len(value) != 42 || !strings.HasPrefix(value, "0x") || !common.IsHexAddress(value) {
		return false
	}
	address := common.HexToAddress(value)
	return address != (common.Address{}) && strings.ToLower(address.Hex()) == value
}

// Renew extends a live lease using database time. It never shortens an
// existing lease and returns the authoritative expiry chosen by PostgreSQL.
func (s *Store) Renew(ctx context.Context, lease Lease, leaseDuration time.Duration) (Lease, error) {
	if err := validateLease(lease); err != nil {
		return Lease{}, err
	}
	leaseMicros := leaseDuration.Microseconds()
	if leaseMicros <= 0 {
		return Lease{}, errors.New("EVM withdrawal lease renewal must be positive")
	}
	var renewed claimedLeaseRow
	result := s.db.WithContext(ctx).Raw(`
		UPDATE withdrawals
		   SET lease_expires_at = GREATEST(
		           lease_expires_at,
		           clock_timestamp() + (? * INTERVAL '1 microsecond')
		       ),
		       updated_at = clock_timestamp()
		 WHERE id = ?
		   AND status = 'signing'
		   AND lease_owner = ?
		   AND lease_fencing_token = ?
		   AND lease_expires_at > clock_timestamp()
		 RETURNING id AS withdrawal_id, lease_owner, lease_fencing_token,
		           attempt_count, max_attempts, lease_acquired_at, lease_expires_at
	`, leaseMicros, lease.WithdrawalID, lease.Owner, lease.FencingToken).Scan(&renewed)
	if result.Error != nil {
		return Lease{}, fmt.Errorf("renew EVM withdrawal lease: %w", result.Error)
	}
	if result.RowsAffected != 1 || renewed.WithdrawalID == uuid.Nil {
		return Lease{}, ErrLeaseLost
	}
	return renewed.lease(), nil
}

// RetryPreBroadcast returns an early preparation failure to the queue. Any
// persisted reservation, nonce, signed bytes, or broadcast attempt blocks this
// transition because v1 cannot safely discard that evidence.
func (s *Store) RetryPreBroadcast(ctx context.Context, lease Lease, delay time.Duration, safeErrorCode string) error {
	if err := validateLease(lease); err != nil {
		return err
	}
	if delay < 0 || !validSafeCode(safeErrorCode) {
		return errors.New("invalid EVM withdrawal retry result")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, err := lockPreBroadcast(tx, lease)
		if err != nil {
			return err
		}
		if state.AttemptCount >= state.MaxAttempts {
			return ErrAttemptsExhausted
		}
		result := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'queued',
			       next_attempt_at = clock_timestamp() + (? * INTERVAL '1 microsecond'),
			       lease_owner = NULL,
			       lease_acquired_at = NULL,
			       lease_expires_at = NULL,
			       last_error = ?,
			       last_error_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing'
			   AND lease_owner = ? AND lease_fencing_token = ?
			   AND lease_expires_at > clock_timestamp()
		`, delay.Microseconds(), safeErrorCode, lease.WithdrawalID, lease.Owner, lease.FencingToken)
		if result.Error != nil {
			return fmt.Errorf("retry EVM withdrawal before broadcast: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		return nil
	})
}

// FailPreBroadcast terminally rejects an early preparation failure. The public
// code and message must already be safe to expose.
func (s *Store) FailPreBroadcast(ctx context.Context, lease Lease, safeCode, safeMessage string) error {
	if err := validateLease(lease); err != nil {
		return err
	}
	safeMessage = strings.TrimSpace(safeMessage)
	if !validSafeCode(safeCode) || safeMessage == "" || len(safeMessage) > 500 {
		return errors.New("invalid EVM withdrawal failure result")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := lockPreBroadcast(tx, lease); err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'failed',
			       lease_owner = NULL,
			       lease_acquired_at = NULL,
			       lease_expires_at = NULL,
			       last_error = ?,
			       last_error_at = clock_timestamp(),
			       failure_code = ?,
			       failure_message = ?,
			       failure_retryable = false,
			       completed_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing'
			   AND lease_owner = ? AND lease_fencing_token = ?
			   AND lease_expires_at > clock_timestamp()
		`, safeCode, safeCode, safeMessage, lease.WithdrawalID, lease.Owner, lease.FencingToken)
		if result.Error != nil {
			return fmt.Errorf("fail EVM withdrawal before broadcast: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrLeaseLost
		}
		return nil
	})
}

type lockedWithdrawal struct {
	Status       string    `gorm:"column:status"`
	LeaseOwner   string    `gorm:"column:lease_owner"`
	Fence        int64     `gorm:"column:lease_fencing_token"`
	LeaseExpires time.Time `gorm:"column:lease_expires_at"`
	AttemptCount int       `gorm:"column:attempt_count"`
	MaxAttempts  int       `gorm:"column:max_attempts"`
}

func lockPreBroadcast(tx *gorm.DB, lease Lease) (lockedWithdrawal, error) {
	var state lockedWithdrawal
	result := tx.Raw(`
		SELECT status, lease_owner, lease_fencing_token, lease_expires_at,
		       attempt_count, max_attempts
		  FROM withdrawals
		 WHERE id = ?
		 FOR UPDATE
	`, lease.WithdrawalID).Scan(&state)
	if result.Error != nil {
		return lockedWithdrawal{}, fmt.Errorf("lock EVM withdrawal before broadcast: %w", result.Error)
	}
	if result.RowsAffected != 1 || state.Status != "signing" || state.LeaseOwner != lease.Owner ||
		state.Fence != lease.FencingToken {
		return lockedWithdrawal{}, ErrLeaseLost
	}
	var live bool
	if err := tx.Raw("SELECT ?::timestamptz > clock_timestamp()", state.LeaseExpires).Scan(&live).Error; err != nil {
		return lockedWithdrawal{}, fmt.Errorf("check EVM withdrawal lease time: %w", err)
	}
	if !live {
		return lockedWithdrawal{}, ErrLeaseLost
	}

	var evidence bool
	if err := tx.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM signed_transaction_intents WHERE withdrawal_id = ?
		) OR EXISTS (
			SELECT 1 FROM outbound_broadcast_attempts WHERE withdrawal_id = ?
		) OR EXISTS (
			SELECT 1 FROM evm_nonce_allocations WHERE withdrawal_id = ?
		) OR EXISTS (
			SELECT 1 FROM withdrawal_reservations
			 WHERE withdrawal_id = ? AND status = 'active'
		)
	`, lease.WithdrawalID, lease.WithdrawalID, lease.WithdrawalID, lease.WithdrawalID).Scan(&evidence).Error; err != nil {
		return lockedWithdrawal{}, fmt.Errorf("inspect EVM withdrawal execution evidence: %w", err)
	}
	if evidence {
		return lockedWithdrawal{}, ErrReconciliationRequired
	}
	return state, nil
}

func validateLease(lease Lease) error {
	if lease.WithdrawalID == uuid.Nil || strings.TrimSpace(lease.Owner) == "" ||
		lease.Owner != strings.TrimSpace(lease.Owner) || len(lease.Owner) > 255 || lease.FencingToken <= 0 {
		return errors.New("invalid EVM withdrawal lease")
	}
	return nil
}

func validSafeCode(value string) bool {
	return safeCodePattern.MatchString(value)
}

var safeCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,99}$`)
