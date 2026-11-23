package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/quarantine"
	"fiatless/internal/sqlfrag"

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

// Never loads signer material, allocates a nonce, or sends.
type Store struct {
	db                     *gorm.DB
	policies               policySource
	balanceSkipQuietPeriod time.Duration
}

type StoreOption func(*Store)

func WithBalanceSkipQuietPeriod(period time.Duration) StoreOption {
	return func(store *Store) {
		if period > 0 {
			store.balanceSkipQuietPeriod = period
		}
	}
}

func NewStore(db *gorm.DB, policies policySource, options ...StoreOption) (*Store, error) {
	if db == nil || policies == nil {
		return nil, errors.New("EVM sweep store requires a database")
	}
	store := &Store{db: db, policies: policies, balanceSkipQuietPeriod: balanceSkipQuietPeriod}
	for _, option := range options {
		option(store)
	}
	return store, nil
}

func requireOneRow(result *gorm.DB, doing string, conflict error) error {
	if result.Error != nil {
		return fmt.Errorf("%s: %w", doing, result.Error)
	}
	if result.RowsAffected != 1 {
		return conflict
	}
	return nil
}

// Idempotent: replaying the same request token returns the original session.
func (s *Store) QueueSession(
	ctx context.Context,
	request QueueSessionRequest,
) (models.EVMSweepSession, error) {
	request.CreatedBy = strings.TrimSpace(request.CreatedBy)
	if request.BlockchainID == uuid.Nil ||
		request.ChainAssetID == uuid.Nil || request.RequestToken == uuid.Nil ||
		request.CreatedBy == "" || len(request.CreatedBy) > 255 {
		return models.EVMSweepSession{}, errors.New("invalid EVM sweep session request")
	}

	var queued models.EVMSweepSession
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Take the sessions table first, as downgrade does, so queueing cannot invert the lock order.
		if err := tx.Exec("LOCK TABLE evm_sweep_sessions IN ROW EXCLUSIVE MODE").Error; err != nil {
			return fmt.Errorf("lock EVM sweep session queue: %w", err)
		}
		existing, found, err := loadSessionByRequest(tx, request.RequestToken)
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
			  FROM db_time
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
			   AND `+sqlfrag.HealthyCheckpoint+`
				 WHERE asset.amount_model = 'atomic_integer' AND asset.decimals IS NOT NULL
				   AND asset_state.state = 'active' AND asset_state.sweep_enabled
				   AND asset_state.allowlist_revision = `+sqlfrag.LatestActivatedAllowlistRevision("blockchain.id", "db_time.now")+`
				   AND native_state.state = 'active' AND native_state.sweep_enabled
				   AND native_state.allowlist_revision = asset_state.allowlist_revision
				   AND native_asset.amount_model = 'atomic_integer' AND native_asset.decimals IS NOT NULL
				   AND runtime.activated_at <= db_time.now AND signer.activated_at <= db_time.now
			 FOR SHARE OF blockchain, chain, asset, asset_state, native_asset,
			              native_state, runtime, signer
			 FOR KEY SHARE OF checkpoint
			`, request.BlockchainID, request.ChainAssetID).Scan(&policy)
		if result.Error != nil {
			return fmt.Errorf("validate queued sweep policy: %w", result.Error)
		}
		if result.RowsAffected != 1 || policy.AllowlistRevision <= 0 ||
			policy.DatabaseTime.IsZero() {
			return ErrPolicyDrift
		}
		_, _, policyDigest, treasuryAddress, err := policy.resolvePolicy(s.policies.current())
		if err != nil {
			return err
		}

		candidate := models.EVMSweepSession{
			ID: uuid.New(), BlockchainID: request.BlockchainID,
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

		persisted, found, err := loadSessionByRequest(tx, request.RequestToken)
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
	requestToken uuid.UUID,
) (models.EVMSweepSession, bool, error) {
	var session models.EVMSweepSession
	result := tx.Raw(`
		SELECT *
		  FROM evm_sweep_sessions
		 WHERE request_token = ?
		 FOR SHARE
	`, requestToken).Scan(&session)
	if result.Error != nil {
		return models.EVMSweepSession{}, false, fmt.Errorf("load EVM sweep session request: %w", result.Error)
	}
	return session, result.RowsAffected == 1 && session.ID != uuid.Nil, nil
}

func sameSessionRequest(session models.EVMSweepSession, request QueueSessionRequest) bool {
	return session.BlockchainID == request.BlockchainID &&
		session.ChainAssetID == request.ChainAssetID &&
		session.RequestToken == request.RequestToken
}

type planningClaimRow struct {
	SessionID         uuid.UUID  `gorm:"column:session_id"`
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
		SessionID: row.SessionID, BlockchainID: row.BlockchainID, ChainAssetID: row.ChainAssetID,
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
	// One read of the lane's policies for the whole claim.
	policies := s.policies.current()
	policyDigests, err := policies.digests()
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
		if err := finalizeOneSupersededSession(tx, allowed, policies); err != nil {
			return err
		}
		authoritativeDrift, err := s.finalizeOneAuthoritativeDriftSession(tx, allowed)
		if err != nil {
			return err
		}
		var candidate planningSessionRow
		result := tx.Raw(`
			WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
			SELECT session.id AS session_id, session.blockchain_id,
			       session.chain_asset_id, session.allowlist_revision,
			       session.sweep_policy_digest, session.treasury_address,
			       session.planning_cutoff_at, session.planning_cursor
			  FROM evm_sweep_sessions AS session
			 CROSS JOIN db_time
			 WHERE `+planningDueSQL+`
			   AND `+planningScannerReadySQL+`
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
		if err := lockSweepPolicy(tx, candidate, policies, true); err != nil {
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
			 RETURNING session.id AS session_id,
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

// A session the planning claim may take; binds the networks, then the policy digests; reads db_time.now.
const planningDueSQL = `session.blockchain_id IN ?
			   AND session.attempt_count < session.max_attempts
			   AND session.planning_cutoff_at <= db_time.now
			   AND session.sweep_policy_digest IN ?
			   AND (
			       session.status = 'queued' OR
			       (session.status = 'planning' AND session.lease_expires_at <= db_time.now)
			   )`

// The claim's scanner gate: a healthy checkpoint on the session's family stream, at or past its revision.
var planningScannerReadySQL = `EXISTS (
			       SELECT 1
			         FROM chain_sync_checkpoints AS checkpoint
			         JOIN chain_runtime_identities AS stream_runtime
			           ON stream_runtime.blockchain_id = session.blockchain_id
			         ` + familyStreamJoinSQL("stream_family", "stream_runtime") + `
			        WHERE checkpoint.blockchain_id = session.blockchain_id
			          AND checkpoint.stream = stream_family.checkpoint_stream
			          AND checkpoint.allowlist_revision >= session.allowlist_revision
			          AND ` + sqlfrag.HealthyCheckpoint + `
			   )`

// Whether the claim's scanner gate holds back a session it would otherwise take: back-pressure the claim cannot name.
func (s *Store) planningHeldByTheScanner(ctx context.Context, networkIDs []uuid.UUID) (bool, error) {
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if err != nil {
		return false, err
	}
	policyDigests, err := s.policies.current().digests()
	if err != nil || len(policyDigests) == 0 {
		return false, err
	}
	var held bool
	if err := s.db.WithContext(ctx).Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT EXISTS (
		    SELECT 1
		      FROM evm_sweep_sessions AS session
		     CROSS JOIN db_time
		     WHERE `+planningDueSQL+`
		       AND NOT `+planningScannerReadySQL+`)
	`, allowed, policyDigests).Scan(&held).Error; err != nil {
		return false, fmt.Errorf("read whether the scanner holds a sweep planning session back: %w", err)
	}
	return held, nil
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

// Fails an unplanned session (it holds no fee) whose policy neither this replica nor the console's row still has.
func finalizeOneSupersededSession(tx *gorm.DB, networkIDs []uuid.UUID, policies PolicySet) error {
	current, err := currentPolicyDigests(tx, networkIDs, policies)
	if err != nil {
		return err
	}
	var row struct {
		SessionID uuid.UUID `gorm:"column:session_id"`
	}
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT session.id AS session_id
		  FROM evm_sweep_sessions AS session
		  -- Without the console's row a replica cannot tell an old policy from another replica's.
		  JOIN chain_sweep_policies AS policy ON policy.chain_asset_id = session.chain_asset_id
		  JOIN chain_assets AS asset
		    ON asset.id = session.chain_asset_id AND asset.blockchain_id = session.blockchain_id
		  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = session.blockchain_id
		 CROSS JOIN db_time
		 WHERE session.blockchain_id IN ?
		   AND (runtime.namespace, runtime.reference, asset.asset_key) IN ?
		   AND session.sweep_policy_digest NOT IN ?
		   AND (
		       session.status = 'queued' OR
		       (session.status = 'planning' AND session.lease_expires_at <= db_time.now)
		   )
		 ORDER BY session.created_at, session.id
		 FOR UPDATE OF session SKIP LOCKED
		 LIMIT 1
	`, networkIDs, policies.keyTuples(), current).Scan(&row)
	if result.Error != nil {
		return fmt.Errorf("select superseded EVM sweep session: %w", result.Error)
	}
	if result.RowsAffected == 0 || row.SessionID == uuid.Nil {
		return nil
	}
	return failPlanningSession(tx, row.SessionID, planningPolicyDriftCode)
}

// This replica's digests, and each one as it would read with the console's current amounts for its asset.
func currentPolicyDigests(tx *gorm.DB, networkIDs []uuid.UUID, policies PolicySet) ([]string, error) {
	current, err := policies.digests()
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Namespace string `gorm:"column:namespace"`
		Reference string `gorm:"column:reference"`
		AssetKey  string `gorm:"column:asset_key"`
		Minimum   string `gorm:"column:minimum_sweep_amount"`
		Retain    string `gorm:"column:retain_amount"`
	}
	if err := tx.Raw(`
		SELECT runtime.namespace, runtime.reference, asset.asset_key,
		       policy.minimum_sweep_amount::text AS minimum_sweep_amount,
		       policy.retain_amount::text AS retain_amount
		  FROM chain_sweep_policies AS policy
		  JOIN chain_assets AS asset
		    ON asset.id = policy.chain_asset_id AND asset.blockchain_id = policy.blockchain_id
		  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = policy.blockchain_id
		 WHERE policy.blockchain_id IN ?
	`, networkIDs).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read the console's sweep policies: %w", err)
	}
	for _, row := range rows {
		policy, ok := policies.entries[policyKey{
			namespace: row.Namespace, reference: row.Reference, assetKey: row.AssetKey,
		}]
		minimum, minimumErr := ledger.ParseExactAmount(row.Minimum)
		retain, retainErr := ledger.ParseExactAmount(row.Retain)
		if !ok || minimumErr != nil || retainErr != nil {
			continue
		}
		// Rendered as composition renders them: numeric::text gives "1.0".
		policy.MinimumSweepAmount, policy.RetainAmount = minimum.String(), retain.String()
		digest, err := policy.digest()
		if err != nil {
			return nil, err
		}
		current = append(current, digest)
	}
	return current, nil
}

