package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	maxPlanningPageSize       = 1000
	maxPlanningLeaseDuration  = 5 * time.Minute
	planningPolicyDriftCode   = "planning_policy_drift"
	planningAttemptsLimitCode = "planning_attempts_exhausted"
)

// Store owns durable sweep planning control and immutable observation/leg
// evidence. It never loads signer material, allocates a nonce, or sends.
type Store struct {
	db       *gorm.DB
	policies PolicySet
	// balanceSkipQuietPeriod overrides the default; see the constant.
	balanceSkipQuietPeriod time.Duration
}

// StoreOption tunes a Store at construction.
type StoreOption func(*Store)

// WithBalanceSkipQuietPeriod sets how long a wallet's balance skip keeps it
// out of planning while the ledger is quiet for it. Tests shorten it; a
// non-positive value keeps the default.
func WithBalanceSkipQuietPeriod(period time.Duration) StoreOption {
	return func(store *Store) {
		if period > 0 {
			store.balanceSkipQuietPeriod = period
		}
	}
}

func NewStore(db *gorm.DB, policies PolicySet, options ...StoreOption) (*Store, error) {
	if db == nil {
		return nil, errors.New("EVM sweep store requires a database")
	}
	store := &Store{db: db, policies: policies, balanceSkipQuietPeriod: balanceSkipQuietPeriod}
	for _, option := range options {
		option(store)
	}
	return store, nil
}

// requireOneRow reports the outcome of a guarded single-row write: a driver
// error is wrapped with what the statement was doing, and any row count other
// than one means the WHERE clause no longer matched — someone else moved the
// row first — which is the caller's conflict sentinel, never a bare error.
func requireOneRow(result *gorm.DB, doing string, conflict error) error {
	if result.Error != nil {
		return fmt.Errorf("%s: %w", doing, result.Error)
	}
	if result.RowsAffected != 1 {
		return conflict
	}
	return nil
}

// QueueSession validates mutable chain policy and pins its database-owned
// revision, signer treasury, and cutoff in one transaction. Replaying the same
// project-scoped request token returns the original command.
func (s *Store) QueueSession(
	ctx context.Context,
	request QueueSessionRequest,
) (models.EVMSweepSession, error) {
	request.CreatedBy = strings.TrimSpace(request.CreatedBy)
	if request.ProjectID == uuid.Nil || request.BlockchainID == uuid.Nil ||
		request.ChainAssetID == uuid.Nil || request.RequestToken == uuid.Nil ||
		request.CreatedBy == "" || len(request.CreatedBy) > 255 {
		return models.EVMSweepSession{}, errors.New("invalid EVM sweep session request")
	}

	var queued models.EVMSweepSession
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Downgrade locks sweep tables before mutable chain policy; take the same
		// table first so queueing cannot invert that order.
		if err := tx.Exec("LOCK TABLE evm_sweep_sessions IN ROW EXCLUSIVE MODE").Error; err != nil {
			return fmt.Errorf("lock EVM sweep session queue: %w", err)
		}
		existing, found, err := loadSessionByRequest(tx, request.ProjectID, request.RequestToken)
		if err != nil {
			return err
		}
		if found {
			if !sameSessionRequest(existing, request) {
				return ErrSessionConflict
			}
			queued = existing
			return nil
		}

		var policy struct {
			NetworkIdentity
			DatabaseTime time.Time `gorm:"column:database_time"`
		}
		result := tx.Raw(`
			WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
			SELECT asset_state.allowlist_revision,
			       db_time.now AS database_time,
			       `+networkIdentityColumns+`,
			       asset.asset_key, asset.standard, asset.decimals
			  FROM projects AS project
			  JOIN blockchains AS blockchain ON blockchain.id = ?
			  JOIN chains AS chain ON chain.id = blockchain.chain_id AND chain.is_active
			  JOIN chain_assets AS asset
			    ON asset.id = ? AND asset.blockchain_id = blockchain.id
			  JOIN chain_asset_states AS asset_state
			    ON asset_state.chain_asset_id = asset.id
			   AND asset_state.blockchain_id = asset.blockchain_id
			  JOIN chain_assets AS native_asset
			    ON native_asset.blockchain_id = blockchain.id
			   AND native_asset.coin_id = chain.native_coin_id
			   AND native_asset.standard = 'native'
			  JOIN chain_asset_states AS native_state
			    ON native_state.chain_asset_id = native_asset.id
			   AND native_state.blockchain_id = native_asset.blockchain_id
			  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = blockchain.id
			  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = blockchain.id
			  JOIN chain_sync_checkpoints AS checkpoint
			    ON checkpoint.blockchain_id = blockchain.id
			   AND checkpoint.allowlist_revision = asset_state.allowlist_revision
			   AND checkpoint.version > 0 AND checkpoint.next_position > 0
			   AND checkpoint.last_block_id IS NOT NULL
			   AND checkpoint.last_block_hash IS NOT NULL
			   AND btrim(checkpoint.last_block_hash) <> ''
			   AND checkpoint.node_heads_observed_at IS NOT NULL
			   AND checkpoint.last_successful_scan_at IS NOT NULL
			   AND checkpoint.scanner_stale IS FALSE AND checkpoint.scanner_lag = 0
			   AND checkpoint.halted_at IS NULL AND checkpoint.halt_reason IS NULL
			   AND checkpoint.last_error IS NULL
			 CROSS JOIN db_time
				 WHERE project.id = ? AND project.status = 'active'
				   AND asset.amount_model = 'atomic_integer' AND asset.decimals IS NOT NULL
				   AND asset_state.state = 'active' AND asset_state.sweep_enabled
				   AND asset_state.allowlist_revision = (
				       SELECT revision.revision
				         FROM asset_allowlist_revisions AS revision
				        WHERE revision.blockchain_id = blockchain.id
				          AND revision.activated_at <= db_time.now
				        ORDER BY revision.revision DESC
				        LIMIT 1
				   )
				   AND native_state.state = 'active' AND native_state.sweep_enabled
				   AND native_state.allowlist_revision = asset_state.allowlist_revision
				   AND native_asset.amount_model = 'atomic_integer' AND native_asset.decimals IS NOT NULL
				   AND runtime.activated_at <= db_time.now AND signer.activated_at <= db_time.now
			 FOR SHARE OF project, blockchain, chain, asset, asset_state, native_asset,
			              native_state, runtime, signer, checkpoint
			`, request.BlockchainID, request.ChainAssetID, request.ProjectID).Scan(&policy)
		if result.Error != nil {
			return fmt.Errorf("validate queued sweep policy: %w", result.Error)
		}
		if result.RowsAffected != 1 || policy.AllowlistRevision <= 0 ||
			policy.DatabaseTime.IsZero() {
			return ErrPolicyDrift
		}
		// Family, shapes, treasury, sweepability and deployment policy are
		// checked here so the failing condition is named.
		_, _, policyDigest, treasuryAddress, err := policy.resolvePolicy(s.policies)
		if err != nil {
			return err
		}

		candidate := models.EVMSweepSession{
			ID: uuid.New(), ProjectID: request.ProjectID, BlockchainID: request.BlockchainID,
			ChainAssetID: request.ChainAssetID, RequestToken: request.RequestToken,
			AllowlistRevision: policy.AllowlistRevision, SweepPolicyDigest: policyDigest,
			TreasuryAddress: treasuryAddress, PlanningCutoffAt: policy.DatabaseTime.UTC(),
			Status: models.EVMSweepSessionStatusQueued, MaxAttempts: 20,
			CreatedBy: request.CreatedBy, CreatedAt: policy.DatabaseTime.UTC(),
			UpdatedAt: policy.DatabaseTime.UTC(),
		}
		result = tx.Clauses(clause.OnConflict{DoNothing: true}).
			Omit(clause.Associations).Create(&candidate)
		if result.Error != nil {
			return fmt.Errorf("queue EVM sweep session: %w", result.Error)
		}

		persisted, found, err := loadSessionByRequest(tx, request.ProjectID, request.RequestToken)
		if err != nil {
			return err
		}
		if !found || !sameSessionRequest(persisted, request) {
			return ErrSessionConflict
		}
		queued = persisted
		return nil
	})
	return queued, err
}

