package xrploutbound

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// PrepareSignedTransaction signs one withdrawal and records the evidence.
//
// # Why the transaction is built field by field rather than autofilled
//
// The SDK's Autofill would pick its own Sequence, Fee and LastLedgerSequence.
// This lane must CHOOSE the window — migration 44 bounds it, because an
// unbounded one leaves a signed transaction includable for hours and makes the
// no-send proof unreachable — and must record every field it signed, so that a
// recovery decision later is made against what was actually committed rather
// than against a guess at what the SDK chose.
func (s *Store) PrepareSignedTransaction(
	ctx context.Context, lease Lease, signer Signer, request SigningRequest,
) (PreparedTransaction, error) {
	if s == nil || s.db == nil || ctx == nil || signer == nil {
		return PreparedTransaction{}, ErrInvalidStore
	}
	if request.LedgerWindow == 0 || request.LedgerWindow > maxLedgerWindow {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: ledger window must be between 1 and %d", ErrInvalidStore, maxLedgerWindow)
	}
	if request.FeeDrops <= 0 {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: a positive fee is required", ErrInvalidStore)
	}
	if request.Account.Sequence == 0 || request.Account.ValidatedLedger == 0 {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: account state is incomplete", ErrInvalidStore)
	}

	var prepared PreparedTransaction
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		execution, err := loadExecution(tx, lease)
		if err != nil {
			return err
		}
		// Compared EXACTLY. XRPL classic addresses are base58 and case
		// significant, so folding either side would produce a string no valid
		// address equals and the mismatch would go unnoticed until signing.
		if signer.Address() != execution.SourceAddress {
			return fmt.Errorf(
				"%w: signer %q is not the network's bound signer %q",
				ErrNotAdmitted, signer.Address(), execution.SourceAddress)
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

		lastLedger := request.Account.ValidatedLedger + request.LedgerWindow
		payment := map[string]any{
			"TransactionType": "Payment",
			"Account":         execution.SourceAddress,
			"Destination":     execution.DestinationAddress,
			// Drops are a STRING on the wire. A JSON number would be a float in
			// most decoders, and 100 billion XRP in drops exceeds float64's exact
			// integer range.
			"Amount":             strconv.FormatInt(execution.AmountDrops, 10),
			"Fee":                strconv.FormatInt(request.FeeDrops, 10),
			"Sequence":           request.Account.Sequence,
			"LastLedgerSequence": lastLedger,
		}
		if execution.DestinationTag != nil {
			payment["DestinationTag"] = *execution.DestinationTag
		}

		blob, hash, err := signer.Sign(payment)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		if blob == "" || hash == "" {
			return fmt.Errorf("%w: signer returned no blob or hash", ErrSigningFailed)
		}
		txHash := NormalizeHash(hash)

		now, err := databaseTime(tx)
		if err != nil {
			return err
		}
		principal, err := ledger.ParseExactAmount(execution.Amount)
		if err != nil {
			return errors.New("invalid durable XRPL withdrawal principal")
		}
		fee, err := ledger.ExactAmountFromAtomic(
			big.NewInt(request.FeeDrops), uint32(execution.NativeDecimals))
		if err != nil || fee.IsZero() {
			return errors.New("invalid durable XRPL network fee")
		}

		prepared = PreparedTransaction{
			WithdrawalID:              execution.Lease.WithdrawalID,
			WithdrawalFencingToken:    execution.Lease.FencingToken,
			SignedTransactionIntentID: uuid.New(),
			BroadcastAttemptID:        uuid.New(), BroadcastAttemptToken: uuid.New(),
			PrincipalReservationID: uuid.New(), FeeReservationID: uuid.New(),
			TxHash: txHash, AccountSequence: request.Account.Sequence,
			LastLedgerSequence: lastLedger, FeeDrops: request.FeeDrops,
			blob: blob,
		}

		// Release the previous attempt's ledger holds before taking this one's.
		// uq_withdrawal_reservations_active permits one active hold per purpose,
		// and a retry legitimately holds a different fee. Releasing and re-taking
		// inside this transaction means the balance is never actually spendable
		// to anyone else in between.
		if err := releasePriorLedgerHolds(tx, execution); err != nil {
			return err
		}
		if err := insertLedgerHold(tx, prepared.PrincipalReservationID, execution,
			principalAccount, "principal", execution.Lease.ChainAssetID, principal); err != nil {
			return err
		}
		if err := insertLedgerHold(tx, prepared.FeeReservationID, execution,
			feeAccount, "network_fee", execution.NativeChainAssetID, fee); err != nil {
			return err
		}
		if err := insertSignedIntent(tx, prepared, execution, blob, now); err != nil {
			return err
		}
		if err := insertXRPLIntent(tx, prepared, execution, request); err != nil {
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
	// On XRPL the principal and the fee are the same asset, so this is normally
	// one row. The shape matches the other chains so the accounting reads the
	// same everywhere rather than being a special case.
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
		return nil, fmt.Errorf("lock XRPL project asset accounts: %w", err)
	}
	accounts := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		accounts[row.ChainAssetID] = row.ID
	}
	return accounts, nil
}

