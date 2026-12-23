package outbound

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgconn"
	"maps"
	"math/big"
	"slices"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type Hold struct {
	Purpose   string
	AccountID uuid.UUID
	AssetID   uuid.UUID
	Amount    ledger.ExactAmount
}

type Signed struct {
	// Exact signed bytes; a rebroadcast sends them unchanged.
	Wire     []byte
	TxHash   string
	Identity any
	// None for a sweep, whose amount leaves a deposit address, not the ledger; every other kind holds it.
	Principal Hold
	Fee       Hold
	Extra     []Hold
	// The key that signed, as KeyReference names it: a sweep's deposit key, else the treasury's.
	KeyReference string
	// The protocol's own columns of the signed intent; its guard there is the chain's single-send rule.
	Columns map[string]any
	// A row beside the intent, for a protocol that keeps one; its guard runs after the intent, before the attempt.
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
	// The native fee hold, atomic, for the ledger check; nil where it is unknown before signing (Bitcoin).
	LedgerFee *big.Int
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
		if err := CheckLedger(tx, lease.WithdrawalID, options.LedgerFee); err != nil {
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
		if err := s.checkSignedKind(tx, lease, signed); err != nil {
			return err
		}
		prepared = Prepared{
			WithdrawalID: lease.WithdrawalID, WithdrawalFencingToken: lease.FencingToken,
			SignedTransactionIntentID: uuid.New(),
			BroadcastAttemptID:        uuid.New(), BroadcastAttemptToken: uuid.New(),
			FeeReservationID: uuid.New(),
			TxHash:           signed.TxHash, wire: signed.Wire,
		}
		if options.ReleasePriorHoldsReason != "" {
			if err := s.releasePriorLedgerHolds(tx, lease, options.ReleasePriorHoldsReason); err != nil {
				return err
			}
		}
		if signed.Principal.Purpose != "" {
			prepared.PrincipalReservationID = uuid.New()
			if err := s.insertLedgerHold(tx, lease, prepared.PrincipalReservationID, signed.Principal); err != nil {
				return err
			}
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

// Locks whatever the status, so a freeze that landed after the ledger check still reads as a freeze. By id, as the EVM
// send gate locks them: a sweep prepares beside a payout's send on the same accounts.
func LockAccounts(tx *gorm.DB, lease Lease, nativeAssetID uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	type accountRow struct {
		ID           uuid.UUID `gorm:"column:id"`
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
		Status       string    `gorm:"column:status"`
	}
	var rows []accountRow
	assetIDs := []uuid.UUID{lease.ChainAssetID}
	if nativeAssetID != lease.ChainAssetID {
		assetIDs = append(assetIDs, nativeAssetID)
	}
	if err := tx.Raw(`
		SELECT id, chain_asset_id, status FROM ledger_accounts
		 WHERE blockchain_id = ? AND chain_asset_id IN ?
		 ORDER BY id FOR UPDATE
	`, lease.BlockchainID, assetIDs).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("lock ledger accounts: %w", err)
	}
	accounts := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		switch row.Status {
		case "active":
			accounts[row.ChainAssetID] = row.ID
		case "frozen":
			return nil, ErrAccountFrozen
		}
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
			"%w: active ledger principal asset account is unavailable", ErrInsufficientBalance)
	}
	feeAccount, ok := accounts[nativeAssetID]
	if !ok {
		return Hold{}, Hold{}, fmt.Errorf(
			"%w: active ledger native fee account is unavailable", ErrInsufficientBalance)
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
	if err := InsertHold(tx, lease, id, uuid.New(), hold); err != nil {
		return fmt.Errorf("persist %s %s reservation: %w", s.lane.Name, hold.Purpose, err)
	}
	return nil
}

func InsertHold(tx *gorm.DB, lease Lease, id, token uuid.UUID, hold Hold) error {
	inserted := tx.Exec(`
		INSERT INTO withdrawal_reservations (
			id, withdrawal_id, ledger_account_id,
			blockchain_id, chain_asset_id, purpose, generation,
			amount, status, withdrawal_fencing_token,
			reservation_token, reserved_by
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, 'active', ?, ?, ?)
	`, id, lease.WithdrawalID, hold.AccountID,
		lease.BlockchainID, hold.AssetID, hold.Purpose, lease.AttemptCount,
		hold.Amount.String(), lease.FencingToken,
		token, lease.Owner)
	if inserted.Error != nil {
		return inserted.Error
	}
	if inserted.RowsAffected != 1 {
		return errors.New("no row inserted")
	}
	return nil
}

// A lane bug, never the chain's: the row's kind names the key that signs it and whether it holds its principal.
var ErrSignedForAnotherKind = fmt.Errorf("%w: the signed transaction does not fit its withdrawal's kind", ErrSigningFailed)

// A sweep is signed by its deposit wallet's key and holds only its fee; every other kind by the treasury's key, with
// its principal held.
func (s *Store) checkSignedKind(tx *gorm.DB, lease Lease, signed Signed) error {
	var row struct {
		Kind   string     `gorm:"column:kind"`
		Source *uuid.UUID `gorm:"column:source_wallet_id"`
	}
	if err := tx.Raw(`SELECT kind, source_wallet_id FROM withdrawals WHERE id = ?`,
		lease.WithdrawalID).Scan(&row).Error; err != nil {
		return fmt.Errorf("read the %s withdrawal's kind: %w", s.lane.Name, err)
	}
	key, principal := TreasuryKeyReference(lease.BlockchainID), true
	if row.Kind == string(models.WithdrawalKindSweep) && row.Source != nil {
		key, principal = DepositKey{WalletID: *row.Source}.Reference(), false
	}
	if signed.KeyReference != key {
		return fmt.Errorf("%w: a %s signed by another key", ErrSignedForAnotherKind, row.Kind)
	}
	if (signed.Principal.Purpose != "") != principal {
		return fmt.Errorf("%w: only a sweep holds no principal, and this is a %s", ErrSignedForAnotherKind, row.Kind)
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
	args := []any{prepared.SignedTransactionIntentID, lease.WithdrawalID,
		lease.BlockchainID, lease.ChainAssetID, lease.AttemptCount, lease.FencingToken,
		s.lane.Protocol, string(identity), prepared.TxHash, signed.Wire, digest[:],
		signed.KeyReference, lease.Owner, signedAt}
	var columns, values string
	for _, column := range slices.Sorted(maps.Keys(signed.Columns)) {
		columns, values, args = columns+", "+column, values+", ?", append(args, signed.Columns[column])
	}
	result := tx.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, signer_key_reference,
			signed_by, signed_at`+columns+`
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?, ?, ?, ?, ?, ?`+values+`)
	`, args...)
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

var ErrInsufficientBalance = errors.New("insufficient confirmed ledger balance")

// A fence that lifts (a reorg case), never a shortfall: the payout waits for the thaw.
var ErrAccountFrozen = errors.New("a ledger account the withdrawal needs is frozen")

// What a claim released over a frozen account records; the claim filter then keeps it unclaimed.
const AccountFrozenCode = "ledger_account_frozen"

// The account of the payout's asset or of its network's fee asset is frozen.
const AccountFrozen = `EXISTS (
	SELECT 1
	  FROM ledger_accounts AS frozen
	  JOIN chain_assets AS frozen_asset ON frozen_asset.id = frozen.chain_asset_id
	 WHERE frozen.blockchain_id = candidate.blockchain_id AND frozen.status = 'frozen'
	   AND (frozen.chain_asset_id = candidate.chain_asset_id OR frozen_asset.standard = 'native'))`

// The reservation's own sums, net of every hold but the payout's own, never stricter than it: the principal's
// account covers it, and the native account feeAtomic after it (the same account for a native payout). A sweep holds
// no principal, so the native account covers its fee alone.
func LedgerCovers(feeAtomic *big.Int) string {
	fee := "0"
	if feeAtomic != nil {
		fee = feeAtomic.String()
	}
	return fmt.Sprintf(`EXISTS (
	SELECT 1
	  FROM chain_assets AS covered_native
	 WHERE covered_native.blockchain_id = candidate.blockchain_id AND covered_native.standard = 'native'
	   AND CASE WHEN candidate.kind = 'sweep' THEN %[2]s >= %[3]s
	            ELSE %[1]s >= candidate.amount
	                           + CASE WHEN covered_native.id = candidate.chain_asset_id THEN %[3]s ELSE 0 END
	                 AND CASE WHEN covered_native.id = candidate.chain_asset_id THEN TRUE ELSE %[2]s >= %[3]s END END)`,
		ledgerAvailable("candidate.chain_asset_id"), ledgerAvailable("covered_native.id"),
		fee+"::numeric / power(10::numeric, covered_native.decimals)")
}

// Mirrors validate_new_withdrawal_reservation: posted to the active account minus its holds but the payout's own.
func ledgerAvailable(asset string) string {
	return ledgerPostedLess(asset, ledgerHolds.HeldByOthers(asset))
}

// The posted total by key, less held: summed here, every queued payout read the asset's every posting.
func ledgerPostedLess(asset, held string) string {
	return `(COALESCE((
	    SELECT sum(balance.posted)
	      FROM ledger_accounts AS account
	      JOIN ledger_account_balances AS balance ON balance.ledger_account_id = account.id
	     WHERE account.chain_asset_id = ` + asset + ` AND account.status = 'active'), 0)
	  - ` + held + `)`
}

var ledgerHolds = Holds{
	From:  "ledger_accounts AS account JOIN active_ledger_holds AS hold ON hold.ledger_account_id = account.id",
	Where: "TRUE", Key: "account.chain_asset_id",
	Mine: "hold.hold_kind = 'withdrawal' AND hold.owner_id = candidate.id",
}

// Holds totalled by Key: From and Where (over alias hold) list active ones only, Mine picks the candidate's own.
type Holds struct{ From, Where, Key, Mine string }

// What every hold where Key is value totals: each key's total is read once per statement (uncorrelated, an InitPlan).
// Summed per candidate, a claim read every hold per payout it walked.
func (h Holds) Held(value string) string {
	return `COALESCE(((SELECT jsonb_object_agg(held.key, held.amount)
	      FROM (SELECT (` + h.Key + `)::text AS key, sum(hold.amount) AS amount
	              FROM ` + h.From + ` WHERE ` + h.Where + ` GROUP BY 1) AS held)
	    ->> (` + value + `)::text)::numeric, 0)`
}

// What others hold where Key is value: Held, less the candidate's own, read only once it holds anything.
func (h Holds) HeldByOthers(value string) string {
	return `(` + h.Held(value) + `
	  - CASE WHEN EXISTS (SELECT 1 FROM withdrawal_reservations AS own
	                       WHERE own.withdrawal_id = candidate.id AND own.status = 'active')
	         THEN COALESCE((SELECT sum(hold.amount) FROM ` + h.From + `
	                         WHERE (` + h.Where + `) AND (` + h.Key + `) = (` + value + `) AND (` + h.Mine + `)), 0)
	         ELSE 0 END)`
}

// Frozen first: a fenced account's balance reads as nothing, and a fence is no reason to fail.
func CheckLedger(tx *gorm.DB, withdrawalID uuid.UUID, feeAtomic *big.Int) error {
	var frozen, covered bool
	if err := tx.Raw(`SELECT `+AccountFrozen+`, `+LedgerCovers(feeAtomic)+`
		  FROM withdrawals AS candidate WHERE candidate.id = ?`,
		withdrawalID).Row().Scan(&frozen, &covered); err != nil {
		return fmt.Errorf("check the withdrawal's ledger balance: %w", err)
	}
	switch {
	case frozen:
		return ErrAccountFrozen
	case !covered:
		return ErrInsufficientBalance
	}
	return nil
}

// What a claim released over the reservation guard's refusal records; the schema refunds its attempt.
const CheckpointUnavailableCode = "canonical_checkpoint_unavailable"

// The names the reservation guards refuse with: the contract with the schema, where the message is only for people.
const (
	healthyCheckpointConstraint = "reservation_needs_healthy_checkpoint"
	PostedBalanceConstraint     = "reservation_within_posted_balance"
)

// The reservation guard re-reads the checkpoint the lane's gate saw healthy: a scanner fallen behind since is back-pressure.
func IsCheckpointUnavailable(err error) bool {
	var databaseError *pgconn.PgError
	return errors.As(err, &databaseError) && databaseError.Code == "55000" &&
		databaseError.ConstraintName == healthyCheckpointConstraint
}

// A precondition, not a failed delivery: retrying it only burns the attempt budget into attempts_exhausted.
func IsInsufficientBalance(err error) bool {
	if errors.Is(err, ErrInsufficientBalance) {
		return true
	}
	var databaseError *pgconn.PgError
	return errors.As(err, &databaseError) && databaseError.Code == "23514" &&
		databaseError.ConstraintName == PostedBalanceConstraint
}
