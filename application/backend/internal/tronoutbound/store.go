package tronoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNoWork          = errors.New("no Tron withdrawal is ready")
	ErrLeaseLost       = errors.New("Tron withdrawal lease was lost")
	ErrNotAdmitted     = errors.New("Tron withdrawal is not admitted for signing")
	ErrSigningFailed   = errors.New("Tron withdrawal signing failed")
	ErrStillLive       = errors.New("Tron transaction can still be included")
	ErrNothingLanded   = errors.New("no signed Tron transaction has been observed on chain")
	ErrInvalidStore    = errors.New("invalid Tron outbound store")
	ErrStateConflict   = errors.New("Tron withdrawal state changed concurrently")
	signerKeyVersionV1 = "local-signer-v1"
)

type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalidStore
	}
	return &Store{db: db}, nil
}

// Lease is one worker's exclusive, fenced claim on a withdrawal.
type Lease struct {
	WithdrawalID uuid.UUID
	ProjectID    uuid.UUID
	BlockchainID uuid.UUID
	ChainAssetID uuid.UUID
	Owner        string
	FencingToken int64
	AttemptCount int64
	ExpiresAt    time.Time
}

// Execution is everything the signing step needs, read under the lease.
type Execution struct {
	Lease Lease
	// AmountAtomic is the withdrawal's principal in the asset's smallest unit.
	AmountAtomic       string
	Amount             string
	AssetStandard      string
	AssetDecimals      int
	ContractAddress    *string
	NativeChainAssetID uuid.UUID
	NativeDecimals     uint32
	DestinationAddress string
	SourceAddress      string
}

// PreparedTransaction is the durable evidence one signing produced.
type PreparedTransaction struct {
	WithdrawalID              uuid.UUID
	WithdrawalFencingToken    int64
	SignedTransactionIntentID uuid.UUID
	BroadcastAttemptID        uuid.UUID
	BroadcastAttemptToken     uuid.UUID
	PrincipalReservationID    uuid.UUID
	FeeReservationID          uuid.UUID
	TxHash                    string
	Expiration                time.Time
	signedBytes               []byte
}

// SignedTransactionBytes returns the exact bytes to broadcast. A rebroadcast
// must send these unchanged: re-signing would produce a different transaction
// that could be included alongside this one.
func (p PreparedTransaction) SignedTransactionBytes() []byte {
	return append([]byte(nil), p.signedBytes...)
}

// ReferenceBlock is the node-observed block a signing commits to.
type ReferenceBlock struct {
	Number int64
	ID     []byte
}

// SigningRequest carries the caller-chosen, network-derived values a signing
// needs. The expiration window is bounded here rather than by the caller so no
// deployment can sign a transaction that stays spendable indefinitely.
type SigningRequest struct {
	Reference       ReferenceBlock
	ExpirationAfter time.Duration
	// MaximumFeeSun is the ceiling held against the project's native balance.
	MaximumFeeSun *big.Int
	// FeeLimitSun caps energy on a contract call; ignored for a native transfer.
	FeeLimitSun int64
	ProviderID  string
}

