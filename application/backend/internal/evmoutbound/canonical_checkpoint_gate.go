package evmoutbound

import (
	"context"
	"errors"
	"fmt"

	"fiatless/internal/chainsync/evm/live"
	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrCanonicalCheckpointUnavailable = errors.New("canonical EVM checkpoint is unavailable")
	ErrCanonicalSendAdmissionDenied   = errors.New("canonical EVM send admission is unavailable")
)

// CanonicalSendRequest identifies the exact persisted attempt and both exact
// holds that a caller proposes to put on the network. Reconciliation must not
// substitute newly-derived reservation evidence for these immutable values.
type CanonicalSendRequest struct {
	BlockchainID               uuid.UUID
	WithdrawalID               uuid.UUID
	WithdrawalFencingToken     int64
	SignedTransactionIntentID  uuid.UUID
	NonceAllocationID          uuid.UUID
	BroadcastAttemptID         uuid.UUID
	BroadcastAttemptToken      uuid.UUID
	PrincipalReservationID     uuid.UUID
	PrincipalReservationToken  uuid.UUID
	PrincipalAmount            string
	FeeReservationID           uuid.UUID
	FeeReservationToken        uuid.UUID
	MaximumFeeAmount           string
	ReconciliationCaseID       uuid.UUID
	ReconciliationFencingToken int64
}

func (attempt PreparedSignedAttempt) canonicalSendRequest(blockchainID uuid.UUID) CanonicalSendRequest {
	return CanonicalSendRequest{
		BlockchainID: blockchainID, WithdrawalID: attempt.WithdrawalID,
		WithdrawalFencingToken:    attempt.WithdrawalFencingToken,
		SignedTransactionIntentID: attempt.SignedTransactionIntentID,
		NonceAllocationID:         attempt.NonceAllocationID,
		BroadcastAttemptID:        attempt.BroadcastAttemptID,
		BroadcastAttemptToken:     attempt.BroadcastAttemptToken,
		PrincipalReservationID:    attempt.PrincipalReservationID,
		PrincipalReservationToken: attempt.PrincipalReservationToken,
		PrincipalAmount:           attempt.PrincipalAmount,
		FeeReservationID:          attempt.FeeReservationID,
		FeeReservationToken:       attempt.FeeReservationToken,
		MaximumFeeAmount:          attempt.MaximumFeeAmount,
	}
}

func (prepared PreparedReconciliationRebroadcast) canonicalSendRequest() CanonicalSendRequest {
	return CanonicalSendRequest{
		BlockchainID: prepared.BlockchainID, WithdrawalID: prepared.WithdrawalID,
		WithdrawalFencingToken:     prepared.WithdrawalFencingToken,
		SignedTransactionIntentID:  prepared.SignedTransactionIntentID,
		NonceAllocationID:          prepared.NonceAllocationID,
		BroadcastAttemptID:         prepared.BroadcastAttemptID,
		BroadcastAttemptToken:      prepared.BroadcastAttemptToken,
		PrincipalReservationID:     prepared.PrincipalReservationID,
		PrincipalReservationToken:  prepared.PrincipalReservationToken,
		PrincipalAmount:            prepared.PrincipalAmount,
		FeeReservationID:           prepared.FeeReservationID,
		FeeReservationToken:        prepared.FeeReservationToken,
		MaximumFeeAmount:           prepared.MaximumFeeAmount,
		ReconciliationCaseID:       prepared.CaseID,
		ReconciliationFencingToken: prepared.ReconciliationFencingToken,
	}
}

