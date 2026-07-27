package evmoutbound

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"time"

	"fiatless/internal/ledger"
	"fiatless/pkg/blockchains/ethereum/utils/withdrawal"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	evmV1Serializer       = "evm-go-ethereum-binary-v1"
	evmV1SignerKeyVersion = "local-signer-v1"
)

var (
	ErrInsufficientBalance = errors.New("insufficient confirmed project asset balance")
	ErrSigningFailed       = errors.New("local EVM transaction signing failed")

	providerIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)
)

// SignedAttemptEstimate is the redacted result of the RPC reads performed
// before durable preparation. It contains no endpoint or signer credentials.
type SignedAttemptEstimate struct {
	ObservedPendingNonce  uint64
	ObservedBlockPosition *int64
	GasLimit              uint64
	LegacyGasPrice        *big.Int
	MaxPriorityFeePerGas  *big.Int
	MaxFeePerGas          *big.Int
	ProviderID            string
}

// PreparedSignedAttempt is the durable, pre-network-send boundary. Signed
// bytes remain private and are copied whenever they leave this value.
type PreparedSignedAttempt struct {
	WithdrawalID           uuid.UUID
	WithdrawalFencingToken int64

	PrincipalReservationID    uuid.UUID
	PrincipalReservationToken uuid.UUID
	FeeReservationID          uuid.UUID
	FeeReservationToken       uuid.UUID
	PrincipalAmount           string
	PrincipalAmountAtomic     string
	MaximumFeeAmount          string
	MaximumFeeAtomic          string

	NonceStateID           uuid.UUID
	NonceAllocationID      uuid.UUID
	AllocationFencingToken int64
	Nonce                  uint64

	SignedTransactionIntentID uuid.UUID
	BroadcastAttemptID        uuid.UUID
	BroadcastAttemptToken     uuid.UUID
	ProviderID                string
	AttemptNumber             int
	TxHash                    string
	SignedTransactionSHA256   [sha256.Size]byte
	SignedAt                  time.Time
	BroadcastStartedAt        time.Time

	signedTransactionBytes []byte
}

func (attempt PreparedSignedAttempt) SignedTransactionBytes() []byte {
	return bytes.Clone(attempt.signedTransactionBytes)
}

type validatedSignedAttemptEstimate struct {
	observedPendingNonce  uint64
	observedBlockPosition *int64
	gasLimit              uint64
	legacyGasPrice        *big.Int
	maxPriorityFeePerGas  *big.Int
	maxFeePerGas          *big.Int
	maximumFeeAtomic      *big.Int
	providerID            string
}