// Claim takes the next ready Tron withdrawal under a fenced lease. It only
// admits withdrawals whose network runs the canonical Tron runtime, so a
// withdrawal cannot be signed on a network the ledger is not scanning.
func (s *Store) Claim(
	ctx context.Context,
	owner string,
	networkIDs []uuid.UUID,
	leaseDuration time.Duration,
) (*Execution, error) {
	if s == nil || s.db == nil || ctx == nil || owner == "" ||
		len(networkIDs) == 0 || leaseDuration <= 0 {
		return nil, ErrInvalidStore
	}
	leaseMicros := leaseDuration.Microseconds()

	var execution *Execution
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var claimed struct {
			WithdrawalID uuid.UUID `gorm:"column:id"`
			ProjectID    uuid.UUID `gorm:"column:project_id"`
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
			Fence        int64     `gorm:"column:lease_fencing_token"`
			Attempts     int64     `gorm:"column:attempt_count"`
			ExpiresAt    time.Time `gorm:"column:lease_expires_at"`
		}
		result := tx.Raw(`
			UPDATE withdrawals AS target
			   SET status = 'signing',
			       -- next_attempt_at belongs to the queued state only; the
			       -- table's own CHECK requires it cleared on the way out.
			       next_attempt_at = NULL,
			       lease_owner = ?,
			       lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_fencing_token = target.lease_fencing_token + 1,
			       attempt_count = target.attempt_count + 1,
			       last_attempt_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE target.id = (
			       SELECT candidate.id
			         FROM withdrawals AS candidate
			         JOIN chain_runtime_identities AS runtime
			           ON runtime.blockchain_id = candidate.blockchain_id
			          AND runtime.namespace = 'tron'
			          AND runtime.activated_at <= clock_timestamp()
			        WHERE candidate.blockchain_id IN ?
			          AND candidate.status = 'queued'
			          AND (candidate.next_attempt_at IS NULL OR
			               candidate.next_attempt_at <= clock_timestamp())
			          AND candidate.attempt_count < candidate.max_attempts
			        ORDER BY candidate.created_at, candidate.id
			        FOR UPDATE SKIP LOCKED
			        LIMIT 1
			 )
			RETURNING target.id, target.project_id, target.blockchain_id,
			          target.chain_asset_id, target.lease_fencing_token,
			          target.attempt_count, target.lease_expires_at
		`, owner, leaseMicros, networkIDs).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim Tron withdrawal: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNoWork
		}
		lease := Lease{
			WithdrawalID: claimed.WithdrawalID, ProjectID: claimed.ProjectID,
			BlockchainID: claimed.BlockchainID, ChainAssetID: claimed.ChainAssetID,
			Owner: owner, FencingToken: claimed.Fence,
			AttemptCount: claimed.Attempts, ExpiresAt: claimed.ExpiresAt.UTC(),
		}
		loaded, err := loadExecution(tx, lease)
		if err != nil {
			return err
		}
		execution = &loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	return execution, nil
}