// WithCanonicalSendAuthorization holds a shared lock on a caught-up canonical
// checkpoint and revalidates the exact signed attempt against current runtime,
// allowlist, signer, account, hold, and ledger state. Account locks serialize
// this final aggregate read with reorg reversals and every new posting/hold.
// The callback is invoked only after every database-owned condition succeeds.
func (s *Store) WithCanonicalSendAuthorization(
	ctx context.Context,
	request CanonicalSendRequest,
	send func(context.Context) error,
) error {
	if s == nil || s.db == nil || ctx == nil || !validCanonicalSendRequest(request) || send == nil {
		return errors.New("invalid canonical EVM send authorization")
	}
	authorizationContext, cancel := context.WithTimeout(
		ctx, live.ReorgFenceWaitTimeout-outboundPersistenceTimeout,
	)
	defer cancel()
	return s.db.WithContext(authorizationContext).Transaction(func(tx *gorm.DB) error {
		checkpoint, err := lockCaughtUpCanonicalCheckpoint(tx, request.BlockchainID)
		if err != nil {
			return err
		}
		admission, err := lockCanonicalSendAdmission(tx, checkpoint, request)
		if err != nil {
			return err
		}
		if err := lockCanonicalSendAccounts(tx, admission); err != nil {
			return err
		}
		// PostgreSQL READ COMMITTED takes a fresh snapshot per statement. Keep
		// this aggregate in the statement after account locking so a reversal
		// that was already in flight is visible after its lock wait completes.
		if err := requireCanonicalSendSolvency(tx, admission); err != nil {
			return err
		}
		return send(authorizationContext)
	})
}

type canonicalCheckpointAuthorization struct {
	ID       uuid.UUID `gorm:"column:id"`
	Revision int64     `gorm:"column:allowlist_revision"`
}

func lockCaughtUpCanonicalCheckpoint(
	tx *gorm.DB,
	blockchainID uuid.UUID,
) (canonicalCheckpointAuthorization, error) {
	var checkpoint canonicalCheckpointAuthorization
	result := tx.Raw(`
		SELECT checkpoint.id, checkpoint.allowlist_revision
		  FROM chain_sync_checkpoints AS checkpoint
		 WHERE checkpoint.blockchain_id = ?
		   AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND checkpoint.allowlist_revision = (
		       SELECT revision.revision
		         FROM asset_allowlist_revisions AS revision
		        WHERE revision.blockchain_id = checkpoint.blockchain_id
		          AND revision.activated_at <= clock_timestamp()
		        ORDER BY revision.revision DESC
		        LIMIT 1
		   )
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
		 FOR SHARE
	`, blockchainID).Scan(&checkpoint)
	if result.Error != nil {
		return canonicalCheckpointAuthorization{}, fmt.Errorf("authorize canonical EVM network send: %w", result.Error)
	}
	if result.RowsAffected != 1 || checkpoint.ID == uuid.Nil || checkpoint.Revision <= 0 {
		return canonicalCheckpointAuthorization{}, ErrCanonicalCheckpointUnavailable
	}
	return checkpoint, nil
}

type canonicalSendAdmission struct {
	ProjectID          uuid.UUID `gorm:"column:project_id"`
	BlockchainID       uuid.UUID `gorm:"column:blockchain_id"`
	PrincipalAccountID uuid.UUID `gorm:"column:principal_account_id"`
	PrincipalAssetID   uuid.UUID `gorm:"column:principal_asset_id"`
	FeeAccountID       uuid.UUID `gorm:"column:fee_account_id"`
	FeeAssetID         uuid.UUID `gorm:"column:fee_asset_id"`
	AttemptWorker      string    `gorm:"column:attempt_worker"`
}

