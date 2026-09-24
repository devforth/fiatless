package outbound

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgconn"
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const signerKeyVersion = "local-signer-v1"

type Hold struct {
	Purpose   string
	AccountID uuid.UUID
	AssetID   uuid.UUID
	Amount    ledger.ExactAmount
}

type Signed struct {
	// Exact signed bytes; a rebroadcast sends them unchanged.
	Wire      []byte
	TxHash    string
	Identity  any
	Principal Hold
	Fee       Hold
	Extra     []Hold
	// Sidecar's guard is the chain's single-send rule; it runs after the signed intent, before the attempt.
	Sidecar func(tx *gorm.DB, prepared Prepared) error
}

type Prepared struct {
	WithdrawalID              uuid.UUID
	WithdrawalFencingToken    int64
	SignedTransactionIntentID uuid.UUID
	BroadcastAttemptID        uuid.UUID
	BroadcastAttemptToken     uuid.UUID
	PrincipalReservationID    uuid.UUID
	FeeReservationID          uuid.UUID
	// ExtraReservationIDs parallel Signed.Extra.
	ExtraReservationIDs []uuid.UUID
	TxHash              string
	wire                []byte
}

func (p Prepared) Wire() []byte { return append([]byte(nil), p.wire...) }

func PreparedFrom(
	withdrawalID uuid.UUID, fence int64, intentID, attemptID, attemptToken uuid.UUID,
	txHash string, wire []byte,
) Prepared {
	return Prepared{
		WithdrawalID: withdrawalID, WithdrawalFencingToken: fence,
		SignedTransactionIntentID: intentID,
		BroadcastAttemptID:        attemptID, BroadcastAttemptToken: attemptToken,
		TxHash: txHash, wire: wire,
	}
}

type PrepareOptions struct {
	// Runs before any row lock (XRPL serialises sequence allocation here).
	Before func(tx *gorm.DB) error
	// uq_withdrawal_reservations_active allows one active hold per purpose, so prior holds go first. Empty keeps them.
	ReleasePriorHoldsReason string
	ProviderID              string
}

// Holds, signed intent, sidecar and started attempt commit in one transaction.
// sign gets the database clock because Tron's signed bytes carry it.
func (s *Store) Prepare(
	ctx context.Context, lease Lease, options PrepareOptions,
	sign func(tx *gorm.DB, now time.Time) (Signed, error),
) (Prepared, error) {
	if s == nil || s.db == nil || ctx == nil || sign == nil {
		return Prepared{}, ErrInvalidStore
	}
	var prepared Prepared
	err := s.transaction(ctx, func(tx *gorm.DB) error {
		if options.Before != nil {
			if err := options.Before(tx); err != nil {
				return err
			}
		}
		// First, so a payout the ledger cannot hold fails by name before any treasury refusal or signing.
		if err := s.requireLedgerCoverage(tx, lease); err != nil {
			return err
		}
		now, err := DatabaseTime(tx)
		if err != nil {
			return err
		}
		signed, err := sign(tx, now)
		if err != nil {
			return err
		}
		if signed.TxHash == "" || len(signed.Wire) == 0 {
			return fmt.Errorf("%w: signer returned no transaction or hash", ErrSigningFailed)
		}
		prepared = Prepared{
			WithdrawalID: lease.WithdrawalID, WithdrawalFencingToken: lease.FencingToken,
			SignedTransactionIntentID: uuid.New(),
			BroadcastAttemptID:        uuid.New(), BroadcastAttemptToken: uuid.New(),
			PrincipalReservationID: uuid.New(), FeeReservationID: uuid.New(),
			TxHash: signed.TxHash, wire: signed.Wire,
		}
		if options.ReleasePriorHoldsReason != "" {
			if err := s.releasePriorLedgerHolds(tx, lease, options.ReleasePriorHoldsReason); err != nil {
				return err
			}
		}
		if err := s.insertLedgerHold(tx, lease, prepared.PrincipalReservationID, signed.Principal); err != nil {
			return err
		}
		if err := s.insertLedgerHold(tx, lease, prepared.FeeReservationID, signed.Fee); err != nil {
			return err
		}
		for _, extra := range signed.Extra {
			id := uuid.New()
			if err := s.insertLedgerHold(tx, lease, id, extra); err != nil {
				return err
			}
			prepared.ExtraReservationIDs = append(prepared.ExtraReservationIDs, id)
		}
		if err := s.insertSignedIntent(tx, lease, prepared, signed, now); err != nil {
			return err
		}
		if signed.Sidecar != nil {
			if err := signed.Sidecar(tx, prepared); err != nil {
				return err
			}
		}
		return s.insertBroadcastAttempt(tx, lease, prepared, options.ProviderID, now)
	})
	if err != nil {
		return Prepared{}, err
	}
	return prepared, nil
}