func loadExecution(tx *gorm.DB, lease Lease) (Execution, error) {
	var row struct {
		AmountAtomic       string    `gorm:"column:amount_atomic"`
		Amount             string    `gorm:"column:amount"`
		AssetStandard      string    `gorm:"column:asset_standard"`
		AssetDecimals      int       `gorm:"column:asset_decimals"`
		ContractAddress    *string   `gorm:"column:contract_address"`
		NativeAssetID      uuid.UUID `gorm:"column:native_asset_id"`
		NativeDecimals     int       `gorm:"column:native_decimals"`
		DestinationAddress string    `gorm:"column:destination_address"`
		SourceAddress      string    `gorm:"column:source_address"`
	}
	result := tx.Raw(`
		SELECT (withdrawal.amount * power(10::numeric, asset.decimals))::numeric(78,0)::text
		           AS amount_atomic,
		       withdrawal.amount::text AS amount,
		       asset.standard AS asset_standard,
		       asset.decimals AS asset_decimals,
		       asset.identity ->> 'contract_address' AS contract_address,
		       native_asset.id AS native_asset_id,
		       native_asset.decimals AS native_decimals,
		       withdrawal.destination_address,
		       signer.main_address AS source_address
		  FROM withdrawals AS withdrawal
		  JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain
		    ON chain.id = blockchain.chain_id AND chain.is_active
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id
		   AND asset.blockchain_id = withdrawal.blockchain_id
		   AND asset.standard IN ('native', 'tron_trc20')
		   AND asset.amount_model = 'atomic_integer'
		   AND asset.decimals IS NOT NULL
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.state = 'active'
		   AND asset_state.withdraw_enabled
		   AND asset_state.allowlist_revision = withdrawal.allowlist_revision
		  JOIN chain_assets AS native_asset
		    ON native_asset.blockchain_id = withdrawal.blockchain_id
		   AND native_asset.coin_id = chain.native_coin_id
		   AND native_asset.standard = 'native'
		   AND native_asset.decimals IS NOT NULL
		  JOIN chain_signer_bindings AS signer
		    ON signer.blockchain_id = withdrawal.blockchain_id
		   AND signer.activated_at <= clock_timestamp()
		 WHERE withdrawal.id = ?
		   AND withdrawal.project_id = ?
		   AND withdrawal.blockchain_id = ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_owner = ?
		   AND withdrawal.lease_fencing_token = ?
		 FOR SHARE OF withdrawal, asset, asset_state, native_asset, signer
	`, lease.WithdrawalID, lease.ProjectID, lease.BlockchainID,
		lease.Owner, lease.FencingToken).Scan(&row)
	if result.Error != nil {
		return Execution{}, fmt.Errorf("load Tron withdrawal execution: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return Execution{}, ErrNotAdmitted
	}
	if row.NativeDecimals < 0 || row.NativeDecimals > 38 || row.AssetDecimals < 0 {
		return Execution{}, ErrNotAdmitted
	}
	if row.AssetStandard == "tron_trc20" && row.ContractAddress == nil {
		return Execution{}, ErrNotAdmitted
	}
	return Execution{
		Lease: lease, AmountAtomic: row.AmountAtomic, Amount: row.Amount,
		AssetStandard: row.AssetStandard, AssetDecimals: row.AssetDecimals,
		ContractAddress: row.ContractAddress, NativeChainAssetID: row.NativeAssetID,
		NativeDecimals:     uint32(row.NativeDecimals),
		DestinationAddress: row.DestinationAddress, SourceAddress: row.SourceAddress,
	}, nil
}

// PrepareSignedTransaction reserves both holds, signs exactly one transaction,
// and records it with a started broadcast attempt — all in one transaction.
// Migration 32's guard refuses the intent while a previous one for the same
// withdrawal could still be included, which is what makes a double send
// impossible on a chain with no nonce.
func (s *Store) PrepareSignedTransaction(
	ctx context.Context,
	lease Lease,
	signer Signer,
	request SigningRequest,
) (PreparedTransaction, error) {
	if s == nil || s.db == nil || ctx == nil || signer == nil {
		return PreparedTransaction{}, ErrInvalidStore
	}
	if request.ExpirationAfter <= 0 || request.ExpirationAfter > maxExpirationWindow {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: expiration window must be positive and at most %s",
			ErrInvalidRequest, maxExpirationWindow)
	}
	if request.MaximumFeeSun == nil || request.MaximumFeeSun.Sign() <= 0 {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: a positive maximum fee is required", ErrInvalidRequest)
	}

	var prepared PreparedTransaction
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		execution, err := loadExecution(tx, lease)
		if err != nil {
			return err
		}
		principal, err := ledger.ParseExactAmount(execution.Amount)
		if err != nil {
			return errors.New("invalid durable Tron withdrawal principal")
		}
		maximumFee, err := ledger.ExactAmountFromAtomic(
			request.MaximumFeeSun, execution.NativeDecimals)
		if err != nil || maximumFee.IsZero() {
			return errors.New("invalid durable Tron maximum fee")
		}
		accounts, err := lockAccounts(tx, execution)
		if err != nil {
			return err
		}
		principalAccount, ok := accounts[execution.Lease.ChainAssetID]
		if !ok {
			return errors.New("active project principal asset account is unavailable")
		}
		feeAccount, ok := accounts[execution.NativeChainAssetID]
		if !ok {
			return errors.New("active project native fee account is unavailable")
		}

		now, err := databaseTime(tx)
		if err != nil {
			return err
		}
		amount, ok := new(big.Int).SetString(execution.AmountAtomic, 10)
		if !ok {
			return errors.New("invalid durable Tron atomic amount")
		}
		signingRequest := Request{
			RefBlockNumber: request.Reference.Number, RefBlockID: request.Reference.ID,
			Timestamp: now, Expiration: now.Add(request.ExpirationAfter),
			From: execution.SourceAddress, To: execution.DestinationAddress,
			AmountSun: amount,
		}
		if execution.AssetStandard == "tron_trc20" {
			signingRequest.Contract = execution.ContractAddress
			signingRequest.FeeLimitSun = request.FeeLimitSun
		}
		signed, err := BuildSignedTransaction(signer, signingRequest)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}

		prepared = PreparedTransaction{
			WithdrawalID: lease.WithdrawalID, WithdrawalFencingToken: lease.FencingToken,
			SignedTransactionIntentID: uuid.New(),
			BroadcastAttemptID:        uuid.New(), BroadcastAttemptToken: uuid.New(),
			PrincipalReservationID: uuid.New(), FeeReservationID: uuid.New(),
			TxHash: signed.TxHash(), Expiration: signed.Parameters().Expiration,
			signedBytes: signed.WireBytes(),
		}

		if err := insertReservation(tx, prepared.PrincipalReservationID, execution,
			principalAccount, "principal", execution.Lease.ChainAssetID, principal); err != nil {
			return err
		}
		if err := insertReservation(tx, prepared.FeeReservationID, execution,
			feeAccount, "network_fee", execution.NativeChainAssetID, maximumFee); err != nil {
			return err
		}
		if err := insertSignedIntent(tx, prepared, execution, signed, now); err != nil {
			return err
		}
		if err := insertTronIntent(tx, prepared, execution, signed); err != nil {
			return err
		}
		return insertBroadcastAttempt(tx, prepared, execution, request.ProviderID, now)
	})
	if err != nil {
		return PreparedTransaction{}, err
	}
	return prepared, nil
}