// PrepareSignedAttempt atomically reserves funds, allocates a nonce, signs
// locally, persists immutable wire evidence, and opens the first broadcast
// attempt. It never performs a network send.
func (s *Store) PrepareSignedAttempt(
	ctx context.Context,
	lease Lease,
	signer withdrawal.TransactionSigner,
	estimate SignedAttemptEstimate,
) (PreparedSignedAttempt, error) {
	if err := validateLease(lease); err != nil {
		return PreparedSignedAttempt{}, err
	}
	validatedEstimate, err := validateSignedAttemptEstimate(estimate)
	if err != nil {
		return PreparedSignedAttempt{}, err
	}

	var prepared PreparedSignedAttempt
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		authoritativeLease, lockErr := lockLivePreparationLease(tx, lease)
		if lockErr != nil {
			return lockErr
		}
		execution, loadErr := loadExecution(tx, authoritativeLease)
		if loadErr != nil {
			return loadErr
		}
		if admissionErr := lockPreparationAdmission(tx, execution); admissionErr != nil {
			return admissionErr
		}

		principal, parseErr := ledger.ParseExactAmount(execution.Amount)
		if parseErr != nil {
			return errors.New("invalid durable EVM withdrawal principal")
		}
		maximumFee, feeErr := ledger.ExactAmountFromAtomic(
			validatedEstimate.maximumFeeAtomic,
			execution.NativeDecimals,
		)
		if feeErr != nil || maximumFee.IsZero() {
			return errors.New("invalid durable EVM maximum fee")
		}

		accounts, accountErr := lockPreparationAccounts(tx, execution)
		if accountErr != nil {
			return accountErr
		}
		principalAccountID, ok := accounts[execution.ChainAssetID]
		if !ok {
			return errors.New("active project principal asset account is unavailable")
		}
		feeAccountID, ok := accounts[execution.NativeChainAssetID]
		if !ok {
			return errors.New("active project native fee account is unavailable")
		}

		prepared = PreparedSignedAttempt{
			WithdrawalID:           execution.Lease.WithdrawalID,
			WithdrawalFencingToken: execution.Lease.FencingToken,
			PrincipalReservationID: uuid.New(), PrincipalReservationToken: uuid.New(),
			FeeReservationID: uuid.New(), FeeReservationToken: uuid.New(),
			PrincipalAmount: principal.String(), PrincipalAmountAtomic: execution.AmountAtomic,
			MaximumFeeAmount: maximumFee.String(), MaximumFeeAtomic: validatedEstimate.maximumFeeAtomic.String(),
			NonceStateID: uuid.New(), NonceAllocationID: uuid.New(),
			SignedTransactionIntentID: uuid.New(),
			BroadcastAttemptID:        uuid.New(), BroadcastAttemptToken: uuid.New(),
			ProviderID: validatedEstimate.providerID, AttemptNumber: 1,
		}

		if insertErr := insertPreparationReservation(
			tx, prepared.PrincipalReservationID, prepared.PrincipalReservationToken,
			execution, principalAccountID, "principal", principal,
		); insertErr != nil {
			return insertErr
		}
		if insertErr := insertPreparationReservation(
			tx, prepared.FeeReservationID, prepared.FeeReservationToken,
			execution, feeAccountID, "network_fee", maximumFee,
		); insertErr != nil {
			return insertErr
		}

		nonceStateID, stateErr := upsertPreparationNonceState(
			tx, prepared.NonceStateID, execution, validatedEstimate,
		)
		if stateErr != nil {
			return stateErr
		}
		prepared.NonceStateID = nonceStateID
		nonce, allocationFence, allocationErr := insertPreparationNonceAllocation(
			tx, prepared.NonceAllocationID, nonceStateID, execution,
		)
		if allocationErr != nil {
			return allocationErr
		}
		prepared.Nonce = nonce
		prepared.AllocationFencingToken = allocationFence

		request, requestErr := signedBuilderRequest(execution, validatedEstimate, nonce)
		if requestErr != nil {
			return requestErr
		}
		signed, signingErr := BuildSignedTransaction(signer, request)
		if signingErr != nil {
			return ErrSigningFailed
		}
		if signed.ProtocolIdentity().From != execution.MainAddress {
			return ErrSigningFailed
		}
		identity, marshalErr := json.Marshal(signed.ProtocolIdentity())
		if marshalErr != nil {
			return errors.New("encode signed EVM protocol identity")
		}
		signedAt, clockErr := preparationDatabaseTime(tx)
		if clockErr != nil {
			return clockErr
		}
		if insertErr := insertPreparationSignedIntent(
			tx, prepared.SignedTransactionIntentID, execution,
			prepared.NonceAllocationID, signed, identity, signedAt,
		); insertErr != nil {
			return insertErr
		}
		if transitionErr := markPreparationNonceSigned(
			tx, prepared.NonceAllocationID, execution, signedAt,
		); transitionErr != nil {
			return transitionErr
		}

		startedAt, clockErr := preparationDatabaseTime(tx)
		if clockErr != nil {
			return clockErr
		}
		if insertErr := insertPreparationBroadcastAttempt(
			tx, prepared, execution, startedAt,
		); insertErr != nil {
			return insertErr
		}

		prepared.TxHash = signed.TxHash()
		prepared.SignedTransactionSHA256 = signed.SHA256()
		prepared.SignedAt = signedAt
		prepared.BroadcastStartedAt = startedAt
		prepared.signedTransactionBytes = signed.WireBytes()
		return nil
	})
	if err != nil {
		return PreparedSignedAttempt{}, normalizePreparationError(err)
	}
	prepared.signedTransactionBytes = bytes.Clone(prepared.signedTransactionBytes)
	return prepared, nil
}

