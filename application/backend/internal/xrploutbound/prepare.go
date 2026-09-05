package xrploutbound

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// PrepareSignedTransaction signs one withdrawal and records the evidence. The
// transaction is built field by field rather than autofilled: the lane must
// choose the ledger window (ck_xrpl_transaction_intents_window bounds it) and
// record every field it signed, so recovery decides against what was committed.
func (s *Store) PrepareSignedTransaction(
	ctx context.Context, lease Lease, signer Signer, request SigningRequest,
) (PreparedTransaction, error) {
	if s == nil || s.lane == nil || ctx == nil || signer == nil {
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

	var (
		sequence   uint32
		lastLedger uint32
		blob       string
	)
	prepared, err := s.lane.Prepare(ctx, lease, outbound.PrepareOptions{
		// Before any row lock, so every signing on this account queues in one
		// order and no pair can deadlock.
		Before: func(tx *gorm.DB) error {
			return lockSequenceLane(tx, lease.BlockchainID, signer.Address())
		},
		ReleasePriorHoldsReason: "resigned_at_the_same_account_sequence",
		ProviderID:              request.ProviderID,
	}, func(tx *gorm.DB, _ time.Time) (outbound.Signed, error) {
		execution, err := loadExecution(tx, lease)
		if err != nil {
			return outbound.Signed{}, err
		}
		// Exact comparison: classic addresses are case-significant base58.
		if signer.Address() != execution.SourceAddress {
			return outbound.Signed{}, fmt.Errorf(
				"%w: signer %q is not the network's bound signer %q",
				ErrNotAdmitted, signer.Address(), execution.SourceAddress)
		}
		// Before the key is touched: xrpl_transaction_intents_validate refuses
		// the same conditions, but by then the signature exists and the operator
		// gets a constraint violation instead of a reason.
		if err := checkIssuedPayment(tx, execution, request.FeeDrops); err != nil {
			return outbound.Signed{}, err
		}
		accounts, err := outbound.LockAccounts(tx, lease, execution.NativeChainAssetID)
		if err != nil {
			return outbound.Signed{}, err
		}
		principal, err := ledger.ParseExactAmount(execution.Amount)
		if err != nil {
			return outbound.Signed{}, errors.New("invalid durable XRPL withdrawal principal")
		}
		fee, err := ledger.ExactAmountFromAtomic(
			big.NewInt(request.FeeDrops), uint32(execution.NativeDecimals))
		if err != nil || fee.IsZero() {
			return outbound.Signed{}, errors.New("invalid durable XRPL network fee")
		}
		principalHold, feeHold, err := outbound.HoldsFor(
			accounts, lease, principal, execution.NativeChainAssetID, fee)
		if err != nil {
			return outbound.Signed{}, err
		}

		sequence, err = allocateAccountSequence(tx, execution, request.Account.Sequence)
		if err != nil {
			return outbound.Signed{}, err
		}
		lastLedger = request.Account.ValidatedLedger + request.LedgerWindow
		payment := map[string]any{
			"TransactionType":    "Payment",
			"Account":            execution.SourceAddress,
			"Destination":        execution.DestinationAddress,
			"Amount":             paymentAmount(execution),
			"Fee":                strconv.FormatInt(request.FeeDrops, 10),
			"Sequence":           sequence,
			"LastLedgerSequence": lastLedger,
		}
		if execution.DestinationTag != nil {
			payment["DestinationTag"] = *execution.DestinationTag
		}

		var hash string
		blob, hash, err = signer.Sign(payment)
		if err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		if blob == "" || hash == "" {
			return outbound.Signed{}, fmt.Errorf("%w: signer returned no blob or hash", ErrSigningFailed)
		}
		// The durable bytes are the blob's decoding, so a rebroadcast re-encodes
		// exactly what was signed.
		raw, err := hex.DecodeString(blob)
		if err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: signer returned a non-hex blob: %v", ErrSigningFailed, err)
		}
		return outbound.Signed{
			Wire: raw, TxHash: NormalizeHash(hash),
			Identity: map[string]any{
				"kind":                 "xrpl_payment",
				"account_sequence":     sequence,
				"last_ledger_sequence": lastLedger,
			},
			Principal: principalHold, Fee: feeHold,
			Sidecar: func(tx *gorm.DB, prepared outbound.Prepared) error {
				return insertXRPLIntent(tx, prepared, execution, request, sequence, lastLedger)
			},
		}, nil
	})
	if err != nil {
		return PreparedTransaction{}, err
	}
	return PreparedTransaction{
		Prepared: prepared, AccountSequence: sequence, LastLedgerSequence: lastLedger,
		FeeDrops: request.FeeDrops, blob: blob,
	}, nil
}