func loadSessionByRequest(
	tx *gorm.DB,
	projectID uuid.UUID,
	requestToken uuid.UUID,
) (models.EVMSweepSession, bool, error) {
	var session models.EVMSweepSession
	result := tx.Raw(`
		SELECT *
		  FROM evm_sweep_sessions
		 WHERE project_id = ? AND request_token = ?
		 FOR SHARE
	`, projectID, requestToken).Scan(&session)
	if result.Error != nil {
		return models.EVMSweepSession{}, false, fmt.Errorf("load EVM sweep session request: %w", result.Error)
	}
	return session, result.RowsAffected == 1 && session.ID != uuid.Nil, nil
}

func sameSessionRequest(session models.EVMSweepSession, request QueueSessionRequest) bool {
	return session.ProjectID == request.ProjectID &&
		session.BlockchainID == request.BlockchainID &&
		session.ChainAssetID == request.ChainAssetID &&
		session.RequestToken == request.RequestToken
}

type planningClaimRow struct {
	SessionID         uuid.UUID  `gorm:"column:session_id"`
	ProjectID         uuid.UUID  `gorm:"column:project_id"`
	BlockchainID      uuid.UUID  `gorm:"column:blockchain_id"`
	ChainAssetID      uuid.UUID  `gorm:"column:chain_asset_id"`
	AllowlistRevision int64      `gorm:"column:allowlist_revision"`
	Owner             string     `gorm:"column:lease_owner"`
	Fence             int64      `gorm:"column:lease_fencing_token"`
	Attempt           int        `gorm:"column:attempt_count"`
	MaxAttempts       int        `gorm:"column:max_attempts"`
	AcquiredAt        time.Time  `gorm:"column:lease_acquired_at"`
	ExpiresAt         time.Time  `gorm:"column:lease_expires_at"`
	PlanningCutoffAt  time.Time  `gorm:"column:planning_cutoff_at"`
	Cursor            *uuid.UUID `gorm:"column:planning_cursor"`
}