func (s *Store) finalizeOneAuthoritativeDriftSession(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
) (bool, error) {
	var session planningSessionRow
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT session.id AS session_id, session.blockchain_id,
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
		         FROM blockchains AS blockchain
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
		        WHERE blockchain.id = session.blockchain_id
		          AND asset.standard IN ?
		          AND asset.amount_model = 'atomic_integer' AND asset.decimals IS NOT NULL
		          AND asset_state.state = 'active' AND asset_state.sweep_enabled
		          AND asset_state.allowlist_revision >= session.allowlist_revision
		          AND asset_state.allowlist_revision = `+sqlfrag.LatestActivatedAllowlistRevision("session.blockchain_id", "db_time.now")+`
		          AND native_state.state = 'active' AND native_state.sweep_enabled
		          AND native_state.allowlist_revision >= session.allowlist_revision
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

// Caps skip-row churn, and bounds how long a node's wrong zero can hide a funded wallet.
const balanceSkipQuietPeriod = time.Hour

// A week of quiet periods: the longest a balance skip holds a long-still wallet.
const balanceSkipLongestHold = 168

// One page per claim waited out the rest of the lease: 100,000 wallets took about 13 hours to plan. maxPages 0 pages on
// for half the lease or the run, whichever ends first.
func (s *Store) advancePlanning(
	ctx context.Context, lease PlanningLease, pageSize, maxPages int, leaseDuration time.Duration,
) error {
	budget := leaseDuration
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline))
	}
	until := time.Now().Add(budget / 2)
	for pages := 1; ; pages++ {
		page, err := s.AdvancePlanningPage(ctx, lease, pageSize)
		if err != nil || page.Completed || pages == maxPages || !time.Now().Before(until) ||
			ctx.Err() != nil {
			return err
		}
	}
}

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
	var poisoned *planningCandidate
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var session planningSessionRow
		result := tx.Raw(`
			SELECT id AS session_id, blockchain_id, chain_asset_id,
			       allowlist_revision, sweep_policy_digest, treasury_address, planning_cutoff_at,
			       planning_cursor
			  FROM evm_sweep_sessions
			 WHERE id = ? AND blockchain_id = ? AND chain_asset_id = ?
			   AND status = 'planning' AND lease_owner = ? AND lease_fencing_token = ?
			   AND lease_expires_at > clock_timestamp()
			 FOR UPDATE
		`, lease.SessionID, lease.BlockchainID, lease.ChainAssetID,
			lease.Owner, lease.FencingToken).Scan(&session)
		if result.Error != nil {
			return fmt.Errorf("lock EVM sweep planning session: %w", result.Error)
		}
		if result.RowsAffected != 1 || session.SessionID == uuid.Nil {
			return ErrLeaseLost
		}
		cursor := session.PlanningCursor
		if err := lockSweepPolicy(tx, session, s.policies.current(), true); err != nil {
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
			if !errors.Is(err, ErrCheckpointUnavailable) {
				return err
			}
			// Back-pressure planned nothing: the lease ends and its claim is refunded; the cursor stays.
			result := tx.Exec(`
				UPDATE evm_sweep_sessions
				   SET status = 'queued', lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				       attempt_count = attempt_count - 1, updated_at = clock_timestamp()
				 WHERE id = ? AND status = 'planning' AND lease_owner = ? AND lease_fencing_token = ?
				   AND attempt_count > 0`,
				lease.SessionID, lease.Owner, lease.FencingToken)
			if releaseErr := requireOneRow(result, "release a planning lease held back by the scanner",
				ErrLeaseLost); releaseErr != nil {
				return releaseErr
			}
			outcomeErr = err
			return nil
		}

		profile, _, err := readNetworkProfile(tx, session.BlockchainID)
		if err != nil {
			return err
		}
		// The requested rows in their index's order, each one's deposit wallet by its key behind OFFSET 0: on young
		// statistics a join read the network's every wallet per candidate. Picked unlocked; only the page's own are locked.
		candidateQuery := func(lock string) string {
			return `
			SELECT deposit.id AS deposit_wallet_id,
			       ` + profile.addressExpression("deposit.address") + ` AS source_address,
			       ` + profile.addressExpression("wallet.address") + ` AS wallet_address,
			       ` + profile.addressExpression("metadata.main_wallet") + ` AS treasury_address,
			       wallet.derivation_path
			  FROM deposit_wallet_requested_assets AS requested
			  CROSS JOIN LATERAL (SELECT * FROM deposit_wallets WHERE id = requested.deposit_wallet_id
			                      OFFSET 0` + lock + `) AS deposit
			  CROSS JOIN LATERAL (SELECT * FROM wallets WHERE id = deposit.wallet_id` + lock + `) AS wallet
			  CROSS JOIN LATERAL (SELECT * FROM wallet_meta WHERE id = wallet.meta_id` + lock + `) AS metadata
			  -- When a confirmation, or a reorg of a confirmed transaction, last moved the wallet's confirmed
			  -- balance: neither writes an effect. Read for the quiet period only: a skip held longer was made on
			  -- money still for longer, past any confirmation or reorg; CURRENT_TIMESTAMP, not clock_timestamp(),
			  -- so the two partial indexes bound it.
			  LEFT JOIN (
			      SELECT effect.wallet_id,
			             max(CASE WHEN chain_tx.state = 'confirmed' THEN chain_tx.confirmed_at
			                      WHEN chain_tx.confirmed_at IS NOT NULL THEN chain_tx.reverted_at END) AS moved_at
			        FROM chain_transactions AS chain_tx
			        JOIN chain_events AS event ON event.chain_transaction_id = chain_tx.id
			        JOIN chain_effects AS effect ON effect.event_id = event.id
			       WHERE chain_tx.blockchain_id = ? AND effect.chain_asset_id = ?
			         AND (chain_tx.state = 'confirmed' AND chain_tx.confirmed_at > CURRENT_TIMESTAMP - ?::interval
			              OR chain_tx.state = 'reverted' AND chain_tx.updated_at > CURRENT_TIMESTAMP - ?::interval)
			       GROUP BY effect.wallet_id
			  ) AS moved ON moved.wallet_id = deposit.wallet_id
			 WHERE requested.blockchain_id = ? AND requested.chain_asset_id = ? AND requested.allowlist_revision <= ?
			   AND deposit.blockchain_id = requested.blockchain_id AND metadata.blockchain_id = deposit.blockchain_id
			   AND deposit.status = 'active' AND deposit.history_sync_status = 'completed'
			   AND deposit.wallet_id IS NOT NULL AND deposit.address IS NOT NULL
				   AND ` + profile.addressExpression("deposit.address") + ` ~ ?
				   AND deposit.created_at <= ? AND deposit.completed_at <= ?
				   AND deposit.history_sync_completed_at <= ?
				   AND requested.created_at <= ?
				   -- The wallet's newest verdict holds it back until its confirmed balance can have moved (a new effect,
				   -- a confirmation or a reorg, a credited gap, an accepted arrival) or its policy changed. Else every
				   -- session re-skips every wallet. A balance skip holds from when it was made for as long as the wallet
				   -- had been still, between the quiet period and a week of them, so idle wallets are read rarely and a
				   -- node's wrong zero on fresh money heals within the quiet period. One read below the ledger holds
				   -- only the quiet period, so a wrong zero on old money heals too. A treasury that cannot receive holds
				   -- it for the quiet period, and so does a sweep the chain failed, until a move after it settled.
				   AND NOT EXISTS (
				       SELECT 1
				         FROM evm_sweep_items AS previous
				         JOIN evm_sweep_sessions AS verdict_session ON verdict_session.id = previous.session_id
				        CROSS JOIN LATERAL (
				            SELECT CASE WHEN previous.status = 'settled' THEN previous.updated_at
				                        ELSE previous.created_at END AS at,
				                   GREATEST(requested.created_at,
				                       (SELECT max(effect.created_at) FROM chain_effects AS effect
				                         WHERE effect.wallet_id = deposit.wallet_id
				                           AND effect.chain_asset_id = previous.chain_asset_id),
				                       (SELECT max(gap.closed_at) FROM deposit_gap_incidents AS gap
				                         WHERE gap.deposit_wallet_id = deposit.id
				                           AND gap.chain_asset_id = previous.chain_asset_id AND gap.status = 'credited'),
				                       (SELECT max(arrival.closed_at) FROM unrequested_arrival_incidents AS arrival
				                         WHERE arrival.deposit_wallet_id = deposit.id
				                           AND arrival.chain_asset_id = previous.chain_asset_id
				                           AND arrival.status = 'accepted')) AS last_move
				        ) AS verdict
				        WHERE previous.deposit_wallet_id = deposit.id
				          AND previous.chain_asset_id = ?
				          -- The longest hold, a week of quiet periods.
				          AND previous.created_at > clock_timestamp() - ?::interval
				          -- A wallet an earlier session still sweeps stays with it: a following session plans the rest.
				          AND (previous.status IN ('queued', 'reserved') AND previous.session_id <> ?
				           OR (previous.skip_reason_code IN ('zero_balance', 'below_threshold',
				                   '` + xrplTreasuryUnfunded + `', '` + xrplTreasuryNeedsTag + `', '` + xrplTreasuryNeedsAuth + `')
				               OR previous.status = 'settled' AND EXISTS (
				                   SELECT 1
				                     FROM evm_sweep_leg_executions AS failed
				                    WHERE failed.evm_sweep_item_id = previous.id
				                      AND failed.attention_reason_code = '` + sweepExecutionFailedReason + `'))
				          AND verdict_session.sweep_policy_digest = ?
				          AND verdict.last_move <= verdict.at
				          AND (moved.moved_at IS NULL OR moved.moved_at <= verdict.at)
				          AND previous.updated_at > clock_timestamp() - CASE
				              WHEN previous.skip_reason_code IN ('zero_balance', 'below_threshold')
				                   AND NOT EXISTS (
				                       SELECT 1 FROM evm_sweep_balance_observations AS seen
				                        WHERE seen.evm_sweep_item_id = previous.id
				                          AND seen.node_balance_atomic < seen.confirmed_effects_balance_atomic)
				                   AND NOT EXISTS (
				                       SELECT 1 FROM evm_sweep_erc20_balance_observations AS seen
				                        WHERE seen.evm_sweep_item_id = previous.id
				                          AND seen.node_token_balance_atomic < seen.confirmed_effects_token_balance_atomic)
				              THEN GREATEST(?::interval, previous.updated_at - verdict.last_move)
				              ELSE ?::interval END)
				   )
				   AND ` + quarantine.Filter("deposit.id", "requested.chain_asset_id",
				quarantine.SweepPlanning, quarantine.SweepItem)
		}
		quiet := s.balanceSkipQuietPeriod.String()
		longest := (balanceSkipLongestHold * s.balanceSkipQuietPeriod).String()
		args := func(extra ...any) []any {
			return append([]any{session.BlockchainID, session.ChainAssetID, quiet, quiet,
				session.BlockchainID, session.ChainAssetID, session.AllowlistRevision,
				profile.AddressPattern,
				session.PlanningCutoffAt,
				session.PlanningCutoffAt, session.PlanningCutoffAt, session.PlanningCutoffAt,
				session.ChainAssetID, longest, session.SessionID, session.SweepPolicyDigest, quiet, quiet}, extra...)
		}
		pick, pickArgs := candidateQuery(""), args(pageSize+1)
		if cursor != nil {
			pick, pickArgs = pick+" AND requested.deposit_wallet_id > ?", args(*cursor, pageSize+1)
		}
		var picked []planningCandidate
		if err := tx.Raw(pick+`
			 ORDER BY requested.deposit_wallet_id
			 LIMIT ?`, pickArgs...).Scan(&picked).Error; err != nil {
			return fmt.Errorf("load EVM sweep planning candidates: %w", err)
		}
		hasMore := len(picked) > pageSize
		if hasMore {
			picked = picked[:pageSize]
		}
		ids := make([]uuid.UUID, 0, len(picked))
		for _, candidate := range picked {
			ids = append(ids, candidate.DepositWalletID)
		}
		var candidates []planningCandidate
		// Asked again under the locks: a row that changed since the pick is planned only if it still qualifies.
		if len(ids) > 0 {
			if err := tx.Raw(candidateQuery(" FOR SHARE")+`
				 AND requested.deposit_wallet_id IN ?
				 ORDER BY requested.deposit_wallet_id
				 FOR SHARE OF requested`, args(ids)...).Scan(&candidates).Error; err != nil {
				return fmt.Errorf("lock EVM sweep planning candidates: %w", err)
			}
		}
		planned := make([]uuid.UUID, 0, len(candidates))
		for _, candidate := range candidates {
			if err := validatePlanningCandidate(profile, session, candidate); err != nil {
				poisoned = &candidate
				return err
			}
			status, err := persistPlanningItem(tx, session, candidate)
			if err != nil {
				poisoned = &candidate
				return err
			}
			planned = append(planned, candidate.DepositWalletID)
			page.Scanned++
			if status == models.EVMSweepItemStatusSkipped {
				page.Skipped++
			} else {
				page.Enrolled++
			}
		}
		if err := quarantine.Clear(tx, quarantine.SweepPlanning, &session.ChainAssetID, planned...); err != nil {
			return err
		}

		completed := !hasMore
		var nextCursor *uuid.UUID
		if len(ids) > 0 {
			value := ids[len(ids)-1]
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
		} else {
			// Progress refunds the budget: only claims in a row that plan nothing spend it (1 is this claim).
			updates["attempt_count"] = 1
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
	if err != nil && poisoned != nil && !quarantine.Transient(err) {
		// The page rolled back, so the wallet's failure is recorded on its own; once set aside, pages pass it.
		asset := lease.ChainAssetID
		if recordErr := quarantine.Fail(s.db.WithContext(ctx), quarantine.Item{
			Lane: quarantine.SweepPlanning, ID: poisoned.DepositWalletID,
			BlockchainID: lease.BlockchainID, ChainAssetID: &asset,
		}, planningFailureCode(err)); recordErr != nil {
			return PlanningPage{}, errors.Join(err, recordErr)
		}
	}
	if err != nil {
		return PlanningPage{}, err
	}
	if outcomeErr != nil {
		return PlanningPage{}, outcomeErr
	}
	return page, nil
}

