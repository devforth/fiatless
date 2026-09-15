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

// Hold is one reservation against the project's ledger balance.
type Hold struct {
	Purpose   string
	AccountID uuid.UUID
	AssetID   uuid.UUID
	Amount    ledger.ExactAmount
}

// Signed is what a chain's signing produced, and everything the shared
// prepare records about it.
type Signed struct {
	// Wire is the exact serialized transaction; a rebroadcast sends it unchanged.
	Wire []byte
	// TxHash is 0x-prefixed and lowercase, in this deployment's one spelling.
	TxHash string
	// Identity is the protocol_identity object, whatever the chain records.
	Identity any
	// Principal and Fee are the two holds every chain takes; Extra is what a
	// chain adds (Solana holds the destination account's rent).
	Principal Hold
	Fee       Hold
	Extra     []Hold
	// Sidecar writes the chain's own intent row, whose guard is the chain's
	// single-send rule; it runs after the signed intent and before the attempt.
	Sidecar func(tx *gorm.DB, prepared Prepared) error
}

// Prepared is the durable evidence one signing produced.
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

// Wire returns the exact bytes to broadcast.
func (p Prepared) Wire() []byte { return append([]byte(nil), p.wire...) }

// PreparedFrom rebuilds the evidence of an earlier signing from what the
// database holds, for a lane that re-sends persisted bytes.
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

// PrepareOptions are the places the lanes' signings differ.
type PrepareOptions struct {
	// Before runs first, before any row lock (XRPL serialises sequence
	// allocation here).
	Before func(tx *gorm.DB) error
	// ReleasePriorHoldsReason releases an earlier attempt's active holds before
	// this one's are taken: uq_withdrawal_reservations_active permits one
	// active hold per purpose, and inside one transaction the balance is never
	// spendable to anyone else in between. Empty keeps them.
	ReleasePriorHoldsReason string
	ProviderID              string
}

// Prepare signs one withdrawal and records the evidence (holds, signed intent,
// the chain's sidecar, a started broadcast attempt) in one transaction, so no
// state has coins held by nothing or an intent with no attempt. sign receives
// the database clock because Tron's signed bytes carry it.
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

// LockAccounts locks the project's asset accounts a signing holds against and
// returns them by asset.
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
		 WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id IN ?
		   AND status = 'active' AND status_reason_code IS NULL
		 ORDER BY id FOR UPDATE
	`, lease.ProjectID, lease.BlockchainID, assetIDs).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("lock project asset accounts: %w", err)
	}
	accounts := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		accounts[row.ChainAssetID] = row.ID
	}
	return accounts, nil
}

// HoldsFor resolves the principal and fee holds every signing takes.
func HoldsFor(
	accounts map[uuid.UUID]uuid.UUID, lease Lease, principal ledger.ExactAmount,
	nativeAssetID uuid.UUID, fee ledger.ExactAmount,
) (Hold, Hold, error) {
	principalAccount, ok := accounts[lease.ChainAssetID]
	if !ok {
		return Hold{}, Hold{}, errors.New("active project principal asset account is unavailable")
	}
	feeAccount, ok := accounts[nativeAssetID]
	if !ok {
		return Hold{}, Hold{}, errors.New("active project native fee account is unavailable")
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
			id, withdrawal_id, project_asset_account_id, project_id,
			blockchain_id, chain_asset_id, purpose, generation,
			amount, raw_amount, status, withdrawal_fencing_token,
			reservation_token, reserved_by
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'active', ?, ?, ?)
	`, id, lease.WithdrawalID, hold.AccountID, lease.ProjectID,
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
			id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?, ?, ?, ?, ?, ?, ?, ?)
	`, prepared.SignedTransactionIntentID, lease.WithdrawalID, lease.ProjectID,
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

// insertBroadcastAttempt opens the send record. The attempt number stays 1: a
// re-claim increments the fencing token, so every signing generation gets its
// own intent and attempt.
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

// ErrInsufficientBalance is the reservation fence's refusal of a withdrawal
// the project's confirmed balance cannot cover
// (enforce_project_asset_balance_for_reservation, SQLSTATE 23514).
var ErrInsufficientBalance = errors.New("insufficient confirmed project asset balance")

// IsInsufficientBalance reports whether err is that refusal, however wrapped.
// It is a precondition of the payout, not a delivery that failed: a lane that
// releases the claim and retries spends the whole attempt budget reaching the
// same answer and then closes the payout as attempts_exhausted, which says
// nothing about money. Every family classifies it through this one function so
// the answer cannot differ by chain.
func IsInsufficientBalance(err error) bool {
	if errors.Is(err, ErrInsufficientBalance) {
		return true
	}
	var databaseError *pgconn.PgError
	return errors.As(err, &databaseError) && databaseError.Code == "23514" &&
		databaseError.Message == "insufficient confirmed project asset balance for reservation"
}