func (row planningClaimRow) lease() (PlanningLease, error) {
	lease := PlanningLease{
		SessionID: row.SessionID, ProjectID: row.ProjectID,
		BlockchainID: row.BlockchainID, ChainAssetID: row.ChainAssetID,
		AllowlistRevision: row.AllowlistRevision, Owner: row.Owner,
		FencingToken: row.Fence, AttemptCount: row.Attempt, MaxAttempts: row.MaxAttempts,
		AcquiredAt: row.AcquiredAt.UTC(), ExpiresAt: row.ExpiresAt.UTC(),
		PlanningCutoffAt: row.PlanningCutoffAt.UTC(),
	}
	if row.Cursor != nil {
		if *row.Cursor == uuid.Nil {
			return PlanningLease{}, errors.New("invalid persisted EVM sweep planning cursor")
		}
		cursor := *row.Cursor
		lease.Cursor = &cursor
	}
	return lease, nil
}

// ClaimPlanningForNetworks leases the earliest eligible planning session from
// the caller's exact runtime network allowlist.
func (s *Store) ClaimPlanningForNetworks(
	ctx context.Context,
	owner string,
	leaseDuration time.Duration,
	networkIDs []uuid.UUID,
) (*PlanningLease, error) {
	owner = strings.TrimSpace(owner)
	leaseMicros := leaseDuration.Microseconds()
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if err != nil {
		return nil, err
	}
	policyDigests, err := s.policies.digests()
	if err != nil {
		return nil, err
	}
	if len(policyDigests) == 0 {
		return nil, ErrPolicyUnavailable
	}
	if owner == "" || len(owner) > 255 || leaseMicros <= 0 ||
		leaseDuration > maxPlanningLeaseDuration {
		return nil, errors.New("invalid EVM sweep planning lease claim")
	}

	var lease PlanningLease
	var outcomeErr error
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.finalizeOneExhaustedPlanningSession(tx, allowed); err != nil {
			return err
		}
		authoritativeDrift, err := s.finalizeOneAuthoritativeDriftSession(tx, allowed)
		if err != nil {
			return err
		}
		var candidate planningSessionRow
		result := tx.Raw(`
			WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
			SELECT session.id AS session_id, session.project_id, session.blockchain_id,
			       session.chain_asset_id, session.allowlist_revision,
			       session.sweep_policy_digest, session.treasury_address,
			       session.planning_cutoff_at, session.planning_cursor
			  FROM evm_sweep_sessions AS session
			 CROSS JOIN db_time
			 WHERE session.blockchain_id IN ?
			   AND session.attempt_count < session.max_attempts
			   AND session.planning_cutoff_at <= db_time.now
			   AND session.sweep_policy_digest IN ?
			   AND (
			       session.status = 'queued' OR
			       (session.status = 'planning' AND session.lease_expires_at <= db_time.now)
			   )
			   AND EXISTS (
			       SELECT 1
			         FROM chain_sync_checkpoints AS checkpoint
			         JOIN chain_runtime_identities AS stream_runtime
			           ON stream_runtime.blockchain_id = session.blockchain_id
			         `+familyStreamJoinSQL("stream_family", "stream_runtime")+`
			        WHERE checkpoint.blockchain_id = session.blockchain_id
			          AND checkpoint.stream = stream_family.checkpoint_stream
			          AND checkpoint.allowlist_revision = session.allowlist_revision
			          AND checkpoint.version > 0 AND checkpoint.next_position > 0
			          AND checkpoint.last_block_id IS NOT NULL
			          AND checkpoint.last_block_hash IS NOT NULL
			          AND btrim(checkpoint.last_block_hash) <> ''
			          AND checkpoint.node_heads_observed_at IS NOT NULL
			          AND checkpoint.last_successful_scan_at IS NOT NULL
			          AND checkpoint.scanner_stale IS FALSE AND checkpoint.scanner_lag = 0
			          AND checkpoint.halted_at IS NULL AND checkpoint.halt_reason IS NULL
			          AND checkpoint.last_error IS NULL
			   )
			 ORDER BY session.created_at, session.id
			 FOR UPDATE OF session SKIP LOCKED
			 LIMIT 1
		`, allowed, policyDigests).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("select EVM sweep planning candidate: %w", result.Error)
		}
		if result.RowsAffected != 1 || candidate.SessionID == uuid.Nil {
			if authoritativeDrift {
				outcomeErr = ErrPolicyDrift
			} else {
				outcomeErr = ErrNoPlanningSession
			}
			return nil
		}
		if err := s.lockPlanningPolicy(tx, candidate); err != nil {
			if errors.Is(err, ErrPolicyDrift) {
				if failErr := failPlanningSession(tx, candidate.SessionID, planningPolicyDriftCode); failErr != nil {
					return failErr
				}
				outcomeErr = err
				return nil
			}
			if errors.Is(err, ErrPolicyUnavailable) {
				outcomeErr = err
				return nil
			}
			return err
		}
		if err := lockPlanningCheckpoint(tx, candidate); err != nil {
			if errors.Is(err, ErrCheckpointUnavailable) {
				outcomeErr = err
				return nil
			}
			return err
		}

		var claimed planningClaimRow
		result = tx.Raw(`
			WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
			UPDATE evm_sweep_sessions AS session
			   SET status = 'planning',
			       lease_owner = ?,
			       lease_acquired_at = db_time.now,
			       lease_expires_at = db_time.now + (? * INTERVAL '1 microsecond'),
			       lease_fencing_token = session.lease_fencing_token + 1,
			       attempt_count = session.attempt_count + 1,
			       last_attempt_at = db_time.now,
			       updated_at = db_time.now
			  FROM db_time
			 WHERE session.id = ?
			   AND session.blockchain_id = ?
			   AND session.attempt_count < session.max_attempts
			   AND (
			       session.status = 'queued' OR
			       (session.status = 'planning' AND session.lease_expires_at <= db_time.now)
			   )
			 RETURNING session.id AS session_id, session.project_id,
			           session.blockchain_id, session.chain_asset_id,
			           session.allowlist_revision, session.lease_owner,
			           session.lease_fencing_token, session.attempt_count,
			           session.max_attempts, session.lease_acquired_at,
			           session.lease_expires_at, session.planning_cutoff_at,
			           session.planning_cursor
		`, owner, leaseMicros, candidate.SessionID, candidate.BlockchainID).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim EVM sweep planning session: %w", result.Error)
		}
		if result.RowsAffected != 1 || claimed.SessionID == uuid.Nil {
			return ErrNoPlanningSession
		}
		loaded, err := claimed.lease()
		if err != nil {
			return err
		}
		lease = loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	if outcomeErr != nil {
		return nil, outcomeErr
	}
	return &lease, nil
}

