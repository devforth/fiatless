package evmoutbound

import (
	"context"
	"errors"
	"fmt"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/outbound"
	"fiatless/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrCanonicalCheckpointUnavailable = errors.New("canonical EVM checkpoint is unavailable")
	ErrCanonicalSendAdmissionDenied   = errors.New("canonical EVM send admission is unavailable")
	ErrProjectInsolvent               = errors.New("the project's posted balance no longer covers its holds")
)

// Reconciliation must not substitute newly derived reservation evidence for these immutable values.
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

// Account locks serialize this final read with reorg reversals and new postings; send only from the callback.
func (s *Store) WithCanonicalSendAuthorization(
	ctx context.Context,
	request CanonicalSendRequest,
	send func(context.Context) error,
) error {
	if s == nil || s.db == nil || ctx == nil || !validCanonicalSendRequest(request) || send == nil {
		return errors.New("invalid canonical EVM send authorization")
	}
	authorizationContext, cancel := context.WithTimeout(
		ctx, scan.ReorgFenceWaitTimeout-outboundPersistenceTimeout,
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
		// Bytes a node may already hold are public: refusing them stops no one, as the evicted re-send knows.
		if admission.Public {
			return send(authorizationContext)
		}
		if err := lockCanonicalSendAccounts(tx, admission); err != nil {
			return err
		}
		// READ COMMITTED snapshots per statement: keep this after the account locks so an in-flight reversal is seen.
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
		   AND checkpoint.allowlist_revision = `+sqlfrag.LatestActivatedAllowlistRevision("checkpoint.blockchain_id")+`
		   AND `+sqlfrag.HealthyCheckpoint+`
		 FOR KEY SHARE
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
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	Kind         string    `gorm:"column:kind"`
	AssetID      uuid.UUID `gorm:"column:withdrawal_asset_id"`
	// None for a sweep, which holds its fee alone.
	PrincipalAccountID uuid.UUID
	PrincipalAssetID   uuid.UUID
	FeeAccountID       uuid.UUID `gorm:"column:fee_account_id"`
	FeeAssetID         uuid.UUID `gorm:"column:fee_asset_id"`
	AttemptWorker      string    `gorm:"column:attempt_worker"`
	// An earlier attempt of these bytes is not a proven no-send: a node may hold them.
	Public bool `gorm:"column:public"`
}

// The accounts a send's holds are on: its fee's, and its principal's unless it holds none.
func (admission canonicalSendAdmission) accountIDs() []uuid.UUID {
	accountIDs := []uuid.UUID{admission.FeeAccountID}
	if admission.PrincipalAccountID != uuid.Nil && admission.PrincipalAccountID != admission.FeeAccountID {
		accountIDs = append(accountIDs, admission.PrincipalAccountID)
	}
	return accountIDs
}

func lockCanonicalSendAdmission(
	tx *gorm.DB,
	checkpoint canonicalCheckpointAuthorization,
	request CanonicalSendRequest,
) (canonicalSendAdmission, error) {
	isInitial := request.ReconciliationCaseID == uuid.Nil
	var admission canonicalSendAdmission
	result := tx.Raw(`
		SELECT withdrawal.blockchain_id,
		       withdrawal.kind,
		       withdrawal.chain_asset_id AS withdrawal_asset_id,
		       fee.project_asset_account_id AS fee_account_id,
		       fee.chain_asset_id AS fee_asset_id,
		       attempt.worker_id AS attempt_worker,
		       EXISTS (
		           SELECT 1
		             FROM outbound_broadcast_attempts AS earlier
		            WHERE earlier.signed_transaction_intent_id = attempt.signed_transaction_intent_id
		              AND earlier.id <> attempt.id
		              AND NOT (earlier.status = 'rejected' AND earlier.safe_context = ?::jsonb)
		       ) AS public
		  FROM outbound_broadcast_attempts AS attempt
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = attempt.signed_transaction_intent_id
		   AND intent.withdrawal_id = attempt.withdrawal_id
		   AND intent.blockchain_id = attempt.blockchain_id
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = intent.withdrawal_id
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
		  JOIN blockchains AS blockchain
		    ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS configured_chain
		    ON configured_chain.id = blockchain.chain_id
		   AND configured_chain.is_active
		  JOIN chain_runtime_identities AS runtime
		    ON runtime.blockchain_id = withdrawal.blockchain_id
		   AND runtime.namespace = 'eip155'
		   AND runtime.reference ~ '^[1-9][0-9]*$'
		  JOIN chain_signer_bindings AS signer
		    ON signer.blockchain_id = withdrawal.blockchain_id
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
		   AND (withdrawal.kind = 'sweep' OR asset_state.withdraw_enabled)
		   AND asset_state.allowlist_revision >= withdrawal.allowlist_revision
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
		   AND (withdrawal.kind = 'sweep' OR native_state.withdraw_enabled)
		   AND native_state.allowlist_revision >= withdrawal.allowlist_revision
		  JOIN withdrawal_reservations AS fee
		    ON fee.id = ?
		   AND fee.reservation_token = ?
		   AND fee.withdrawal_id = withdrawal.id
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
		   AND allocation.address = `+laneAddress("withdrawal")+`
		   AND allocation.nonce::text = intent.protocol_identity ->> 'nonce'
		   AND allocation.broadcast_at IS NULL
		   AND intent.signer_key_reference = CASE WHEN withdrawal.kind = 'sweep'
		       THEN 'local-deposit-key-v1:' || withdrawal.source_wallet_id::text
		       ELSE 'local-chain-signer-binding-v1:' || withdrawal.blockchain_id::text END
		   AND withdrawal.status = 'signing'
		   AND withdrawal.tx_hash IS NULL
		   AND withdrawal.broadcast_at IS NULL
		   AND withdrawal.allowlist_revision <= ?
		   -- As outbound.ExecutionSource holds it: the asset's state, then its enabled policy row.
		   AND (withdrawal.kind <> 'sweep' OR EXISTS (
		       SELECT 1 FROM chain_asset_states AS swept_state
		         JOIN chain_sweep_policies AS policy
		           ON policy.chain_asset_id = swept_state.chain_asset_id
		          AND policy.blockchain_id = swept_state.blockchain_id AND policy.enabled
		        WHERE swept_state.chain_asset_id = withdrawal.chain_asset_id
		          AND swept_state.blockchain_id = withdrawal.blockchain_id
		          FOR SHARE))
		   AND asset_state.allowlist_revision = `+sqlfrag.LatestActivatedAllowlistRevision("withdrawal.blockchain_id")+`
		   AND (
		       configured_chain.code IN ('ethereum', 'bsc') OR
		       (configured_chain.code = 'evm-' || runtime.reference AND
		        configured_chain.code ~ '^evm-[1-9][0-9]*$')
		   )
		   AND lower(signer.main_address) ~ '^0x[0-9a-f]{40}$'
		   AND lower(signer.main_address) <> '0x0000000000000000000000000000000000000000'
		   AND intent.protocol_identity ->> 'chain_id' = runtime.reference
		   AND intent.protocol_identity ->> 'from_address' = `+laneAddress("withdrawal")+`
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
		   ) = CASE WHEN withdrawal.kind = 'sweep' THEN 1 ELSE 2 END
		 FOR SHARE OF configured_chain, runtime, signer, asset, asset_state,
		              native_asset, native_state, withdrawal, intent, allocation, nonce_state,
		              attempt, fee
	`, broadcastAttemptDeferredSafeContext, request.FeeReservationID, request.FeeReservationToken,
		request.MaximumFeeAmount, request.BroadcastAttemptID, request.BroadcastAttemptToken,
		request.SignedTransactionIntentID, request.WithdrawalID, request.BlockchainID,
		request.NonceAllocationID, request.WithdrawalFencingToken,
		checkpoint.Revision, isInitial, broadcastAttemptInitialSafeContext, isInitial,
		request.ReconciliationCaseID, request.ReconciliationFencingToken,
		reconciliationRebroadcastStartedContext).Scan(&admission)
	if result.Error != nil {
		return canonicalSendAdmission{}, fmt.Errorf("lock canonical EVM send admission: %w", result.Error)
	}
	if result.RowsAffected != 1 ||
		admission.BlockchainID != request.BlockchainID ||
		admission.FeeAccountID == uuid.Nil || admission.FeeAssetID == uuid.Nil || admission.AttemptWorker == "" {
		return canonicalSendAdmission{}, ErrCanonicalSendAdmissionDenied
	}
	// A sweep holds no principal; every other kind sends only under its own.
	if (admission.Kind == string(models.WithdrawalKindSweep)) != (request.PrincipalReservationID == uuid.Nil) {
		return canonicalSendAdmission{}, ErrCanonicalSendAdmissionDenied
	}
	if request.PrincipalReservationID != uuid.Nil {
		var principal struct {
			AccountID uuid.UUID `gorm:"column:project_asset_account_id"`
			AssetID   uuid.UUID `gorm:"column:chain_asset_id"`
		}
		held := tx.Raw(`
			SELECT project_asset_account_id, chain_asset_id
			  FROM withdrawal_reservations
			 WHERE id = ? AND reservation_token = ? AND withdrawal_id = ? AND blockchain_id = ?
			   AND chain_asset_id = ? AND purpose = 'principal' AND amount::text = ? AND status = 'active'
			   AND withdrawal_fencing_token = ?
			 FOR SHARE
		`, request.PrincipalReservationID, request.PrincipalReservationToken, request.WithdrawalID,
			request.BlockchainID, admission.AssetID, request.PrincipalAmount,
			request.WithdrawalFencingToken).Scan(&principal)
		if held.Error != nil {
			return canonicalSendAdmission{}, fmt.Errorf("lock the canonical EVM send's principal: %w", held.Error)
		}
		if held.RowsAffected != 1 || principal.AccountID == uuid.Nil || principal.AssetID == uuid.Nil {
			return canonicalSendAdmission{}, ErrCanonicalSendAdmissionDenied
		}
		admission.PrincipalAccountID, admission.PrincipalAssetID = principal.AccountID, principal.AssetID
	}
	if !isInitial {
		var lockedCase struct {
			ID uuid.UUID `gorm:"column:id"`
		}
		caseResult := tx.Raw(`
			SELECT id
			  FROM outbound_reconciliation_cases
			 WHERE id = ?
			   AND blockchain_id = ?
			   AND withdrawal_id = ?
			   AND signed_transaction_intent_id = ?
			   AND status = 'running'
			   AND lease_owner = ?
			   AND lease_fencing_token = ?
			   AND lease_expires_at > clock_timestamp()
			 FOR SHARE
		`, request.ReconciliationCaseID, request.BlockchainID,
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
	accountIDs := admission.accountIDs()
	var accounts []canonicalSendAccount
	result := tx.Raw(`
		SELECT id, chain_asset_id, status, status_reason_code
		  FROM project_asset_accounts
		 WHERE id IN ?
		   AND blockchain_id = ?
		 ORDER BY id
		 FOR UPDATE
	`, accountIDs, admission.BlockchainID).Scan(&accounts)
	if result.Error != nil {
		return fmt.Errorf("lock canonical EVM send accounts: %w", result.Error)
	}
	if len(accounts) != len(accountIDs) {
		return ErrCanonicalSendAdmissionDenied
	}
	byID := make(map[uuid.UUID]canonicalSendAccount, len(accounts))
	for _, account := range accounts {
		if account.Status == "frozen" {
			return outbound.ErrAccountFrozen
		}
		if account.ID == uuid.Nil || account.ChainAssetID == uuid.Nil || account.Status != "active" ||
			account.StatusReasonCode != nil {
			return ErrCanonicalSendAdmissionDenied
		}
		byID[account.ID] = account
	}
	if (admission.PrincipalAccountID != uuid.Nil &&
		byID[admission.PrincipalAccountID].ChainAssetID != admission.PrincipalAssetID) ||
		byID[admission.FeeAccountID].ChainAssetID != admission.FeeAssetID {
		return ErrCanonicalSendAdmissionDenied
	}
	return nil
}

func requireCanonicalSendSolvency(tx *gorm.DB, admission canonicalSendAdmission) error {
	accountIDs := admission.accountIDs()
	type solvencyRow struct {
		ID      uuid.UUID `gorm:"column:id"`
		Covered bool      `gorm:"column:covered"`
		Fenced  bool      `gorm:"column:fenced"`
	}
	var rows []solvencyRow
	result := tx.Raw(`
		SELECT account.id,
		       COALESCE((
		           SELECT balance.posted FROM project_asset_account_balances AS balance
		            WHERE balance.project_asset_account_id = account.id
		       ), 0) >= COALESCE((
		           SELECT SUM(hold.amount)
		             FROM active_project_asset_holds AS hold
		            WHERE hold.project_asset_account_id = account.id
		       ), 0) AS covered,
		       EXISTS (
		           SELECT 1
		             FROM outbound_canonical_reorg_account_fences AS fence
		             JOIN outbound_canonical_reorg_cases AS reorg_case
		               ON reorg_case.id = fence.case_id
		            WHERE fence.project_asset_account_id = account.id
		              AND reorg_case.status <> 'resolved'
		       ) AS fenced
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
	// A fence first: a reversal under way is why a balance reads short.
	for _, row := range rows {
		if row.ID == uuid.Nil {
			return ErrCanonicalSendAdmissionDenied
		}
		if row.Fenced {
			return outbound.ErrAccountFrozen
		}
	}
	for _, row := range rows {
		if !row.Covered {
			return ErrProjectInsolvent
		}
	}
	return nil
}

// What a refused send records: the project's refusal, the payout's own admission, or else the scanner's back-pressure.
func sendRefusalCode(err error) string {
	switch {
	case errors.Is(err, ErrProjectInsolvent):
		return projectInsolventCode
	case errors.Is(err, outbound.ErrAccountFrozen):
		return outbound.AccountFrozenCode
	case errors.Is(err, ErrCanonicalSendAdmissionDenied):
		return canonicalSendNotAdmittedCode
	default:
		return canonicalSendDeferredCode
	}
}

// Refused for the project's sake: past the bound such a case parks with this code.
func parksRefusedSend(code string) bool {
	return code == projectInsolventCode || code == outbound.AccountFrozenCode
}

func validSendRefusalCode(code string) bool {
	return code == canonicalSendDeferredCode || code == canonicalSendNotAdmittedCode || parksRefusedSend(code)
}

// A principal hold is whole, or absent altogether (a sweep's); the admission checks which the row's kind needs.
func validPrincipalHold(id, token uuid.UUID, amount string) bool {
	if id == uuid.Nil {
		return token == uuid.Nil && amount == ""
	}
	principal, err := ledger.ParseExactAmount(amount)
	return token != uuid.Nil && err == nil && !principal.IsZero() && principal.Coefficient().Sign() > 0
}

func validCanonicalSendRequest(request CanonicalSendRequest) bool {
	if request.BlockchainID == uuid.Nil || request.WithdrawalID == uuid.Nil ||
		request.WithdrawalFencingToken <= 0 || request.SignedTransactionIntentID == uuid.Nil ||
		request.NonceAllocationID == uuid.Nil || request.BroadcastAttemptID == uuid.Nil ||
		request.BroadcastAttemptToken == uuid.Nil || request.FeeReservationID == uuid.Nil ||
		request.FeeReservationToken == uuid.Nil || !validPrincipalHold(request.PrincipalReservationID,
		request.PrincipalReservationToken, request.PrincipalAmount) {
		return false
	}
	fee, feeErr := ledger.ParseExactAmount(request.MaximumFeeAmount)
	if feeErr != nil || fee.IsZero() || fee.Coefficient().Sign() < 0 {
		return false
	}
	if request.ReconciliationCaseID == uuid.Nil {
		return request.ReconciliationFencingToken == 0
	}
	return request.ReconciliationFencingToken > 0
}