// paymentAmount renders the Payment's Amount field: XRP is a decimal string of
// drops (a JSON number would be a float64 and lose precision), an issued
// currency a {currency, issuer, value} object whose value is likewise a string.
// No SendMax and no partial-payment flag: both would let the ledger deliver
// less than the value reserved.
func paymentAmount(execution Execution) any {
	if !execution.IsIssued() {
		return strconv.FormatInt(execution.AmountDrops, 10)
	}
	return map[string]any{
		"currency": execution.IssuedCurrency,
		"issuer":   execution.IssuedIssuer,
		"value":    execution.Amount,
	}
}

// sequenceLaneKey is the advisory-lock key that serializes sequence allocation
// for one treasury account across withdrawals and replicas. The node cannot:
// account_info reports what the chain consumed, and a signed-but-unincluded
// transaction consumed nothing, so two signings would read one number. There
// is no row meaning "next sequence" to lock, and the max-then-insert pair is
// what READ COMMITTED would interleave. The key must never change: a rolling
// deploy would put old and new replicas on two different mutexes.
func sequenceLaneKey(blockchainID uuid.UUID, signerAddress string) string {
	return "xrpl-outbound-sequence:" + blockchainID.String() + ":" + signerAddress
}

func lockSequenceLane(tx *gorm.DB, blockchainID uuid.UUID, signerAddress string) error {
	key := sequenceLaneKey(blockchainID, signerAddress)
	if err := tx.Exec(
		"SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", key).Error; err != nil {
		return fmt.Errorf("lock the XRPL outbound sequence lane: %w", err)
	}
	return nil
}

