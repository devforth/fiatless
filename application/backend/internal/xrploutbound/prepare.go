package xrploutbound

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A payout signed again at its live sequence in the same validated ledger signs the bytes it holds; it waits uncharged.
const validatedLedgerUnchangedCode = "validated_ledger_unchanged"

// How far past the scanner's last ledger a node's validated ledger may be for a signing to count its window from it.
const MaxLedgerLead = 20

var ErrLedgerAheadOfScanner = errors.New(
	"the XRPL node's validated ledger is further past the last ledger the scanner read than a signing may count from")

// Where a signed payment's window starts: the node's validated ledger, never below the scanner's last ledger and
// never more than MaxLedgerLead past it, so no node can keep a signed payment alive past what the scanner will read.
func WindowStart(tx *gorm.DB, blockchainID uuid.UUID, nodeLedger uint32) (uint32, error) {
	var scanned int64
	// No checkpoint reads as no ledger read: a wait, as the reservation guard names it.
	if err := tx.Raw(`
		SELECT COALESCE((SELECT next_position - 1 FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = 'live:xrpl:canonical:v1'), -1)`, blockchainID).Row().Scan(&scanned); err != nil {
		return 0, fmt.Errorf("read the last ledger the XRPL scanner read: %w", err)
	}
	if scanned > math.MaxUint32 {
		return 0, fmt.Errorf("the XRPL scanner's last ledger %d is no ledger index", scanned)
	}
	if scanned < 0 || int64(nodeLedger) > scanned+MaxLedgerLead {
		return 0, fmt.Errorf("%w: the node's is %d and the scanner's %d", ErrLedgerAheadOfScanner, nodeLedger, scanned)
	}
	return uint32(max(int64(nodeLedger), scanned)), nil
}