func LockAccounts(tx *gorm.DB, lease Lease, nativeAssetID uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	type accountRow struct {
		ID           uuid.UUID `gorm:"column:id"`
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	}
	var rows []accountRow
	assetIDs := []uuid.UUID{lease.ChainAssetID}
	if nativeAssetID != lease.ChainAssetID {
		assetIDs = append(assetIDs, nativeAssetID)
	}
	if err := tx.Raw(`
		SELECT id, chain_asset_id FROM project_asset_accounts
		 WHERE blockchain_id = ? AND chain_asset_id IN ?
		   AND status = 'active' AND status_reason_code IS NULL
		 ORDER BY id FOR UPDATE
	`, lease.BlockchainID, assetIDs).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("lock project asset accounts: %w", err)
	}
	accounts := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		accounts[row.ChainAssetID] = row.ID
	}
	return accounts, nil
}

func HoldsFor(
	accounts map[uuid.UUID]uuid.UUID, lease Lease, principal ledger.ExactAmount,
	nativeAssetID uuid.UUID, fee ledger.ExactAmount,
) (Hold, Hold, error) {
	principalAccount, ok := accounts[lease.ChainAssetID]
	if !ok {
		return Hold{}, Hold{}, fmt.Errorf(
			"%w: active project principal asset account is unavailable", ErrInsufficientBalance)
	}
	feeAccount, ok := accounts[nativeAssetID]
	if !ok {
		return Hold{}, Hold{}, fmt.Errorf(
			"%w: active project native fee account is unavailable", ErrInsufficientBalance)
	}
	return Hold{Purpose: "principal", AccountID: principalAccount, AssetID: lease.ChainAssetID, Amount: principal},
		Hold{Purpose: "network_fee", AccountID: feeAccount, AssetID: nativeAssetID, Amount: fee}, nil
}

func (s *Store) releasePriorLedgerHolds(tx *gorm.DB, lease Lease, reason string) error {
	return tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = ?,
		       released_by = ?, terminal_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE withdrawal_id = ? AND status = 'active'
	`, reason, lease.Owner, lease.WithdrawalID).Error
}

func (s *Store) insertLedgerHold(tx *gorm.DB, lease Lease, id uuid.UUID, hold Hold) error {
	result := tx.Exec(`
		INSERT INTO withdrawal_reservations (
			id, withdrawal_id, project_asset_account_id,
			blockchain_id, chain_asset_id, purpose, generation,
			amount, raw_amount, status, withdrawal_fencing_token,
			reservation_token, reserved_by
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'active', ?, ?, ?)
	`, id, lease.WithdrawalID, hold.AccountID,
		lease.BlockchainID, hold.AssetID, hold.Purpose, lease.AttemptCount,
		hold.Amount.String(), hold.Amount.String(), lease.FencingToken,
		uuid.New(), lease.Owner)
	if result.Error != nil {
		return fmt.Errorf("persist %s %s reservation: %w", s.lane.Name, hold.Purpose, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("persist %s %s reservation: no row inserted", s.lane.Name, hold.Purpose)
	}
	return nil
}

func (s *Store) insertSignedIntent(
	tx *gorm.DB, lease Lease, prepared Prepared, signed Signed, signedAt time.Time,
) error {
	identity, err := json.Marshal(signed.Identity)
	if err != nil {
		return fmt.Errorf("encode signed %s protocol identity", s.lane.Name)
	}
	digest := sha256.Sum256(signed.Wire)
	result := tx.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?, ?, ?, ?, ?, ?, ?, ?)
	`, prepared.SignedTransactionIntentID, lease.WithdrawalID,
		lease.BlockchainID, lease.ChainAssetID, lease.AttemptCount, lease.FencingToken,
		s.lane.Protocol, string(identity), prepared.TxHash, signed.Wire, digest[:],
		s.lane.Serializer, "local-chain-signer-binding-v1:"+lease.BlockchainID.String(),
		signerKeyVersion, lease.Owner, signedAt)
	if result.Error != nil {
		return fmt.Errorf("persist signed %s intent: %w", s.lane.Name, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("persist signed %s intent: no row inserted", s.lane.Name)
	}
	return nil
}