func (s *Store) finalizeOneExhaustedPlanningSession(tx *gorm.DB, networkIDs []uuid.UUID) error {
	var row struct {
		SessionID uuid.UUID `gorm:"column:session_id"`
	}
	result := tx.Raw(`
		SELECT id AS session_id
		  FROM evm_sweep_sessions
		 WHERE blockchain_id IN ?
		   AND status = 'planning'
		   AND attempt_count >= max_attempts
		   AND lease_expires_at <= clock_timestamp()
		 ORDER BY created_at, id
		 FOR UPDATE SKIP LOCKED
		 LIMIT 1
	`, networkIDs).Scan(&row)
	if result.Error != nil {
		return fmt.Errorf("select exhausted EVM sweep planning session: %w", result.Error)
	}
	if result.RowsAffected == 0 || row.SessionID == uuid.Nil {
		return nil
	}
	return failPlanningSession(tx, row.SessionID, planningAttemptsLimitCode)
}

func (s *Store) finalizeOneAuthoritativeDriftSession(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
) (bool, error) {
	var session planningSessionRow
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT session.id AS session_id, session.project_id, session.blockchain_id,
		       session.chain_asset_id, session.allowlist_revision,
		       session.sweep_policy_digest, session.treasury_address,
		       session.planning_cutoff_at, session.planning_cursor
		  FROM evm_sweep_sessions AS session
		 CROSS JOIN db_time
		 WHERE session.blockchain_id IN ?
		   AND session.attempt_count < session.max_attempts
		   AND session.planning_cutoff_at <= db_time.now
		   AND (
		       session.status = 'queued' OR
		       (session.status = 'planning' AND session.lease_expires_at <= db_time.now)
		   )
		   AND NOT EXISTS (
		       SELECT 1
		         FROM projects AS project
		         JOIN blockchains AS blockchain ON blockchain.id = session.blockchain_id
		         JOIN chains AS chain ON chain.id = blockchain.chain_id AND chain.is_active
		         JOIN chain_assets AS asset
		           ON asset.id = session.chain_asset_id
		          AND asset.blockchain_id = blockchain.id
		         JOIN chain_asset_states AS asset_state
		           ON asset_state.chain_asset_id = asset.id
		          AND asset_state.blockchain_id = asset.blockchain_id
		         JOIN chain_assets AS native_asset
		           ON native_asset.blockchain_id = blockchain.id
		          AND native_asset.coin_id = chain.native_coin_id
		          AND native_asset.standard = 'native'
		         JOIN chain_asset_states AS native_state
		           ON native_state.chain_asset_id = native_asset.id
		          AND native_state.blockchain_id = native_asset.blockchain_id
		         JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = blockchain.id
		         JOIN chain_signer_bindings AS signer ON signer.blockchain_id = blockchain.id
		         `+familyJoinSQL("family")+`
		        WHERE project.id = session.project_id AND project.status = 'active'
		          AND asset.standard IN ?
		          AND asset.amount_model = 'atomic_integer' AND asset.decimals IS NOT NULL
		          AND asset_state.state = 'active' AND asset_state.sweep_enabled
		          AND asset_state.allowlist_revision = session.allowlist_revision
		          AND session.allowlist_revision = (
		              SELECT revision.revision
		                FROM asset_allowlist_revisions AS revision
		               WHERE revision.blockchain_id = session.blockchain_id
		                 AND revision.activated_at <= db_time.now
		               ORDER BY revision.revision DESC
		               LIMIT 1
		          )
		          AND native_state.state = 'active' AND native_state.sweep_enabled
		          AND native_state.allowlist_revision = session.allowlist_revision
		          AND native_asset.amount_model = 'atomic_integer'
		          AND native_asset.decimals IS NOT NULL
		          AND runtime.reference ~ family.reference_pattern
		          AND chain.code ~ family.chain_code_pattern
		          AND runtime.activated_at <= db_time.now AND signer.activated_at <= db_time.now
		          AND `+familyAddressExpression("family", "signer.main_address")+` =
		              session.treasury_address
		          AND `+familyAddressExpression("family", "signer.main_address")+` <>
		              family.burn_address
		   )
		 ORDER BY session.created_at, session.id
		 FOR UPDATE OF session SKIP LOCKED
		 LIMIT 1
	`, networkIDs, sweepableStandardNames()).Scan(&session)
	if result.Error != nil {
		return false, fmt.Errorf("select authoritative EVM sweep policy drift: %w", result.Error)
	}
	if result.RowsAffected == 0 || session.SessionID == uuid.Nil {
		return false, nil
	}
	if _, _, err := lockPlanningAuthority(tx, session); err != nil {
		if errors.Is(err, ErrPolicyDrift) {
			if err := failPlanningSession(tx, session.SessionID, planningPolicyDriftCode); err != nil {
				return false, err
			}
			return true, nil
		}
		return false, err
	}
	return false, nil
}

func failPlanningSession(tx *gorm.DB, sessionID uuid.UUID, failureCode string) error {
	result := tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_items AS item
		   SET status = 'cancelled', skip_reason_code = NULL, updated_at = db_time.now
		  FROM db_time
		 WHERE item.session_id = ? AND item.status = 'queued'
	`, sessionID)
	if result.Error != nil {
		return fmt.Errorf("cancel EVM sweep planning items: %w", result.Error)
	}
	result = tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_sessions AS session
		   SET status = 'failed', failure_code = ?,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = db_time.now
		  FROM db_time
		 WHERE session.id = ? AND session.status IN ('queued','planning')
	`, failureCode, sessionID)
	return requireOneRow(result, "fail EVM sweep planning session", ErrLeaseLost)
}

type planningSessionRow struct {
	SessionID         uuid.UUID  `gorm:"column:session_id"`
	ProjectID         uuid.UUID  `gorm:"column:project_id"`
	BlockchainID      uuid.UUID  `gorm:"column:blockchain_id"`
	ChainAssetID      uuid.UUID  `gorm:"column:chain_asset_id"`
	AllowlistRevision int64      `gorm:"column:allowlist_revision"`
	SweepPolicyDigest string     `gorm:"column:sweep_policy_digest"`
	TreasuryAddress   string     `gorm:"column:treasury_address"`
	PlanningCutoffAt  time.Time  `gorm:"column:planning_cutoff_at"`
	PlanningCursor    *uuid.UUID `gorm:"column:planning_cursor"`
}

type planningCandidate struct {
	DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
	SourceAddress   string    `gorm:"column:source_address"`
	WalletAddress   string    `gorm:"column:wallet_address"`
	TreasuryAddress string    `gorm:"column:treasury_address"`
	DerivationPath  string    `gorm:"column:derivation_path"`
}

// AdvancePlanningPage copies one stable UUID-keyset page into durable items and
// advances its cursor in the same transaction.
// balanceSkipQuietPeriod is how long a wallet's balance skip keeps it out of
// planning when the ledger has not moved for it since. One hour turns one
// skipped row per wallet per asset per minute into one per hour, and bounds
// how long a node's wrong zero can hide a funded wallet.
// ponytail: a skip whose ledger balance was itself zero could suppress until
// the next effect with no bound at all; add that when the hourly churn matters.
const balanceSkipQuietPeriod = time.Hour

func (s *Store) AdvancePlanningPage(
	ctx context.Context,
	lease PlanningLease,
	pageSize int,
) (PlanningPage, error) {
	if !validPlanningLease(lease) || pageSize <= 0 || pageSize > maxPlanningPageSize {
		return PlanningPage{}, errors.New("invalid EVM sweep planning page request")
	}

	var page PlanningPage
	var outcomeErr error
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var session planningSessionRow
		result := tx.Raw(`
			SELECT id AS session_id, project_id, blockchain_id, chain_asset_id,
			       allowlist_revision, sweep_policy_digest, treasury_address, planning_cutoff_at,
			       planning_cursor
			  FROM evm_sweep_sessions
			 WHERE id = ? AND project_id = ? AND blockchain_id = ? AND chain_asset_id = ?
			   AND status = 'planning' AND lease_owner = ? AND lease_fencing_token = ?
			   AND lease_expires_at > clock_timestamp()
			 FOR UPDATE
		`, lease.SessionID, lease.ProjectID, lease.BlockchainID, lease.ChainAssetID,
			lease.Owner, lease.FencingToken).Scan(&session)
		if result.Error != nil {
			return fmt.Errorf("lock EVM sweep planning session: %w", result.Error)
		}
		if result.RowsAffected != 1 || session.SessionID == uuid.Nil {
			return ErrLeaseLost
		}
		cursor := session.PlanningCursor
		if err := s.lockPlanningPolicy(tx, session); err != nil {
			if errors.Is(err, ErrPolicyDrift) {
				if failErr := failPlanningSession(tx, session.SessionID, planningPolicyDriftCode); failErr != nil {
					return failErr
				}
				outcomeErr = err
				return nil
			}
			return err
		}
		if err := lockPlanningCheckpoint(tx, session); err != nil {
			return err
		}

		profile, _, err := readNetworkProfile(tx, session.BlockchainID)
		if err != nil {
			return err
		}
		var candidates []planningCandidate
		query := `
			SELECT deposit.id AS deposit_wallet_id,
			       ` + profile.addressExpression("deposit.address") + ` AS source_address,
			       ` + profile.addressExpression("wallet.address") + ` AS wallet_address,
			       ` + profile.addressExpression("metadata.main_wallet") + ` AS treasury_address,
			       wallet.derivation_path
			  FROM deposit_wallets AS deposit
			  JOIN wallets AS wallet ON wallet.id = deposit.wallet_id
			  JOIN wallet_meta AS metadata
			    ON metadata.id = wallet.meta_id AND metadata.blockchain_id = deposit.blockchain_id
			  JOIN deposit_wallet_requested_assets AS requested
			    ON requested.deposit_wallet_id = deposit.id
			   AND requested.blockchain_id = deposit.blockchain_id
			   AND requested.chain_asset_id = ?
			   AND requested.allowlist_revision <= ?
			 WHERE deposit.project_id = ? AND deposit.blockchain_id = ?
			   AND deposit.status = 'active' AND deposit.history_sync_status = 'completed'
			   AND deposit.wallet_id IS NOT NULL AND deposit.address IS NOT NULL
				   AND ` + profile.addressExpression("deposit.address") + ` ~ ?
				   AND deposit.created_at <= ? AND deposit.completed_at <= ?
				   AND deposit.history_sync_completed_at <= ?
				   AND requested.created_at <= ?
				   -- Nothing new to decide: the wallet's newest item for this asset
				   -- was a balance skip and the ledger has carried no effect for it
				   -- since. Sessions reopen every minute, and enrolling every wallet
				   -- every time wrote one skipped row per wallet per asset per
				   -- minute regardless of balances.
				   -- ponytail: two correlated NOT EXISTS per wallet; a per-wallet
				   -- "last planned at" column would make this one index probe if the
				   -- items table outgrows idx_evm_sweep_items_wallet_asset.
				   -- A skip reason exists only on a skipped row (ck_evm_sweep_items_skip),
				   -- and a balance skip is followed by a newer item only after a newer
				   -- effect, so neither needs its own clause. The skip suppresses only
				   -- for a quiet period: the observation's zero can come from the node
				   -- as well as from the ledger, and a node behind a fork-soup pool has
				   -- answered wrong before; a wrong zero heals within the period instead
				   -- of waiting for the next deposit.
				   AND NOT EXISTS (
				       SELECT 1
				         FROM evm_sweep_items AS previous
				        WHERE previous.deposit_wallet_id = deposit.id
				          AND previous.chain_asset_id = ?
				          AND previous.skip_reason_code IN ('zero_balance', 'below_threshold')
				          AND previous.created_at > clock_timestamp() - ?::interval
				          AND NOT EXISTS (
				              SELECT 1
				                FROM chain_effects AS effect
				               WHERE effect.wallet_id = deposit.wallet_id
				                 AND effect.chain_asset_id = previous.chain_asset_id
				                 AND effect.created_at > previous.created_at
				          )
				   )`
		args := []any{session.ChainAssetID, session.AllowlistRevision,
			session.ProjectID, session.BlockchainID, profile.AddressPattern,
			session.PlanningCutoffAt,
			session.PlanningCutoffAt, session.PlanningCutoffAt, session.PlanningCutoffAt,
			session.ChainAssetID, s.balanceSkipQuietPeriod.String()}
		if cursor != nil {
			query += " AND deposit.id > ?"
			args = append(args, *cursor)
		}
		query += `
			 ORDER BY deposit.id
			 FOR SHARE OF deposit, wallet, metadata, requested
			 LIMIT ?`
		args = append(args, pageSize+1)
		if err := tx.Raw(query, args...).Scan(&candidates).Error; err != nil {
			return fmt.Errorf("load EVM sweep planning candidates: %w", err)
		}

		hasMore := len(candidates) > pageSize
		if hasMore {
			candidates = candidates[:pageSize]
		}
		for _, candidate := range candidates {
			if err := validatePlanningCandidate(profile, session, candidate); err != nil {
				return err
			}
			status, err := persistPlanningItem(tx, session, candidate)
			if err != nil {
				return err
			}
			page.Scanned++
			if status == models.EVMSweepItemStatusSkipped {
				page.Skipped++
			} else {
				page.Enrolled++
			}
		}

		completed := !hasMore
		var nextCursor *uuid.UUID
		if len(candidates) > 0 {
			value := candidates[len(candidates)-1].DepositWalletID
			nextCursor = &value
		} else {
			nextCursor = cursor
		}
		updates := map[string]any{
			"updated_at": gorm.Expr("clock_timestamp()"),
		}
		if completed {
			updates["status"] = models.EVMSweepSessionStatusPlanned
			updates["lease_owner"] = nil
			updates["lease_acquired_at"] = nil
			updates["lease_expires_at"] = nil
		}
		if nextCursor == nil {
			updates["planning_cursor"] = nil
		} else {
			updates["planning_cursor"] = *nextCursor
		}
		result = tx.Model(&models.EVMSweepSession{}).
			Where("id = ? AND status = 'planning' AND lease_owner = ? AND lease_fencing_token = ? AND lease_expires_at > clock_timestamp()",
				lease.SessionID, lease.Owner, lease.FencingToken).
			Updates(updates)
		if err := requireOneRow(
			result, "advance EVM sweep planning cursor", ErrLeaseLost,
		); err != nil {
			return err
		}
		page.Cursor, page.Completed = nextCursor, completed
		return nil
	})
	if err != nil {
		return PlanningPage{}, err
	}
	if outcomeErr != nil {
		return PlanningPage{}, outcomeErr
	}
	return page, nil
}

// validatePlanningCandidate proves a candidate's addresses agree before any
// money is planned against them, with the profile's equality: on base58check
// two addresses differing only in case are different addresses.
func validatePlanningCandidate(
	profile ProtocolProfile,
	session planningSessionRow,
	candidate planningCandidate,
) error {
	if candidate.DepositWalletID == uuid.Nil ||
		candidate.SourceAddress == profile.BurnAddress ||
		!profile.sameAddress(candidate.SourceAddress, candidate.WalletAddress) ||
		!profile.sameAddress(session.TreasuryAddress, candidate.TreasuryAddress) ||
		strings.TrimSpace(candidate.DerivationPath) == "" {
		return ErrCustodyIdentity
	}
	return nil
}

func validPlanningLease(lease PlanningLease) bool {
	return lease.SessionID != uuid.Nil && lease.ProjectID != uuid.Nil &&
		lease.BlockchainID != uuid.Nil && lease.ChainAssetID != uuid.Nil &&
		strings.TrimSpace(lease.Owner) != "" && len(lease.Owner) <= 255 &&
		lease.FencingToken > 0
}

type planningPolicyRow struct {
	BlockchainID uuid.UUID            `gorm:"column:blockchain_id"`
	Namespace    string               `gorm:"column:namespace"`
	Reference    string               `gorm:"column:reference"`
	ChainCode    string               `gorm:"column:chain_code"`
	AssetKey     string               `gorm:"column:asset_key"`
	Standard     models.AssetStandard `gorm:"column:standard"`
	Decimals     *int                 `gorm:"column:decimals"`
}

// lockPlanningAuthority re-reads and locks the authority a planning session was
// queued under. The family is resolved first because the treasury predicate is
// a real selection: the fold on the column and on the bound parameter must be
// the same one, and on base58check that fold is the identity.
func lockPlanningAuthority(
	tx *gorm.DB, session planningSessionRow,
) (planningPolicyRow, ProtocolProfile, error) {
	profile, _, err := readNetworkProfile(tx, session.BlockchainID)
	if err != nil {
		return planningPolicyRow{}, ProtocolProfile{}, err
	}
	treasuryColumn := profile.addressExpression("signer.main_address")
	var row planningPolicyRow
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT blockchain.id AS blockchain_id,
		       runtime.namespace, runtime.reference, chain.code AS chain_code,
		       asset.asset_key, asset.standard, asset.decimals
		  FROM projects AS project
		  JOIN blockchains AS blockchain ON blockchain.id = ?
		  JOIN chains AS chain ON chain.id = blockchain.chain_id AND chain.is_active
		  JOIN chain_assets AS asset
		    ON asset.id = ? AND asset.blockchain_id = blockchain.id
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.blockchain_id = asset.blockchain_id
		  JOIN chain_assets AS native_asset
		    ON native_asset.blockchain_id = blockchain.id
		   AND native_asset.coin_id = chain.native_coin_id
		   AND native_asset.standard = 'native'
		  JOIN chain_asset_states AS native_state
		    ON native_state.chain_asset_id = native_asset.id
		   AND native_state.blockchain_id = native_asset.blockchain_id
		  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = blockchain.id
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = blockchain.id
		 CROSS JOIN db_time
		 WHERE project.id = ? AND project.status = 'active'
		   AND asset.amount_model = 'atomic_integer' AND asset.decimals IS NOT NULL
		   AND asset_state.state = 'active' AND asset_state.sweep_enabled
		   AND asset_state.allowlist_revision = ?
		   AND asset_state.allowlist_revision = (
		       SELECT revision.revision
		         FROM asset_allowlist_revisions AS revision
		        WHERE revision.blockchain_id = blockchain.id
		          AND revision.activated_at <= db_time.now
		        ORDER BY revision.revision DESC
		        LIMIT 1
		   )
		   AND native_state.state = 'active' AND native_state.sweep_enabled
		   AND native_state.allowlist_revision = ?
		   AND native_asset.amount_model = 'atomic_integer' AND native_asset.decimals IS NOT NULL
		   AND runtime.activated_at <= db_time.now AND signer.activated_at <= db_time.now
		   AND `+treasuryColumn+` = ?
		   AND `+treasuryColumn+` <> ?
		   AND chain.code ~ ?
		 FOR SHARE OF project, blockchain, chain, asset, asset_state, native_asset,
		              native_state, runtime, signer
	`, session.BlockchainID, session.ChainAssetID, session.ProjectID,
		session.AllowlistRevision, session.AllowlistRevision,
		profile.comparableAddress(session.TreasuryAddress), profile.BurnAddress,
		profile.ChainCodePattern).Scan(&row)
	if result.Error != nil {
		return planningPolicyRow{}, ProtocolProfile{}, fmt.Errorf(
			"lock authoritative sweep planning policy: %w", result.Error,
		)
	}
	if result.RowsAffected != 1 || row.BlockchainID != session.BlockchainID {
		return planningPolicyRow{}, ProtocolProfile{}, ErrPolicyDrift
	}
	// The chain-code regex above cannot express the cross-check that an
	// `evm-<n>` code's suffix equals the runtime reference, so that stays here.
	if err := profile.validateChainCode(row.ChainCode, row.Reference); err != nil {
		return planningPolicyRow{}, ProtocolProfile{}, err
	}
	if row.Namespace != profile.Namespace {
		return planningPolicyRow{}, ProtocolProfile{}, ErrPolicyDrift
	}
	return row, profile, nil
}