func lockAccounts(tx *gorm.DB, execution Execution) (map[uuid.UUID]uuid.UUID, error) {
	type accountRow struct {
		ID           uuid.UUID `gorm:"column:id"`
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	}
	var rows []accountRow
	assetIDs := []uuid.UUID{execution.Lease.ChainAssetID}
	if execution.NativeChainAssetID != execution.Lease.ChainAssetID {
		assetIDs = append(assetIDs, execution.NativeChainAssetID)
	}
	if err := tx.Raw(`
		SELECT id, chain_asset_id
		  FROM project_asset_accounts
		 WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id IN ?
		   AND status = 'active' AND status_reason_code IS NULL
		 ORDER BY id
		 FOR UPDATE
	`, execution.Lease.ProjectID, execution.Lease.BlockchainID, assetIDs).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("lock Tron project asset accounts: %w", err)
	}
	accounts := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		accounts[row.ChainAssetID] = row.ID
	}
	return accounts, nil
}

func insertReservation(
	tx *gorm.DB,
	id uuid.UUID,
	execution Execution,
	accountID uuid.UUID,
	purpose string,
	assetID uuid.UUID,
	amount ledger.ExactAmount,
) error {
	result := tx.Exec(`
		INSERT INTO withdrawal_reservations (
			id, withdrawal_id, project_asset_account_id, project_id,
			blockchain_id, chain_asset_id, purpose, generation,
			amount, raw_amount, status, withdrawal_fencing_token,
			reservation_token, reserved_by
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'active', ?, ?, ?)
	`, id, execution.Lease.WithdrawalID, accountID, execution.Lease.ProjectID,
		execution.Lease.BlockchainID, assetID, purpose, execution.Lease.AttemptCount,
		amount.String(), amount.String(), execution.Lease.FencingToken,
		uuid.New(), execution.Lease.Owner)
	if result.Error != nil {
		return fmt.Errorf("persist Tron %s reservation: %w", purpose, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("persist Tron %s reservation: no row inserted", purpose)
	}
	return nil
}

func insertSignedIntent(
	tx *gorm.DB,
	prepared PreparedTransaction,
	execution Execution,
	signed SignedTransaction,
	signedAt time.Time,
) error {
	identity, err := json.Marshal(signed.ProtocolIdentity())
	if err != nil {
		return errors.New("encode signed Tron protocol identity")
	}
	digest := signed.SHA256()
	result := tx.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'tron', ?::jsonb, ?, ?, ?,
			'tron-protobuf-v1', ?, ?, ?, ?)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.ProjectID, execution.Lease.BlockchainID,
		execution.Lease.ChainAssetID, execution.Lease.AttemptCount,
		execution.Lease.FencingToken, string(identity), signed.TxHash(),
		signed.WireBytes(), digest[:],
		"local-chain-signer-binding-v1:"+execution.Lease.BlockchainID.String(),
		signerKeyVersionV1, execution.Lease.Owner, signedAt)
	if result.Error != nil {
		return fmt.Errorf("persist signed Tron intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist signed Tron intent: no row inserted")
	}
	return nil
}