// allocateAccountSequence chooses the sequence this signing will bear, in this
// order: (1) one of this withdrawal's transactions is on chain, so the node's
// sequence is used unchanged and xrpl_transaction_intents_validate refuses the
// second sequence over a landed transaction, the referee staying in the
// database; (2) this withdrawal has an intent not provably absent, so its
// sequence is reused, the two being mutually exclusive on chain; (3) otherwise
// the lowest sequence from the node's up that no other withdrawal's transaction
// holds, a hold lasting while its window is open as far as this deployment has
// ingested or once it is on chain. Lowest rather than one past the highest,
// because rippled applies in sequence order and a hole stalls the account.
func allocateAccountSequence(
	tx *gorm.DB, execution Execution, nodeSequence uint32,
) (uint32, error) {
	var row struct {
		Sequence int64 `gorm:"column:account_sequence"`
	}
	result := tx.Raw(`
		WITH held AS (
		    SELECT DISTINCT other.account_sequence AS sequence
		      FROM xrpl_transaction_intents AS other
		     WHERE other.blockchain_id = @blockchain
		       AND other.source_address = @source
		       AND other.withdrawal_id <> @withdrawal
		       AND other.account_sequence >= @node
		       AND (NOT EXISTS (
		                SELECT 1
		                  FROM chain_sync_checkpoints AS checkpoint
		                 WHERE checkpoint.blockchain_id = other.blockchain_id
		                   AND checkpoint.stream = 'live:xrpl:canonical:v1'
		                   AND checkpoint.next_position > other.last_ledger_sequence)
		            OR EXISTS (
		                SELECT 1
		                  FROM signed_transaction_intents AS signed
		                  JOIN chain_transactions AS landed
		                    ON landed.blockchain_id = signed.blockchain_id
		                   AND landed.tx_hash = signed.tx_hash
		                   AND landed.state <> 'reverted'
		                 WHERE signed.id = other.signed_transaction_intent_id))
		)
		SELECT COALESCE(
		    (SELECT mine.account_sequence
		       FROM xrpl_transaction_intents AS mine
		      WHERE mine.withdrawal_id = @withdrawal
		        AND mine.blockchain_id = @blockchain
		        AND NOT EXISTS (
		            SELECT 1
		              FROM signed_transaction_intents AS signed
		              JOIN chain_transactions AS landed
		                ON landed.blockchain_id = signed.blockchain_id
		               AND landed.tx_hash = signed.tx_hash
		               AND landed.state <> 'reverted'
		             WHERE signed.withdrawal_id = @withdrawal
		               AND signed.blockchain_id = @blockchain
		               AND signed.protocol = 'xrpl')
		        AND NOT xrpl_signed_send_is_provably_absent(@withdrawal, @blockchain)
		      ORDER BY mine.account_sequence DESC
		      LIMIT 1),
		    (SELECT min(candidate.sequence)
		       FROM (SELECT @node AS sequence
		             UNION ALL
		             SELECT held.sequence + 1 FROM held) AS candidate
		      WHERE NOT EXISTS (
		          SELECT 1 FROM held WHERE held.sequence = candidate.sequence))
		) AS account_sequence
	`, map[string]any{
		"withdrawal": execution.Lease.WithdrawalID,
		"blockchain": execution.Lease.BlockchainID,
		"source":     execution.SourceAddress,
		"node":       int64(nodeSequence),
	}).Scan(&row)
	if result.Error != nil {
		return 0, fmt.Errorf("allocate the XRPL account sequence: %w", result.Error)
	}
	// xrpl_transaction_intents_account_sequence_check bounds this too; refusing
	// here names the value.
	if row.Sequence <= 0 || row.Sequence > 4294967295 {
		return 0, fmt.Errorf(
			"XRPL account sequence %d is outside the protocol's range", row.Sequence)
	}
	return uint32(row.Sequence), nil
}

// insertXRPLIntent writes the sidecar xrpl_transaction_intents_validate
// enforces the single-send rule against: a second intent is admitted only at
// the same sequence, or once the previous one is provably absent.
func insertXRPLIntent(
	tx *gorm.DB, prepared outbound.Prepared, execution Execution, request SigningRequest,
	sequence, lastLedger uint32,
) error {
	var tag any
	if execution.DestinationTag != nil {
		tag = *execution.DestinationTag
	}
	// Exactly one amount form per row (ck_xrpl_transaction_intents_one_amount);
	// the insert trigger checks the issued triple against the withdrawal's own
	// asset and amount.
	var drops, currency, issuer, value any
	if execution.IsIssued() {
		currency, issuer, value = execution.IssuedCurrency, execution.IssuedIssuer, execution.Amount
	} else {
		drops = execution.AmountDrops
	}
	result := tx.Exec(`
		INSERT INTO xrpl_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, project_id, blockchain_id,
			account_sequence, last_ledger_sequence, signed_at_ledger,
			source_address, destination_address, destination_tag,
			amount_drops, issued_currency, issued_issuer, issued_value, fee_drops
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.ProjectID, execution.Lease.BlockchainID,
		sequence, lastLedger, request.Account.ValidatedLedger,
		execution.SourceAddress, execution.DestinationAddress, tag,
		drops, currency, issuer, value, request.FeeDrops)
	if result.Error != nil {
		return fmt.Errorf("persist XRPL transaction intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist XRPL transaction intent: no row inserted")
	}
	return nil
}