// releasePriorLedgerHolds clears any hold left by an earlier attempt. On a first
// attempt it matches nothing, which is why it is unconditional.
func releasePriorLedgerHolds(tx *gorm.DB, execution Execution) error {
	return tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released',
		       release_reason_code = 'resigned_at_the_same_account_sequence',
		       released_by = ?, terminal_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE withdrawal_id = ? AND status = 'active'
	`, execution.Lease.Owner, execution.Lease.WithdrawalID).Error
}

func insertLedgerHold(
	tx *gorm.DB, id uuid.UUID, execution Execution, accountID uuid.UUID,
	purpose string, assetID uuid.UUID, amount ledger.ExactAmount,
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
		return fmt.Errorf("persist XRPL %s reservation: %w", purpose, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("persist XRPL %s reservation: no row inserted", purpose)
	}
	return nil
}

func insertSignedIntent(
	tx *gorm.DB, prepared PreparedTransaction, execution Execution,
	blob string, signedAt time.Time,
) error {
	identity, err := json.Marshal(map[string]any{
		"kind":                 "xrpl_payment",
		"account_sequence":     prepared.AccountSequence,
		"last_ledger_sequence": prepared.LastLedgerSequence,
	})
	if err != nil {
		return errors.New("encode signed XRPL protocol identity")
	}
	// The blob is hex on the wire; the durable bytes are its decoding, so a
	// rebroadcast re-encodes exactly what was signed rather than a re-rendering.
	raw, err := hex.DecodeString(blob)
	if err != nil {
		return fmt.Errorf("%w: signer returned a non-hex blob: %v", ErrSigningFailed, err)
	}
	digest := sha256.Sum256(raw)
	result := tx.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'xrpl', ?::jsonb, ?, ?, ?, ?, ?, ?, ?, ?)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.ProjectID, execution.Lease.BlockchainID,
		execution.Lease.ChainAssetID, execution.Lease.AttemptCount,
		execution.Lease.FencingToken, string(identity), prepared.TxHash,
		raw, digest[:], serializer,
		"local-chain-signer-binding-v1:"+execution.Lease.BlockchainID.String(),
		signerKeyVersion, execution.Lease.Owner, signedAt)
	if result.Error != nil {
		return fmt.Errorf("persist signed XRPL intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist signed XRPL intent: no row inserted")
	}
	return nil
}

// insertXRPLIntent writes the sidecar migration 44 enforces the single-send rule
// against: a second intent is admitted only when it reuses the sequence, or when
// the previous one's ledger window has closed.
func insertXRPLIntent(
	tx *gorm.DB, prepared PreparedTransaction, execution Execution, request SigningRequest,
) error {
	var tag any
	if execution.DestinationTag != nil {
		tag = *execution.DestinationTag
	}
	result := tx.Exec(`
		INSERT INTO xrpl_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, project_id, blockchain_id,
			account_sequence, last_ledger_sequence, signed_at_ledger,
			source_address, destination_address, destination_tag,
			amount_drops, fee_drops
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.ProjectID, execution.Lease.BlockchainID,
		prepared.AccountSequence, prepared.LastLedgerSequence,
		request.Account.ValidatedLedger,
		execution.SourceAddress, execution.DestinationAddress, tag,
		execution.AmountDrops, prepared.FeeDrops)
	if result.Error != nil {
		return fmt.Errorf("persist XRPL transaction intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist XRPL transaction intent: no row inserted")
	}
	return nil
}

func insertBroadcastAttempt(
	tx *gorm.DB, prepared PreparedTransaction, execution Execution,
	providerID string, startedAt time.Time,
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
		return fmt.Errorf("persist XRPL broadcast attempt: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist XRPL broadcast attempt: no row inserted")
	}
	return nil
}