// Built field by field, not autofilled: recovery must decide against exactly what was signed.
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

	var (
		sequence   uint32
		lastLedger uint32
		blob       string
	)
	prepared, err := s.lane.Prepare(ctx, lease, outbound.PrepareOptions{
		// Before any row lock, so signings on this account queue in one order and cannot deadlock.
		Before: func(tx *gorm.DB) error {
			return lockSequenceLane(tx, lease.BlockchainID, signer.Address())
		},
		ReleasePriorHoldsReason: "resigned_at_the_same_account_sequence",
		ProviderID:              request.ProviderID,
		LedgerFee:               big.NewInt(request.FeeDrops),
	}, func(tx *gorm.DB, _ time.Time) (outbound.Signed, error) {
		// After the ledger check: an unfunded treasury has no state, and the ledger's refusal must name itself.
		if request.Account.Sequence == 0 || request.Account.ValidatedLedger == 0 {
			return outbound.Signed{}, fmt.Errorf("%w: account state is incomplete", ErrInvalidStore)
		}
		execution, err := loadExecution(tx, lease)
		if err != nil {
			return outbound.Signed{}, err
		}
		// Exact comparison: classic addresses are case-significant base58.
		if signer.Address() != execution.SourceAddress {
			return outbound.Signed{}, fmt.Errorf(
				"%w: signer %q is not the account %q the withdrawal leaves",
				ErrNotAdmitted, signer.Address(), execution.SourceAddress)
		}
		// Before the key is touched: the trigger refuses the same, but only as a bare constraint violation.
		if err := checkIssuedPayment(tx, execution, request.FeeDrops); err != nil {
			return outbound.Signed{}, err
		}
		// A sweep's own deposit account pays it; every other kind's, the treasury.
		funds := checkReserve
		if execution.IsSweep() {
			funds = checkSweepFunds
		}
		if err := funds(tx, execution, request.FeeDrops); err != nil {
			return outbound.Signed{}, err
		}
		accounts, err := outbound.LockAccounts(tx, lease, execution.NativeChainAssetID)
		if err != nil {
			return outbound.Signed{}, err
		}
		fee, err := ledger.ExactAmountFromAtomic(
			big.NewInt(request.FeeDrops), uint32(execution.NativeDecimals))
		if err != nil || fee.IsZero() {
			return outbound.Signed{}, errors.New("invalid durable XRPL network fee")
		}
		principalHold, feeHold, err := holds(accounts, execution, fee)
		if err != nil {
			return outbound.Signed{}, err
		}

		sequence, err = allocateAccountSequence(tx, execution, request.Account.Sequence)
		if err != nil {
			return outbound.Signed{}, err
		}
		start, err := WindowStart(tx, lease.BlockchainID, request.Account.ValidatedLedger)
		if err != nil {
			return outbound.Signed{}, err
		}
		lastLedger = start + request.LedgerWindow

		var hash string
		blob, hash, err = signer.Sign(
			withdrawalPayment(execution, request.FeeDrops, sequence, lastLedger))
		if err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		if blob == "" || hash == "" {
			return outbound.Signed{}, fmt.Errorf("%w: signer returned no blob or hash", ErrSigningFailed)
		}
		raw, err := hex.DecodeString(blob)
		if err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: signer returned a non-hex blob: %v", ErrSigningFailed, err)
		}
		// The signer's word is not evidence: the bytes must hash to its id and say exactly this payment.
		if err := RequireBlobHash(raw, hash); err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		// Built afresh, not the map handed over: a signer that edits it in place must not edit the check.
		if err := VerifySignedPayment(raw,
			withdrawalPayment(execution, request.FeeDrops, sequence, lastLedger)); err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		return outbound.Signed{
			Wire: raw, TxHash: NormalizeHash(hash),
			Identity: map[string]any{
				"kind":                 "xrpl_payment",
				"account_sequence":     sequence,
				"last_ledger_sequence": lastLedger,
			},
			Principal: principalHold, Fee: feeHold, KeyReference: outbound.KeyReference(signer, lease.BlockchainID),
			Sidecar: func(tx *gorm.DB, prepared outbound.Prepared) error {
				return insertXRPLIntent(tx, prepared, execution, request.FeeDrops, sequence, lastLedger)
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

// A sweep holds its fee alone: what it moves leaves a deposit address, not the ledger.
func holds(
	accounts map[uuid.UUID]uuid.UUID, execution Execution, fee ledger.ExactAmount,
) (outbound.Hold, outbound.Hold, error) {
	if !execution.IsSweep() {
		principal, err := ledger.ParseExactAmount(execution.Amount)
		if err != nil {
			return outbound.Hold{}, outbound.Hold{}, errors.New("invalid durable XRPL withdrawal principal")
		}
		return outbound.HoldsFor(accounts, execution.Lease, principal, execution.NativeChainAssetID, fee)
	}
	account, ok := accounts[execution.NativeChainAssetID]
	if !ok {
		return outbound.Hold{}, outbound.Hold{}, fmt.Errorf(
			"%w: active project native fee account is unavailable", outbound.ErrInsufficientBalance)
	}
	return outbound.Hold{}, outbound.Hold{
		Purpose: "network_fee", AccountID: account, AssetID: execution.NativeChainAssetID, Amount: fee,
	}, nil
}

// The sweep no longer fits its deposit account, or its fee passes the ceiling it was planned under: it fails unsigned
// and uncharged, and the planner plans the wallet again.
var ErrSweepStale = errors.New("the XRPL sweep no longer fits its deposit account")

// The fence under the sequence lock: the deposit's live reading, as its claim recorded it, must keep its reserve once
// the amount and the fee leave it (XRPL-06), since an owner count or a voted reserve can grow after planning.
func checkSweepFunds(tx *gorm.DB, execution Execution, feeDrops int64) error {
	if feeDrops > execution.MaxFeeDrops {
		return fmt.Errorf("%w: the fee of %d drops passes its ceiling of %d",
			ErrSweepStale, feeDrops, execution.MaxFeeDrops)
	}
	var spendable *int64
	if err := tx.Raw(`SELECT xrpl_account_spendable_drops(?, ?)`,
		execution.Lease.BlockchainID, execution.SourceAddress).Scan(&spendable).Error; err != nil {
		return fmt.Errorf("read the XRPL deposit account's reserve: %w", err)
	}
	// NULL means never observed; an unobserved account must not read as solvent.
	if spendable == nil || *spendable < execution.AmountDrops+feeDrops {
		return fmt.Errorf("%w: %s cannot pay %d drops and a %d-drop fee above its reserve",
			ErrSweepStale, execution.SourceAddress, execution.AmountDrops, feeDrops)
	}
	return nil
}

func withdrawalPayment(
	execution Execution, feeDrops int64, sequence, lastLedger uint32,
) map[string]any {
	payment := map[string]any{
		"TransactionType":    "Payment",
		"Account":            execution.SourceAddress,
		"Destination":        execution.DestinationAddress,
		"Amount":             paymentAmount(execution),
		"Fee":                strconv.FormatInt(feeDrops, 10),
		"Sequence":           sequence,
		"LastLedgerSequence": lastLedger,
	}
	if execution.DestinationTag != nil {
		payment["DestinationTag"] = *execution.DestinationTag
	}
	return payment
}

// Amounts are strings: a JSON number would be a float64 and lose precision.
// No SendMax or partial-payment flag: either lets the ledger deliver less than reserved.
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

// Serializes sequence allocation per account: the node cannot, as an unincluded signing consumed nothing.
// Never change the key: during a rolling deploy old and new replicas would hold different mutexes.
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

// Reuses this withdrawal's live intent's sequence (the two are mutually exclusive on chain); otherwise the
// lowest free one from the node's up, not one past the highest: rippled applies in order and a hole stalls.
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
		    -- The newest signing is the live one: a sequence it re-signed below may sit beside a dead, higher one.
		    (SELECT mine.account_sequence
		       FROM xrpl_transaction_intents AS mine
		       JOIN signed_transaction_intents AS generation
		         ON generation.id = mine.signed_transaction_intent_id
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
		      ORDER BY generation.signing_generation DESC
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
	if row.Sequence <= 0 || row.Sequence > 4294967295 {
		return 0, fmt.Errorf(
			"XRPL account sequence %d is outside the protocol's range", row.Sequence)
	}
	return uint32(row.Sequence), nil
}

// The hold's case code: a payout's earlier send may have landed where the scanner did not see it.
const sequenceUsedUnseenCode = "xrpl_sequence_used_unseen"

type sequenceCheck int

const (
	sequenceClear sequenceCheck = iota
	// Another payout's send at that sequence, or a node behind the window, may still explain it: the scanner decides.
	sequencePending
	sequenceHeld
)

// Before a provably absent payout is signed again, failed or freed: a send of it whose sequence the account has used
// with nothing recorded using it may have paid it unseen, as a ledger list that drops its last transaction hides one.
// A nil account asks only whether the node's answer is needed.
func checkUsedSequences(
	tx *gorm.DB, withdrawalID, blockchainID uuid.UUID, account *AccountState,
) (sequenceCheck, uuid.UUID, error) {
	var nodeSequence, nodeLedger int64
	if account != nil {
		nodeSequence, nodeLedger = int64(account.Sequence), int64(account.ValidatedLedger)
	}
	var sends []struct {
		IntentID uuid.UUID `gorm:"column:intent_id"`
		Used     bool      `gorm:"column:used"`
		Pending  bool      `gorm:"column:pending"`
	}
	if err := tx.Raw(`
		SELECT mine.signed_transaction_intent_id AS intent_id,
		       mine.account_sequence < @sequence AS used,
		       -- the node answered from before the window closed, or another payout's send there may still land
		       @ledger < mine.last_ledger_sequence OR EXISTS (
		           SELECT 1 FROM xrpl_transaction_intents AS other
		            WHERE other.blockchain_id = mine.blockchain_id
		              AND other.source_address = mine.source_address
		              AND other.account_sequence = mine.account_sequence
		              AND other.withdrawal_id <> mine.withdrawal_id
		              AND NOT EXISTS (
		                  SELECT 1 FROM chain_sync_checkpoints AS checkpoint
		                   WHERE checkpoint.blockchain_id = other.blockchain_id
		                     AND checkpoint.stream = 'live:xrpl:canonical:v1'
		                     AND checkpoint.next_position > other.last_ledger_sequence + 1)) AS pending
		  FROM xrpl_transaction_intents AS mine
		 WHERE mine.withdrawal_id = @withdrawal
		   AND mine.blockchain_id = @blockchain
		   AND xrpl_signed_send_is_provably_absent(@withdrawal, @blockchain)
		   -- no other payout's send that landed used it
		   AND NOT EXISTS (
		       SELECT 1
		         FROM xrpl_transaction_intents AS other
		         JOIN signed_transaction_intents AS signed ON signed.id = other.signed_transaction_intent_id
		         JOIN chain_transactions AS landed
		           ON landed.blockchain_id = signed.blockchain_id
		          AND landed.tx_hash = signed.tx_hash
		          AND landed.state <> 'reverted'
		        WHERE other.blockchain_id = mine.blockchain_id
		          AND other.source_address = mine.source_address
		          AND other.account_sequence = mine.account_sequence
		          AND other.withdrawal_id <> mine.withdrawal_id)
		   -- nor did an operator rule on it
		   AND NOT EXISTS (
		       SELECT 1 FROM outbound_reconciliation_cases AS ruled
		        WHERE ruled.signed_transaction_intent_id = mine.signed_transaction_intent_id
		          AND ruled.status IN ('resolved', 'cancelled'))
		 ORDER BY mine.account_sequence
	`, map[string]any{
		"withdrawal": withdrawalID, "blockchain": blockchainID,
		"sequence": nodeSequence, "ledger": nodeLedger,
	}).Scan(&sends).Error; err != nil {
		return 0, uuid.Nil, fmt.Errorf("check the XRPL payout's used sequences: %w", err)
	}
	if account == nil && len(sends) > 0 {
		return sequencePending, uuid.Nil, nil
	}
	check := sequenceClear
	for _, send := range sends {
		switch {
		case send.Used && !send.Pending:
			return sequenceHeld, send.IntentID, nil
		case send.Pending:
			check = sequencePending
		}
	}
	return check, uuid.Nil, nil
}

// The trigger admits a second intent only at the same sequence or once the previous is provably absent.
func insertXRPLIntent(
	tx *gorm.DB, prepared outbound.Prepared, execution Execution, feeDrops int64,
	sequence, lastLedger uint32,
) error {
	// Exactly one amount form per row (ck_xrpl_transaction_intents_one_amount).
	var drops, currency, issuer, value any
	if execution.IsIssued() {
		currency, issuer, value = execution.IssuedCurrency, execution.IssuedIssuer, execution.Amount
	} else {
		drops = execution.AmountDrops
	}
	result := tx.Exec(`
		INSERT INTO xrpl_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, blockchain_id,
			account_sequence, last_ledger_sequence, source_address, destination_address,
			amount_drops, issued_currency, issued_issuer, issued_value, fee_drops
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.BlockchainID, sequence, lastLedger,
		execution.SourceAddress, execution.DestinationAddress,
		drops, currency, issuer, value, feeDrops)
	if result.Error != nil {
		return fmt.Errorf("persist XRPL transaction intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist XRPL transaction intent: no row inserted")
	}
	return nil
}