func validateSignedAttemptEstimate(estimate SignedAttemptEstimate) (validatedSignedAttemptEstimate, error) {
	if estimate.GasLimit == 0 {
		return validatedSignedAttemptEstimate{}, errors.New("EVM gas limit must be positive")
	}
	if estimate.ObservedBlockPosition != nil && *estimate.ObservedBlockPosition < 0 {
		return validatedSignedAttemptEstimate{}, errors.New("EVM observed block position must not be negative")
	}
	if !providerIDPattern.MatchString(estimate.ProviderID) {
		return validatedSignedAttemptEstimate{}, errors.New("invalid safe EVM provider ID")
	}

	legacy := estimate.LegacyGasPrice != nil
	dynamicAny := estimate.MaxPriorityFeePerGas != nil || estimate.MaxFeePerGas != nil
	if legacy == dynamicAny {
		return validatedSignedAttemptEstimate{}, errors.New("exactly one EVM fee mode is required")
	}
	validated := validatedSignedAttemptEstimate{
		observedPendingNonce: estimate.ObservedPendingNonce,
		gasLimit:             estimate.GasLimit,
		providerID:           estimate.ProviderID,
	}
	if estimate.ObservedBlockPosition != nil {
		position := *estimate.ObservedBlockPosition
		validated.observedBlockPosition = &position
	}

	var maximumPrice *big.Int
	if legacy {
		if err := positiveUint256("gas price", estimate.LegacyGasPrice); err != nil {
			return validatedSignedAttemptEstimate{}, err
		}
		validated.legacyGasPrice = new(big.Int).Set(estimate.LegacyGasPrice)
		maximumPrice = validated.legacyGasPrice
	} else {
		if err := positiveUint256("maximum priority fee per gas", estimate.MaxPriorityFeePerGas); err != nil {
			return validatedSignedAttemptEstimate{}, err
		}
		if err := positiveUint256("maximum fee per gas", estimate.MaxFeePerGas); err != nil {
			return validatedSignedAttemptEstimate{}, err
		}
		if estimate.MaxFeePerGas.Cmp(estimate.MaxPriorityFeePerGas) < 0 {
			return validatedSignedAttemptEstimate{}, errors.New("maximum fee per gas must be at least the maximum priority fee per gas")
		}
		validated.maxPriorityFeePerGas = new(big.Int).Set(estimate.MaxPriorityFeePerGas)
		validated.maxFeePerGas = new(big.Int).Set(estimate.MaxFeePerGas)
		maximumPrice = validated.maxFeePerGas
	}
	validated.maximumFeeAtomic = new(big.Int).Mul(
		new(big.Int).SetUint64(estimate.GasLimit),
		maximumPrice,
	)
	if validated.maximumFeeAtomic.Sign() <= 0 || validated.maximumFeeAtomic.BitLen() > 256 {
		return validatedSignedAttemptEstimate{}, errors.New("maximum EVM fee exceeds uint256")
	}
	return validated, nil
}

func lockLivePreparationLease(tx *gorm.DB, lease Lease) (Lease, error) {
	var row claimedLeaseRow
	result := tx.Raw(`
		SELECT id AS withdrawal_id, lease_owner, lease_fencing_token,
		       attempt_count, max_attempts, lease_acquired_at, lease_expires_at
		  FROM withdrawals
		 WHERE id = ?
		   AND status = 'signing'
		   AND lease_owner = ?
		   AND lease_fencing_token = ?
		   AND lease_expires_at > clock_timestamp()
		 FOR UPDATE
	`, lease.WithdrawalID, lease.Owner, lease.FencingToken).Scan(&row)
	if result.Error != nil {
		return Lease{}, fmt.Errorf("lock live EVM preparation lease: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.WithdrawalID == uuid.Nil {
		return Lease{}, ErrLeaseLost
	}
	return row.lease(), nil
}

func lockPreparationAccounts(tx *gorm.DB, execution Execution) (map[uuid.UUID]uuid.UUID, error) {
	type accountRow struct {
		ID           uuid.UUID `gorm:"column:id"`
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	}
	var rows []accountRow
	result := tx.Raw(`
		SELECT id, chain_asset_id
		  FROM project_asset_accounts
		 WHERE project_id = ?
		   AND blockchain_id = ?
		   AND chain_asset_id IN (?, ?)
		   AND status = 'active'
		 ORDER BY chain_asset_id, id
		 FOR UPDATE
	`, execution.ProjectID, execution.BlockchainID,
		execution.ChainAssetID, execution.NativeChainAssetID).Scan(&rows)
	if result.Error != nil {
		return nil, fmt.Errorf("lock EVM preparation asset accounts: %w", result.Error)
	}
	accounts := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		accounts[row.ChainAssetID] = row.ID
	}
	return accounts, nil
}