func lockCanonicalSendAdmission(
	tx *gorm.DB,
	checkpoint canonicalCheckpointAuthorization,
	request CanonicalSendRequest,
) (canonicalSendAdmission, error) {
	isInitial := request.ReconciliationCaseID == uuid.Nil
	var admission canonicalSendAdmission
	result := tx.Raw(`
		SELECT withdrawal.project_id,
		       withdrawal.blockchain_id,
		       principal.project_asset_account_id AS principal_account_id,
		       principal.chain_asset_id AS principal_asset_id,
		       fee.project_asset_account_id AS fee_account_id,
		       fee.chain_asset_id AS fee_asset_id,
		       attempt.worker_id AS attempt_worker
		  FROM outbound_broadcast_attempts AS attempt
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = attempt.signed_transaction_intent_id
		   AND intent.withdrawal_id = attempt.withdrawal_id
		   AND intent.blockchain_id = attempt.blockchain_id
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = intent.withdrawal_id
		   AND withdrawal.project_id = intent.project_id
		   AND withdrawal.blockchain_id = intent.blockchain_id
		   AND withdrawal.chain_asset_id = intent.chain_asset_id
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_nonce_allocation_id
		   AND allocation.withdrawal_id = intent.withdrawal_id
		   AND allocation.blockchain_id = intent.blockchain_id
		  JOIN evm_account_nonce_states AS nonce_state
		    ON nonce_state.id = allocation.nonce_state_id
		   AND nonce_state.blockchain_id = allocation.blockchain_id
		   AND nonce_state.address = allocation.address
		  JOIN projects AS project
		    ON project.id = withdrawal.project_id
		   AND project.status = 'active'
		  JOIN blockchains AS blockchain
		    ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS configured_chain
		    ON configured_chain.id = blockchain.chain_id
		   AND configured_chain.is_active
		  JOIN chain_runtime_identities AS runtime
		    ON runtime.blockchain_id = withdrawal.blockchain_id
		   AND runtime.namespace = 'eip155'
		   AND runtime.reference ~ '^[1-9][0-9]*$'
		   AND runtime.activated_at <= clock_timestamp()
		  JOIN chain_signer_bindings AS signer
		    ON signer.blockchain_id = withdrawal.blockchain_id
		   AND signer.activated_at <= clock_timestamp()
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id
		   AND asset.blockchain_id = withdrawal.blockchain_id
		   AND asset.standard IN ('native', 'evm_erc20')
		   AND asset.amount_model = 'atomic_integer'
		   AND asset.decimals IS NOT NULL
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.blockchain_id = asset.blockchain_id
		   AND asset_state.state = 'active'
		   AND asset_state.withdraw_enabled
		   AND asset_state.allowlist_revision = withdrawal.allowlist_revision
		  JOIN chain_assets AS native_asset
		    ON native_asset.blockchain_id = withdrawal.blockchain_id
		   AND native_asset.coin_id = configured_chain.native_coin_id
		   AND native_asset.standard = 'native'
		   AND native_asset.amount_model = 'atomic_integer'
		   AND native_asset.decimals IS NOT NULL
		  JOIN chain_asset_states AS native_state
		    ON native_state.chain_asset_id = native_asset.id
		   AND native_state.blockchain_id = native_asset.blockchain_id
		   AND native_state.state = 'active'
		   AND native_state.withdraw_enabled
		   AND native_state.allowlist_revision = withdrawal.allowlist_revision
		  JOIN withdrawal_reservations AS principal
		    ON principal.id = ?
		   AND principal.reservation_token = ?
		   AND principal.withdrawal_id = withdrawal.id
		   AND principal.project_id = withdrawal.project_id
		   AND principal.blockchain_id = withdrawal.blockchain_id
		   AND principal.chain_asset_id = withdrawal.chain_asset_id
		   AND principal.purpose = 'principal'
		   AND principal.amount::text = ?
		   AND principal.status = 'active'
		   AND principal.withdrawal_fencing_token = intent.withdrawal_fencing_token
		  JOIN withdrawal_reservations AS fee
		    ON fee.id = ?
		   AND fee.reservation_token = ?
		   AND fee.withdrawal_id = withdrawal.id
		   AND fee.project_id = withdrawal.project_id
		   AND fee.blockchain_id = withdrawal.blockchain_id
		   AND fee.chain_asset_id = native_asset.id
		   AND fee.purpose = 'network_fee'
		   AND fee.amount::text = ?
		   AND fee.status = 'active'
		   AND fee.withdrawal_fencing_token = intent.withdrawal_fencing_token
		 WHERE attempt.id = ?
		   AND attempt.attempt_token = ?
		   AND attempt.signed_transaction_intent_id = ?
		   AND attempt.withdrawal_id = ?
		   AND attempt.blockchain_id = ?
		   AND attempt.status = 'started'
		   AND attempt.provider_reference IS NULL
		   AND attempt.safe_error_code IS NULL
		   AND attempt.completed_at IS NULL
		   AND attempt.withdrawal_fencing_token = intent.withdrawal_fencing_token
		   AND intent.evm_nonce_allocation_id = ?
		   AND intent.protocol = 'evm'
		   AND intent.withdrawal_fencing_token = ?
		   AND intent.withdrawal_fencing_token = withdrawal.lease_fencing_token
		   AND allocation.withdrawal_fencing_token = intent.withdrawal_fencing_token
		   AND allocation.address = lower(signer.main_address)
		   AND allocation.nonce::text = intent.protocol_identity ->> 'nonce'
		   AND allocation.broadcast_at IS NULL
		   AND intent.signer_key_reference = 'local-chain-signer-binding-v1:' || withdrawal.blockchain_id::text
		   AND intent.signer_key_version = 'local-signer-v1'
		   AND withdrawal.status = 'signing'
		   AND withdrawal.tx_hash IS NULL
		   AND withdrawal.broadcast_at IS NULL
		   AND withdrawal.allowlist_revision = ?
		   AND withdrawal.allowlist_revision = (
		       SELECT revision.revision
		         FROM asset_allowlist_revisions AS revision
		        WHERE revision.blockchain_id = withdrawal.blockchain_id
		          AND revision.activated_at <= clock_timestamp()
		        ORDER BY revision.revision DESC
		        LIMIT 1
		   )
		   AND (
		       configured_chain.code IN ('ethereum', 'bsc') OR
		       (configured_chain.code = 'evm-' || runtime.reference AND
		        configured_chain.code ~ '^evm-[1-9][0-9]*$')
		   )
		   AND lower(signer.main_address) ~ '^0x[0-9a-f]{40}$'
		   AND lower(signer.main_address) <> '0x0000000000000000000000000000000000000000'
		   AND intent.protocol_identity ->> 'chain_id' = runtime.reference
		   AND intent.protocol_identity ->> 'from_address' = lower(signer.main_address)
		   AND intent.protocol_identity ->> 'to' = lower(withdrawal.destination_address)
		   AND CASE
		       WHEN asset.standard = 'native' THEN
		           COALESCE(intent.protocol_identity ->> 'asset_contract', '') = ''
		       ELSE
		           intent.protocol_identity ->> 'asset_contract' =
		           lower(asset.identity ->> 'contract_address')
		   END
		   AND CASE
		       WHEN intent.protocol_identity ->> 'amount_atomic' ~ '^[1-9][0-9]*$' THEN
		           (intent.protocol_identity ->> 'amount_atomic')::numeric =
		           withdrawal.amount * power(10::numeric, asset.decimals)
		       ELSE false
		   END
		   AND (
		       (? AND attempt.reconciliation_case_id IS NULL AND
		        attempt.reconciliation_fencing_token IS NULL AND
		        attempt.attempt_number = 1 AND attempt.safe_context = ?::jsonb AND
		        allocation.status = 'signed' AND
		        withdrawal.lease_owner = attempt.worker_id AND
		        withdrawal.lease_expires_at > clock_timestamp()) OR
		       (NOT ? AND attempt.reconciliation_case_id = ? AND
		        attempt.reconciliation_fencing_token = ? AND
		        attempt.attempt_number > 1 AND attempt.safe_context = ?::jsonb AND
		        allocation.status = 'reconciliation_required')
		   )
		   AND (
		       SELECT count(*)
		         FROM withdrawal_reservations AS active_hold
		        WHERE active_hold.withdrawal_id = withdrawal.id
		          AND active_hold.status = 'active'
		   ) = 2
		 FOR SHARE OF project, configured_chain, runtime, signer, asset, asset_state,
		              native_asset, native_state, withdrawal, intent, allocation, nonce_state,
		              attempt, principal, fee
	`, request.PrincipalReservationID, request.PrincipalReservationToken,
		request.PrincipalAmount, request.FeeReservationID, request.FeeReservationToken,
		request.MaximumFeeAmount, request.BroadcastAttemptID, request.BroadcastAttemptToken,
		request.SignedTransactionIntentID, request.WithdrawalID, request.BlockchainID,
		request.NonceAllocationID, request.WithdrawalFencingToken,
		checkpoint.Revision, isInitial, broadcastAttemptInitialSafeContext, isInitial,
		request.ReconciliationCaseID, request.ReconciliationFencingToken,
		reconciliationRebroadcastStartedContext).Scan(&admission)
	if result.Error != nil {
		return canonicalSendAdmission{}, fmt.Errorf("lock canonical EVM send admission: %w", result.Error)
	}
	if result.RowsAffected != 1 || admission.ProjectID == uuid.Nil ||
		admission.BlockchainID != request.BlockchainID || admission.PrincipalAccountID == uuid.Nil ||
		admission.FeeAccountID == uuid.Nil || admission.PrincipalAssetID == uuid.Nil ||
		admission.FeeAssetID == uuid.Nil || admission.AttemptWorker == "" {
		return canonicalSendAdmission{}, ErrCanonicalSendAdmissionDenied
	}
	if !isInitial {
		var lockedCase struct {
			ID uuid.UUID `gorm:"column:id"`
		}
		caseResult := tx.Raw(`
			SELECT id
			  FROM outbound_reconciliation_cases
			 WHERE id = ?
			   AND project_id = ?
			   AND blockchain_id = ?
			   AND withdrawal_id = ?
			   AND signed_transaction_intent_id = ?
			   AND status = 'running'
			   AND lease_owner = ?
			   AND lease_fencing_token = ?
			   AND lease_expires_at > clock_timestamp()
			 FOR SHARE
		`, request.ReconciliationCaseID, admission.ProjectID, request.BlockchainID,
			request.WithdrawalID, request.SignedTransactionIntentID,
			admission.AttemptWorker, request.ReconciliationFencingToken).Scan(&lockedCase)
		if caseResult.Error != nil {
			return canonicalSendAdmission{}, fmt.Errorf("lock canonical EVM reconciliation send admission: %w", caseResult.Error)
		}
		if caseResult.RowsAffected != 1 || lockedCase.ID != request.ReconciliationCaseID {
			return canonicalSendAdmission{}, ErrCanonicalSendAdmissionDenied
		}
	}
	return admission, nil
}