func planningFailureCode(err error) string {
	if errors.Is(err, ErrCustodyIdentity) {
		return "custody_identity_inconsistent"
	}
	return quarantine.Code("planning_item_refused", err)
}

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
	return lease.SessionID != uuid.Nil &&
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

func lockPlanningAuthority(
	tx *gorm.DB, session planningSessionRow,
) (planningPolicyRow, ProtocolProfile, error) {
	return lockSweepAuthority(tx, session, true)
}

// capability false: in-flight work, whose amounts and hold are fixed, finishes after a person stopped the asset.
func lockSweepAuthority(
	tx *gorm.DB, session planningSessionRow, capability bool,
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
		  FROM db_time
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
		 WHERE asset.amount_model = 'atomic_integer' AND asset.decimals IS NOT NULL
		   AND asset_state.state = 'active' AND (asset_state.sweep_enabled OR NOT ?)
		   -- Revisions only add assets, so a session pinned before an admission still holds.
		   AND asset_state.allowlist_revision >= ?
		   AND asset_state.allowlist_revision = `+sqlfrag.LatestActivatedAllowlistRevision("blockchain.id", "db_time.now")+`
		   AND native_state.state = 'active' AND (native_state.sweep_enabled OR NOT ?)
		   AND native_state.allowlist_revision >= ?
		   AND native_asset.amount_model = 'atomic_integer' AND native_asset.decimals IS NOT NULL
		   AND runtime.activated_at <= db_time.now AND signer.activated_at <= db_time.now
		   AND `+treasuryColumn+` = ?
		   AND `+treasuryColumn+` <> ?
		   AND chain.code ~ ?
		 FOR SHARE OF blockchain, chain, asset, asset_state, native_asset,
		              native_state, runtime, signer
	`, session.BlockchainID, session.ChainAssetID,
		capability, session.AllowlistRevision, capability, session.AllowlistRevision,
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
	// The SQL regex cannot check that an evm-<n> suffix equals the runtime reference.
	if err := profile.validateChainCode(row.ChainCode, row.Reference); err != nil {
		return planningPolicyRow{}, ProtocolProfile{}, err
	}
	if row.Namespace != profile.Namespace {
		return planningPolicyRow{}, ProtocolProfile{}, ErrPolicyDrift
	}
	return row, profile, nil
}

// sameDigest false admits a session planned under an earlier policy, or none now, for work whose amounts are fixed.
func lockSweepPolicy(tx *gorm.DB, session planningSessionRow, policies PolicySet, sameDigest bool) error {
	row, profile, err := lockSweepAuthority(tx, session, sameDigest)
	if err != nil {
		return err
	}
	if !sweepableStandards[row.Standard][profile.Namespace] {
		return fmt.Errorf(
			"%w: asset standard %q is not sweepable on %s",
			ErrPolicyUnavailable, row.Standard, profile.Namespace,
		)
	}
	if !sameDigest {
		return nil
	}
	_, digest, err := policies.resolve(
		profile.Namespace, row.Reference, row.AssetKey, row.Standard, row.Decimals,
	)
	if err != nil {
		return err
	}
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
		   AND checkpoint.allowlist_revision >= ?
		   AND `+sqlfrag.HealthyCheckpoint+`
		 FOR KEY SHARE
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
	insert := func(status models.EVMSweepItemStatus, skipReason *string) (int64, error) {
		result := tx.Exec(`
			WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
			INSERT INTO evm_sweep_items (
				id, session_id, blockchain_id, chain_asset_id,
				deposit_wallet_id, source_address, derivation_path, status,
				skip_reason_code, created_at, updated_at
			)
			SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, db_time.now, db_time.now
			  FROM db_time
			ON CONFLICT DO NOTHING
		`, itemID, session.SessionID, session.BlockchainID,
			session.ChainAssetID, candidate.DepositWalletID, candidate.SourceAddress,
			candidate.DerivationPath, status, skipReason)
		return result.RowsAffected, result.Error
	}
	enrolled, err := insert(models.EVMSweepItemStatusQueued, nil)
	if err != nil {
		return "", fmt.Errorf("enroll EVM sweep planning item: %w", err)
	}
	// Read back only on a conflict: a lookup cached while the table was small kept reading it whole as it grew.
	if enrolled == 1 {
		return models.EVMSweepItemStatusQueued, nil
	}

	var existing models.EVMSweepItem
	lookup := tx.Select("id", "status", "skip_reason_code").
		Where("session_id = ? AND deposit_wallet_id = ?", session.SessionID, candidate.DepositWalletID).
		Take(&existing)
	if errors.Is(lookup.Error, gorm.ErrRecordNotFound) {
		reason := "address_lane_busy"
		if _, err := insert(models.EVMSweepItemStatusSkipped, &reason); err != nil {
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