func lockPreparationAdmission(tx *gorm.DB, execution Execution) error {
	checkpoint, err := lockCaughtUpCanonicalCheckpoint(tx, execution.BlockchainID)
	if err != nil {
		return err
	}
	var row struct {
		WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
	}
	result := tx.Raw(`
		SELECT withdrawal.id AS withdrawal_id
		  FROM withdrawals AS withdrawal
		  JOIN projects AS project
		    ON project.id = withdrawal.project_id
		   AND project.status = 'active'
		  JOIN blockchains AS blockchain
		    ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS configured_chain
		    ON configured_chain.id = blockchain.chain_id
		   AND configured_chain.is_active
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id
		   AND asset.blockchain_id = withdrawal.blockchain_id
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
		  JOIN chain_asset_states AS native_state
		    ON native_state.chain_asset_id = native_asset.id
		   AND native_state.blockchain_id = native_asset.blockchain_id
		   AND native_state.state = 'active'
		   AND native_state.withdraw_enabled
		   AND native_state.allowlist_revision = withdrawal.allowlist_revision
		 WHERE withdrawal.id = ?
		   AND withdrawal.project_id = ?
		   AND withdrawal.blockchain_id = ?
		   AND withdrawal.chain_asset_id = ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_owner = ?
		   AND withdrawal.lease_fencing_token = ?
		   AND withdrawal.lease_expires_at > clock_timestamp()
		   AND withdrawal.allowlist_revision = ?
		 FOR SHARE OF project, configured_chain, asset_state, native_state
	`, execution.Lease.WithdrawalID, execution.ProjectID, execution.BlockchainID,
		execution.ChainAssetID, execution.Lease.Owner, execution.Lease.FencingToken,
		checkpoint.Revision).Scan(&row)
	if result.Error != nil {
		return fmt.Errorf("lock current EVM preparation admission: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.WithdrawalID != execution.Lease.WithdrawalID {
		return ErrLeaseLost
	}
	var addressLaneBusy bool
	if err := tx.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM active_evm_address_lanes AS lane
			 WHERE lane.blockchain_id = ?
			   AND lane.address = ?
			   AND (lane.owner_kind <> 'withdrawal' OR lane.owner_id <> ?)
		)
	`, execution.BlockchainID, execution.MainAddress,
		execution.Lease.WithdrawalID).Scan(&addressLaneBusy).Error; err != nil {
		return fmt.Errorf("verify EVM preparation address lane: %w", err)
	}
	if addressLaneBusy {
		return ErrLeaseLost
	}
	return nil
}

func insertPreparationReservation(
	tx *gorm.DB,
	id, token uuid.UUID,
	execution Execution,
	accountID uuid.UUID,
	purpose string,
	amount ledger.ExactAmount,
) error {
	result := tx.Exec(`
		INSERT INTO withdrawal_reservations (
			id, withdrawal_id, project_asset_account_id, project_id,
			blockchain_id, chain_asset_id, purpose, generation,
			amount, raw_amount, status, withdrawal_fencing_token,
			reservation_token, reserved_by
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'active', ?, ?, ?)
	`, id, execution.Lease.WithdrawalID, accountID, execution.ProjectID,
		execution.BlockchainID, mapReservationAsset(execution, purpose), purpose,
		execution.Lease.AttemptCount, amount.String(), amount.String(),
		execution.Lease.FencingToken, token, execution.Lease.Owner)
	if result.Error != nil {
		return fmt.Errorf("persist EVM %s reservation: %w", purpose, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("persist EVM %s reservation: no row inserted", purpose)
	}
	return nil
}

func mapReservationAsset(execution Execution, purpose string) uuid.UUID {
	if purpose == "principal" {
		return execution.ChainAssetID
	}
	return execution.NativeChainAssetID
}

func upsertPreparationNonceState(
	tx *gorm.DB,
	newID uuid.UUID,
	execution Execution,
	estimate validatedSignedAttemptEstimate,
) (uuid.UUID, error) {
	var row struct {
		StateID uuid.UUID `gorm:"column:state_id"`
	}
	result := tx.Raw(`
		INSERT INTO evm_account_nonce_states (
			id, blockchain_id, address, next_nonce, observed_pending_nonce,
			observed_at, observed_block_position, version, metadata
		) VALUES (?, ?, ?, ?::numeric, ?::numeric, clock_timestamp(), ?, 0,
		          jsonb_build_object(
		              'source', 'eth_getTransactionCount',
		              'block_parameter', 'pending',
		              'provider_id', ?::text
		          ))
		ON CONFLICT (blockchain_id, address) DO UPDATE
		   SET next_nonce = GREATEST(
		           evm_account_nonce_states.next_nonce,
		           EXCLUDED.observed_pending_nonce
		       ),
		       observed_pending_nonce = GREATEST(
		           evm_account_nonce_states.observed_pending_nonce,
		           EXCLUDED.observed_pending_nonce
		       ),
		       observed_at = EXCLUDED.observed_at,
		       observed_block_position = CASE
		           WHEN EXCLUDED.observed_block_position IS NULL
		               THEN evm_account_nonce_states.observed_block_position
		           WHEN evm_account_nonce_states.observed_block_position IS NULL
		               THEN EXCLUDED.observed_block_position
		           ELSE GREATEST(
		               evm_account_nonce_states.observed_block_position,
		               EXCLUDED.observed_block_position
		           )
		       END,
		       version = evm_account_nonce_states.version + 1,
		       metadata = EXCLUDED.metadata,
		       updated_at = clock_timestamp()
		RETURNING id AS state_id
	`, newID, execution.BlockchainID, execution.MainAddress,
		strconv.FormatUint(estimate.observedPendingNonce, 10),
		strconv.FormatUint(estimate.observedPendingNonce, 10),
		estimate.observedBlockPosition, estimate.providerID).Scan(&row)
	if result.Error != nil {
		return uuid.Nil, fmt.Errorf("persist conservative EVM pending nonce observation: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.StateID == uuid.Nil {
		return uuid.Nil, errors.New("persist conservative EVM pending nonce observation: no row returned")
	}
	return row.StateID, nil
}

func insertPreparationNonceAllocation(
	tx *gorm.DB,
	id, stateID uuid.UUID,
	execution Execution,
) (uint64, int64, error) {
	var row struct {
		Nonce string `gorm:"column:nonce"`
		Fence int64  `gorm:"column:allocation_fencing_token"`
	}
	result := tx.Raw(`
		INSERT INTO evm_nonce_allocations (
			id, nonce_state_id, blockchain_id, address, withdrawal_id,
			generation, nonce, allocation_fencing_token,
			withdrawal_fencing_token, allocated_by, status, metadata
		) VALUES (?, ?, ?, ?, ?, ?, 0, 1, ?, ?, 'allocated',
		          '{"source":"prepared_signed_attempt_v1"}'::jsonb)
		RETURNING nonce::text AS nonce, allocation_fencing_token
	`, id, stateID, execution.BlockchainID, execution.MainAddress,
		execution.Lease.WithdrawalID, execution.Lease.AttemptCount,
		execution.Lease.FencingToken, execution.Lease.Owner).Scan(&row)
	if result.Error != nil {
		return 0, 0, fmt.Errorf("persist fenced EVM nonce allocation: %w", result.Error)
	}
	nonce, parseErr := strconv.ParseUint(row.Nonce, 10, 64)
	if result.RowsAffected != 1 || parseErr != nil || row.Fence <= 0 {
		return 0, 0, errors.New("persist fenced EVM nonce allocation: invalid row returned")
	}
	return nonce, row.Fence, nil
}

func signedBuilderRequest(
	execution Execution,
	estimate validatedSignedAttemptEstimate,
	nonce uint64,
) (Request, error) {
	chainID, ok := new(big.Int).SetString(execution.RuntimeReference, 10)
	if !ok {
		return Request{}, errors.New("invalid durable EVM chain ID")
	}
	amount, ok := new(big.Int).SetString(execution.AmountAtomic, 10)
	if !ok {
		return Request{}, errors.New("invalid durable EVM atomic principal")
	}
	request := Request{
		ChainID: chainID, Nonce: nonce, Destination: execution.DestinationAddress,
		AmountAtomic: amount, GasLimit: estimate.gasLimit,
		AssetContract: execution.AssetContract,
	}
	if estimate.legacyGasPrice != nil {
		request.LegacyFee = &LegacyFee{GasPrice: new(big.Int).Set(estimate.legacyGasPrice)}
	} else {
		request.EIP1559Fee = &EIP1559Fee{
			MaxPriorityFeePerGas: new(big.Int).Set(estimate.maxPriorityFeePerGas),
			MaxFeePerGas:         new(big.Int).Set(estimate.maxFeePerGas),
		}
	}
	return request, nil
}

func insertPreparationSignedIntent(
	tx *gorm.DB,
	id uuid.UUID,
	execution Execution,
	allocationID uuid.UUID,
	signed SignedTransaction,
	identity []byte,
	signedAt time.Time,
) error {
	digest := signed.SHA256()
	result := tx.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, evm_nonce_allocation_id, tx_hash,
			signed_transaction_bytes, signed_transaction_sha256,
			serializer, signer_key_reference, signer_key_version,
			signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'evm', ?::jsonb, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, execution.Lease.WithdrawalID, execution.ProjectID,
		execution.BlockchainID, execution.ChainAssetID, execution.Lease.AttemptCount,
		execution.Lease.FencingToken, string(identity), allocationID,
		signed.TxHash(), signed.WireBytes(), digest[:], evmV1Serializer,
		signerKeyReference(execution), evmV1SignerKeyVersion,
		execution.Lease.Owner, signedAt)
	if result.Error != nil {
		return fmt.Errorf("persist immutable signed EVM transaction intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist immutable signed EVM transaction intent: no row inserted")
	}
	return nil
}

func signerKeyReference(execution Execution) string {
	return "local-chain-signer-binding-v1:" + execution.BlockchainID.String()
}

func markPreparationNonceSigned(
	tx *gorm.DB,
	allocationID uuid.UUID,
	execution Execution,
	signedAt time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_nonce_allocations
		   SET status = 'signed', signed_at = ?, updated_at = ?
		 WHERE id = ?
		   AND withdrawal_id = ?
		   AND blockchain_id = ?
		   AND withdrawal_fencing_token = ?
		   AND allocated_by = ?
		   AND status = 'allocated'
	`, signedAt, signedAt, allocationID, execution.Lease.WithdrawalID,
		execution.BlockchainID, execution.Lease.FencingToken, execution.Lease.Owner)
	if result.Error != nil {
		return fmt.Errorf("mark EVM nonce allocation signed: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrLeaseLost
	}
	return nil
}