type canonicalSendAccount struct {
	ID               uuid.UUID `gorm:"column:id"`
	ChainAssetID     uuid.UUID `gorm:"column:chain_asset_id"`
	Status           string    `gorm:"column:status"`
	StatusReasonCode *string   `gorm:"column:status_reason_code"`
}

func lockCanonicalSendAccounts(tx *gorm.DB, admission canonicalSendAdmission) error {
	accountIDs := []uuid.UUID{admission.PrincipalAccountID}
	if admission.FeeAccountID != admission.PrincipalAccountID {
		accountIDs = append(accountIDs, admission.FeeAccountID)
	}
	var accounts []canonicalSendAccount
	result := tx.Raw(`
		SELECT id, chain_asset_id, status, status_reason_code
		  FROM project_asset_accounts
		 WHERE id IN ?
		   AND project_id = ?
		   AND blockchain_id = ?
		 ORDER BY id
		 FOR UPDATE
	`, accountIDs, admission.ProjectID, admission.BlockchainID).Scan(&accounts)
	if result.Error != nil {
		return fmt.Errorf("lock canonical EVM send accounts: %w", result.Error)
	}
	if len(accounts) != len(accountIDs) {
		return ErrCanonicalSendAdmissionDenied
	}
	byID := make(map[uuid.UUID]canonicalSendAccount, len(accounts))
	for _, account := range accounts {
		if account.ID == uuid.Nil || account.ChainAssetID == uuid.Nil || account.Status != "active" ||
			account.StatusReasonCode != nil {
			return ErrCanonicalSendAdmissionDenied
		}
		byID[account.ID] = account
	}
	if byID[admission.PrincipalAccountID].ChainAssetID != admission.PrincipalAssetID ||
		byID[admission.FeeAccountID].ChainAssetID != admission.FeeAssetID {
		return ErrCanonicalSendAdmissionDenied
	}
	return nil
}

