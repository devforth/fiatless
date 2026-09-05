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
		// FIRST, before any row lock, so every signing on this account queues
		// in one order and no pair of them can deadlock against each other.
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
		// Compared EXACTLY. XRPL classic addresses are base58 and case
		// significant, so folding either side would produce a string no valid
		// address equals and the mismatch would go unnoticed until signing.
		if signer.Address() != execution.SourceAddress {
			return outbound.Signed{}, fmt.Errorf(
				"%w: signer %q is not the network's bound signer %q",
				ErrNotAdmitted, signer.Address(), execution.SourceAddress)
		}
		// BEFORE the key is touched. Migration 94's insert trigger refuses the
		// same conditions and is what makes them unskippable, but by then the
		// signature already exists in this process's memory and the operator
		// gets a constraint violation instead of "provision a trust line". This
		// is the same predicate, asked early, for the message.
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
		// The blob is hex on the wire; the durable bytes are its decoding, so a
		// rebroadcast re-encodes exactly what was signed rather than a
		// re-rendering.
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

// paymentAmount renders the Payment's Amount field in the shape the asset
// requires.
//
// XRP is a DECIMAL STRING of drops — a JSON number would be a float64 in most
// decoders, and 100 billion XRP in drops is past float64's exact integer range.
// An issued currency is an OBJECT, and its value is likewise a string: it
// carries up to 16 significant digits with its own exponent, so a JSON number
// would round somebody's payment in its last digits with nothing to notice.
//
// There is deliberately no SendMax and no partial-payment flag. Both would let
// the ledger deliver less than the value here — through a currency conversion or
// a path that ran short — and this lane's whole accounting says the destination
// received exactly what was reserved.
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

// lockSequenceLane serializes sequence allocation for one treasury account
// across withdrawals AND replicas.
//
// The node cannot do this job. account_info reports the sequence the CHAIN has
// consumed, and a signed-but-unincluded transaction has consumed nothing — so
// two withdrawals signed seconds apart both read the same number, both sign it,
// and the chain includes one. The loser is not merely wasteful: its window is
// open, so migration 44 refuses it a different sequence, and it burns attempts
// until that window closes.
//
// # Why an advisory lock and not a row lock
//
// There is no row that means "this account's next sequence". The intents table
// holds what was ALLOCATED, and the allocation is a read of its maximum followed
// by an insert — two statements that READ COMMITTED lets two transactions
// interleave. The advisory lock is what makes that pair atomic, and it is
// transaction-scoped so a crashed replica releases it at disconnect.
//
// The key is fixed forever. Changing it during a rolling deploy would put old
// and new replicas on two different mutexes and silently unserialize exactly
// what this exists to serialize, so the address is in it from the start rather
// than added later when a second signer appears.
func sequenceLaneKey(blockchainID uuid.UUID, signerAddress string) string {
	// Not folded: XRPL classic addresses are base58 and case significant, and a
	// folded key is a DIFFERENT lock from the one the rest of the lane takes.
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

// allocateAccountSequence chooses the sequence this signing will bear.
//
// Three cases, in this order, and the order is the whole design:
//
//  1. One of this withdrawal's own transactions is ON CHAIN. Then the node's
//     sequence is used UNCHANGED — which, after an inclusion, is a different one
//     — so migration 44's single-send rule sees a second sequence over a landed
//     transaction and refuses the signing. The referee stays in the database: a
//     Go-side refusal here would be a second, weaker copy of that rule.
//
//  2. This withdrawal has an intent that is not provably absent. It may still be
//     included, so the new signing REUSES its sequence: the two are mutually
//     exclusive on chain, which is what makes a retry or a fee bump free, and it
//     is the only sequence migration 44 will admit while that window is open.
//
//  3. Otherwise the LOWEST sequence, from the node's up, that no other
//     withdrawal's transaction holds. A transaction holds its sequence while
//     its window is still open as far as this deployment has ingested, or once
//     it is on chain; a closed window with nothing on chain consumed nothing.
//     Skipping a held sequence is what stops the collision. Taking the lowest
//     free one, rather than one past the highest held, is what keeps the
//     account moving: rippled applies transactions in sequence order, so a
//     signing that steps over a hole waits on the hole, and a lane where each
//     retry stepped over the other's live sequence burned every attempt with
//     the account's sequence never advancing.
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
	// Migration 44's CHECK bounds this too; refusing here states which value was
	// rejected instead of leaving a constraint name three layers down.
	if row.Sequence <= 0 || row.Sequence > 4294967295 {
		return 0, fmt.Errorf(
			"XRPL account sequence %d is outside the protocol's range", row.Sequence)
	}
	return uint32(row.Sequence), nil
}

// insertXRPLIntent writes the sidecar migration 44 enforces the single-send rule
// against: a second intent is admitted only when it reuses the sequence, or when
// the previous one's ledger window has closed.
func insertXRPLIntent(
	tx *gorm.DB, prepared outbound.Prepared, execution Execution, request SigningRequest,
	sequence, lastLedger uint32,
) error {
	var tag any
	if execution.DestinationTag != nil {
		tag = *execution.DestinationTag
	}
	// Exactly one amount form per row, matching what was actually signed above.
	// ck_xrpl_transaction_intents_one_amount enforces it and migration 94's
	// trigger checks the issued triple against the withdrawal's own asset and
	// amount, so a row that disagreed with the bytes cannot be committed.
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