func (s *Store) lockPlanningPolicy(tx *gorm.DB, session planningSessionRow) error {
	row, profile, err := lockPlanningAuthority(tx, session)
	if err != nil {
		return err
	}
	if !sweepableStandards[row.Standard][profile.Namespace] {
		return fmt.Errorf(
			"%w: asset standard %q is not sweepable on %s",
			ErrPolicyUnavailable, row.Standard, profile.Namespace,
		)
	}
	_, digest, err := s.policies.resolve(
		profile.Namespace, row.Reference, row.AssetKey, row.Standard, row.Decimals,
	)
	if err != nil {
		return err
	}
	// The digest binds the whole policy including the namespace, so a session
	// queued under an EVM policy cannot be planned under a Tron one.
	if digest != session.SweepPolicyDigest {
		return ErrPolicyUnavailable
	}
	return nil
}

func lockPlanningCheckpoint(tx *gorm.DB, session planningSessionRow) error {
	var row struct {
		CheckpointID uuid.UUID `gorm:"column:checkpoint_id"`
	}
	profile, _, err := readNetworkProfile(tx, session.BlockchainID)
	if err != nil {
		return err
	}
	result := tx.Raw(`
		SELECT checkpoint.id AS checkpoint_id
		  FROM chain_sync_checkpoints AS checkpoint
		 WHERE checkpoint.blockchain_id = ?
		   AND checkpoint.stream = ?
		   AND checkpoint.allowlist_revision = ?
		   AND checkpoint.version > 0 AND checkpoint.next_position > 0
		   AND checkpoint.last_block_id IS NOT NULL
		   AND checkpoint.last_block_hash IS NOT NULL
		   AND btrim(checkpoint.last_block_hash) <> ''
		   AND checkpoint.node_heads_observed_at IS NOT NULL
		   AND checkpoint.last_successful_scan_at IS NOT NULL
		   AND checkpoint.scanner_stale IS FALSE AND checkpoint.scanner_lag = 0
		   AND checkpoint.halted_at IS NULL AND checkpoint.halt_reason IS NULL
		   AND checkpoint.last_error IS NULL
		 FOR SHARE
	`, session.BlockchainID, profile.CheckpointStream,
		session.AllowlistRevision).Scan(&row)
	if result.Error != nil {
		return fmt.Errorf("lock sweep planning checkpoint: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.CheckpointID == uuid.Nil {
		return ErrCheckpointUnavailable
	}
	return nil
}

func persistPlanningItem(
	tx *gorm.DB,
	session planningSessionRow,
	candidate planningCandidate,
) (models.EVMSweepItemStatus, error) {
	itemID := uuid.NewSHA1(session.SessionID, candidate.DepositWalletID[:])
	insert := func(status models.EVMSweepItemStatus, skipReason *string) error {
		return tx.Exec(`
			WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
			INSERT INTO evm_sweep_items (
				id, session_id, project_id, blockchain_id, chain_asset_id,
				deposit_wallet_id, source_address, derivation_path, status,
				skip_reason_code, created_at, updated_at
			)
			SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, db_time.now, db_time.now
			  FROM db_time
			ON CONFLICT DO NOTHING
		`, itemID, session.SessionID, session.ProjectID, session.BlockchainID,
			session.ChainAssetID, candidate.DepositWalletID, candidate.SourceAddress,
			candidate.DerivationPath, status, skipReason).Error
	}
	if err := insert(models.EVMSweepItemStatusQueued, nil); err != nil {
		return "", fmt.Errorf("enroll EVM sweep planning item: %w", err)
	}

	var existing models.EVMSweepItem
	lookup := tx.Select("id", "status", "skip_reason_code").
		Where("session_id = ? AND deposit_wallet_id = ?", session.SessionID, candidate.DepositWalletID).
		Take(&existing)
	if errors.Is(lookup.Error, gorm.ErrRecordNotFound) {
		reason := "address_lane_busy"
		if err := insert(models.EVMSweepItemStatusSkipped, &reason); err != nil {
			return "", fmt.Errorf("record busy EVM sweep address lane: %w", err)
		}
		lookup = tx.Select("id", "status", "skip_reason_code").
			Where("session_id = ? AND deposit_wallet_id = ?", session.SessionID, candidate.DepositWalletID).
			Take(&existing)
	}
	if lookup.Error != nil {
		return "", fmt.Errorf("load EVM sweep planning item: %w", lookup.Error)
	}
	if existing.Status == models.EVMSweepItemStatusSkipped &&
		(existing.SkipReasonCode == nil || *existing.SkipReasonCode != "address_lane_busy") {
		return "", errors.New("unexpected EVM sweep planning skip reason")
	}
	return existing.Status, nil
}