func insertPreparationBroadcastAttempt(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	execution Execution,
	startedAt time.Time,
) error {
	result := tx.Exec(`
		INSERT INTO outbound_broadcast_attempts (
			id, signed_transaction_intent_id, withdrawal_id, blockchain_id,
			attempt_number, attempt_token, withdrawal_fencing_token,
			provider, worker_id, status, safe_context, started_at
		)
		SELECT ?, ?, withdrawal.id, withdrawal.blockchain_id,
		       1, ?, withdrawal.lease_fencing_token,
		       ?, withdrawal.lease_owner, 'started',
		       '{"exact_persisted_bytes":true,"phase":"prepared_for_send"}'::jsonb, ?
		  FROM withdrawals AS withdrawal
		 WHERE withdrawal.id = ?
		   AND withdrawal.blockchain_id = ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_owner = ?
		   AND withdrawal.lease_fencing_token = ?
		   AND withdrawal.lease_expires_at > clock_timestamp()
	`, prepared.BroadcastAttemptID, prepared.SignedTransactionIntentID,
		prepared.BroadcastAttemptToken, prepared.ProviderID, startedAt,
		execution.Lease.WithdrawalID, execution.BlockchainID,
		execution.Lease.Owner, execution.Lease.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("persist initial EVM broadcast attempt: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrLeaseLost
	}
	return nil
}

func preparationDatabaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read EVM preparation database time: %w", err)
	}
	return now.UTC(), nil
}

func normalizePreparationError(err error) error {
	if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrSigningFailed) {
		return err
	}
	var databaseError *pgconn.PgError
	if errors.As(err, &databaseError) {
		if databaseError.Code == "40001" {
			return ErrLeaseLost
		}
		if databaseError.Code == "23514" &&
			databaseError.Message == "insufficient confirmed project asset balance for reservation" {
			return ErrInsufficientBalance
		}
	}
	return err
}