func insertTronIntent(
	tx *gorm.DB,
	prepared PreparedTransaction,
	execution Execution,
	signed SignedTransaction,
) error {
	parameters := signed.Parameters()
	result := tx.Exec(`
		INSERT INTO tron_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, project_id, blockchain_id,
			ref_block_number, ref_block_bytes, ref_block_hash,
			transaction_timestamp, expiration, fee_limit_sun,
			source_address, destination_address, contract_address, amount_sun
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::numeric)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.ProjectID, execution.Lease.BlockchainID,
		parameters.RefBlockNumber, parameters.RefBlockBytes, parameters.RefBlockHash,
		parameters.TransactionTimestamp, parameters.Expiration, parameters.FeeLimitSun,
		parameters.SourceAddress, parameters.DestinationAddress,
		parameters.ContractAddress, parameters.AmountSun)
	if result.Error != nil {
		return fmt.Errorf("persist Tron transaction intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist Tron transaction intent: no row inserted")
	}
	return nil
}

func insertBroadcastAttempt(
	tx *gorm.DB,
	prepared PreparedTransaction,
	execution Execution,
	providerID string,
	startedAt time.Time,
) error {
	result := tx.Exec(`
		INSERT INTO outbound_broadcast_attempts (
			id, attempt_token, signed_transaction_intent_id, withdrawal_id,
			blockchain_id, withdrawal_fencing_token, attempt_number,
			provider, status, safe_context, worker_id, started_at
		) VALUES (?, ?, ?, ?, ?, ?, 1, ?, 'started',
			'{"exact_persisted_bytes":true,"phase":"initial_send"}'::jsonb, ?, ?)
	`, prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken,
		prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.BlockchainID, execution.Lease.FencingToken,
		providerID, execution.Lease.Owner, startedAt)
	if result.Error != nil {
		return fmt.Errorf("persist Tron broadcast attempt: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist Tron broadcast attempt: no row inserted")
	}
	return nil
}

func databaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read database time: %w", err)
	}
	return now.UTC(), nil
}

// ReleaseClaim returns a claimed withdrawal to the queue after a cycle that
// produced no signed transaction, recording why in a safe code.
//
// It refuses while THIS claim has an intent. PrepareSignedTransaction commits
// the intent, both holds and the started attempt together, so an error after
// that commit (an acknowledgement lost on the wire) means a transaction may be
// includable and money is held against it. Requeueing then would let a second
// signing run alongside the first on a chain with no nonce, and would move the
// row out of the one state where the expiry proof — which owns releasing those
// holds — can find it. That case belongs to the recovery loop.
//
// The check is scoped to the lease's fence, not the withdrawal. An earlier
// episode's intent is already resolved (that is how the row got back to
// `queued`), and counting it would strand every withdrawal whose retry hit an
// outage: refused here, and unresolvable by recovery, whose release of the
// holds keys on the current fence and would find none.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.db == nil || ctx == nil || lease.WithdrawalID == uuid.Nil ||
		retryDelay < 0 {
		return ErrInvalidStore
	}
	if strings.TrimSpace(code) == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var intents int64
		if err := tx.Raw(`
			SELECT count(*) FROM signed_transaction_intents
			 WHERE withdrawal_id = ? AND withdrawal_fencing_token = ?
		`, lease.WithdrawalID, lease.FencingToken).Scan(&intents).Error; err != nil {
			return fmt.Errorf("count this claim's signed Tron intents: %w", err)
		}
		if intents > 0 {
			return ErrStillLive
		}
		result := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'queued',
			       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       last_error = ?, last_error_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, retryDelay.Microseconds(), code, lease.WithdrawalID, lease.FencingToken)
		if result.Error != nil {
			return fmt.Errorf("release the Tron withdrawal claim: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
}