// Attempt number stays 1: each re-claim bumps the fence, so every generation has its own intent and attempt.
func (s *Store) insertBroadcastAttempt(
	tx *gorm.DB, lease Lease, prepared Prepared, providerID string, startedAt time.Time,
) error {
	result := tx.Exec(`
		INSERT INTO outbound_broadcast_attempts (
			id, attempt_token, signed_transaction_intent_id, withdrawal_id,
			blockchain_id, withdrawal_fencing_token, attempt_number,
			provider, status, safe_context, worker_id, started_at
		) VALUES (?, ?, ?, ?, ?, ?, 1, ?, 'started',
			'{"exact_persisted_bytes":true,"phase":"initial_send"}'::jsonb, ?, ?)
	`, prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken,
		prepared.SignedTransactionIntentID, lease.WithdrawalID,
		lease.BlockchainID, lease.FencingToken, providerID, lease.Owner, startedAt)
	if result.Error != nil {
		return fmt.Errorf("persist %s broadcast attempt: %w", s.lane.Name, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("persist %s broadcast attempt: no row inserted", s.lane.Name)
	}
	return nil
}

var ErrInsufficientBalance = errors.New("insufficient confirmed project asset balance")

// The reservation's own sum for the principal, net of all holds but the payout's own: never stricter than it.
const LedgerCovers = `COALESCE((
	SELECT sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END)
	  FROM project_asset_accounts AS account
	  JOIN project_asset_postings AS posting ON posting.project_asset_account_id = account.id
	 WHERE account.blockchain_id = candidate.blockchain_id
	   AND account.chain_asset_id = candidate.chain_asset_id
	   AND account.status = 'active' AND account.status_reason_code IS NULL), 0)
	- COALESCE((
	SELECT sum(hold.amount)
	  FROM project_asset_accounts AS account
	  JOIN active_project_asset_holds AS hold ON hold.project_asset_account_id = account.id
	 WHERE account.blockchain_id = candidate.blockchain_id
	   AND account.chain_asset_id = candidate.chain_asset_id
	   AND (hold.hold_kind <> 'withdrawal' OR hold.owner_id <> candidate.id)), 0)
	>= candidate.amount`

func (s *Store) requireLedgerCoverage(tx *gorm.DB, lease Lease) error {
	var covered bool
	if err := tx.Raw(`SELECT `+LedgerCovers+` FROM withdrawals AS candidate WHERE candidate.id = ?`,
		lease.WithdrawalID).Row().Scan(&covered); err != nil {
		return fmt.Errorf("check the %s withdrawal's ledger balance: %w", s.lane.Name, err)
	}
	if !covered {
		return ErrInsufficientBalance
	}
	return nil
}

// A precondition, not a failed delivery: retrying it only burns the attempt budget into attempts_exhausted.
func IsInsufficientBalance(err error) bool {
	if errors.Is(err, ErrInsufficientBalance) {
		return true
	}
	var databaseError *pgconn.PgError
	return errors.As(err, &databaseError) && databaseError.Code == "23514" &&
		databaseError.Message == "insufficient confirmed project asset balance for reservation"
}