func requireCanonicalSendSolvency(tx *gorm.DB, admission canonicalSendAdmission) error {
	accountIDs := []uuid.UUID{admission.PrincipalAccountID}
	if admission.FeeAccountID != admission.PrincipalAccountID {
		accountIDs = append(accountIDs, admission.FeeAccountID)
	}
	type solvencyRow struct {
		ID      uuid.UUID `gorm:"column:id"`
		Solvent bool      `gorm:"column:solvent"`
	}
	var rows []solvencyRow
	result := tx.Raw(`
		SELECT account.id,
		       COALESCE((
		           SELECT SUM(CASE WHEN posting.direction = 'credit'
		                           THEN posting.amount ELSE -posting.amount END)
		             FROM project_asset_postings AS posting
		            WHERE posting.project_asset_account_id = account.id
		       ), 0) >= COALESCE((
		           SELECT SUM(hold.amount)
		             FROM active_project_asset_holds AS hold
		            WHERE hold.project_asset_account_id = account.id
		       ), 0) AND NOT EXISTS (
		           SELECT 1
		             FROM outbound_canonical_reorg_account_fences AS fence
		             JOIN outbound_canonical_reorg_cases AS reorg_case
		               ON reorg_case.id = fence.case_id
		            WHERE fence.project_asset_account_id = account.id
		              AND reorg_case.status <> 'resolved'
		       ) AS solvent
		  FROM project_asset_accounts AS account
		 WHERE account.id IN ?
		 ORDER BY account.id
	`, accountIDs).Scan(&rows)
	if result.Error != nil {
		return fmt.Errorf("verify canonical EVM send solvency: %w", result.Error)
	}
	if len(rows) != len(accountIDs) {
		return ErrCanonicalSendAdmissionDenied
	}
	for _, row := range rows {
		if row.ID == uuid.Nil || !row.Solvent {
			return ErrCanonicalSendAdmissionDenied
		}
	}
	return nil
}

func validCanonicalSendRequest(request CanonicalSendRequest) bool {
	if request.BlockchainID == uuid.Nil || request.WithdrawalID == uuid.Nil ||
		request.WithdrawalFencingToken <= 0 || request.SignedTransactionIntentID == uuid.Nil ||
		request.NonceAllocationID == uuid.Nil || request.BroadcastAttemptID == uuid.Nil ||
		request.BroadcastAttemptToken == uuid.Nil || request.PrincipalReservationID == uuid.Nil ||
		request.PrincipalReservationToken == uuid.Nil || request.FeeReservationID == uuid.Nil ||
		request.FeeReservationToken == uuid.Nil {
		return false
	}
	principal, principalErr := ledger.ParseExactAmount(request.PrincipalAmount)
	fee, feeErr := ledger.ParseExactAmount(request.MaximumFeeAmount)
	if principalErr != nil || feeErr != nil || principal.IsZero() || fee.IsZero() ||
		principal.Coefficient().Sign() < 0 || fee.Coefficient().Sign() < 0 {
		return false
	}
	if request.ReconciliationCaseID == uuid.Nil {
		return request.ReconciliationFencingToken == 0
	}
	return request.ReconciliationFencingToken > 0
}
