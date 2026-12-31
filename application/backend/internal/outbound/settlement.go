package outbound

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// validate_withdrawal_settlement_posting admits a fee posting on a failed withdrawal only with this exact code.
const ProtocolExecutionFailed = "protocol_execution_failed"

// A zero fee (ordinary on Tron) releases the fee hold: the ledger refuses a zero posting.
const FeeNotCharged = "fee_not_charged"

// An internal move's holds are released, never consumed: its legs and fee post from chain effects.
const PostedFromChainEffects = "posted_from_chain_effects"

// A Solana payout whose CreateIdempotent found the token account already open paid no rent: its hold is released.
const RentNotCharged = "rent_not_charged"

// Its address held lamports an outsider sent, so CreateIdempotent charged only the rest: the consumed hold names it.
const RentPartlyCharged = "rent_partially_charged"

// The rent a landed payout posts: what its transaction charged (zero releases the hold), with the code its consumed
// hold carries where that is less than held; past the hold, beside the incident naming the overrun.
func ChargedRent(
	tx *gorm.DB, withdrawalID, transactionID, assetID uuid.UUID, held string,
) (ledger.ExactAmount, *string, error) {
	var text string
	if err := tx.Raw(`SELECT public.withdrawal_rent_charged(?, ?)::text`,
		withdrawalID, transactionID).Row().Scan(&text); err != nil {
		return ledger.ExactAmount{}, nil, fmt.Errorf("read the rent the payout's transaction paid: %w", err)
	}
	charged, err := ledger.ParseExactAmount(text)
	if err != nil || charged.Coefficient().Sign() < 0 {
		return ledger.ExactAmount{}, nil, fmt.Errorf("the payout's transaction charged its signer rent of %q", text)
	}
	hold, err := ledger.ParseExactAmount(held)
	if err != nil {
		return ledger.ExactAmount{}, nil, fmt.Errorf("invalid rent hold amount %q", held)
	}
	if charged.Cmp(hold) > 0 {
		// The Rent sysvar rose after signing: the chain's charge stands, as an OP-stack fee past its hold does.
		return charged, nil, RaiseRentHoldOverrun(tx, transactionID, assetID, held, charged.String())
	}
	if !charged.IsZero() && charged.Cmp(hold) < 0 {
		code := RentPartlyCharged
		return charged, &code, nil
	}
	return charged, nil, nil
}

var ErrSettlementRefused = errors.New("settlement refused")

// Stamped on a payout whose settlement was refused, as last_error.
const SettlementRefusedCode = "settlement_refused"

// A settlement candidate ordering: never refused first, then the least recently refused.
const RefusedLast = `CASE WHEN withdrawal.last_error = '` + SettlementRefusedCode +
	`' THEN withdrawal.last_error_at END NULLS FIRST`

// ANDed into every settlement candidate: a payout refused the same way too often waits for an operator.
var NotQuarantined = quarantine.Filter("withdrawal.id", "", quarantine.Payout)

// Deferred checks run inside the savepoint, or a refusal they raise would roll back the whole transaction at COMMIT.
func Savepoint(tx *gorm.DB, body func(tx *gorm.DB) error) error {
	return tx.Transaction(func(tx *gorm.DB) error {
		if err := body(tx); err != nil {
			return err
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	})
}

// A refusal rolls back settle alone and is recorded, so the pass commits and the next one takes another payout.
func SettleOrRecordRefusal(
	tx *gorm.DB, withdrawalID uuid.UUID, settle func(tx *gorm.DB) error,
) (refused, err error) {
	settleErr := Savepoint(tx, settle)
	if settleErr == nil {
		return nil, quarantine.Clear(tx, quarantine.Payout, nil, withdrawalID)
	}
	var payout struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	}
	recorded := tx.Raw(`
		UPDATE withdrawals
		   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status IN ('broadcast', 'confirming')
		RETURNING blockchain_id
	`, SettlementRefusedCode, withdrawalID).Scan(&payout)
	if recorded.Error != nil {
		return nil, errors.Join(settleErr, fmt.Errorf("record the refused settlement: %w", recorded.Error))
	}
	if payout.BlockchainID != uuid.Nil && !quarantine.Transient(settleErr) {
		if failErr := quarantine.Fail(tx, quarantine.Item{
			Lane: quarantine.Payout, ID: withdrawalID, BlockchainID: payout.BlockchainID,
		}, quarantine.Code(SettlementRefusedCode, settleErr)); failErr != nil {
			return nil, errors.Join(settleErr, failErr)
		}
	}
	return fmt.Errorf("%w: withdrawal %s: %w", ErrSettlementRefused, withdrawalID, settleErr), nil
}

type settlementCandidate struct {
	WithdrawalID  uuid.UUID `gorm:"column:withdrawal_id"`
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	Kind          string    `gorm:"column:kind"`
	TransactionID uuid.UUID `gorm:"column:transaction_id"`
	TxHash        string    `gorm:"column:tx_hash"`
	FeeText       string    `gorm:"column:fee"`
	Succeeded     bool      `gorm:"column:succeeded"`
	// The receipt said success: a failed outcome then moved nothing, or an operator ruled it undelivered.
	ReceiptSucceeded bool `gorm:"column:receipt_succeeded"`
	Ruled            bool `gorm:"column:ruled"`
}

// Why a payout whose receipt succeeded settles failed.
func UndeliveredMessage(ruled bool) string {
	if ruled {
		return "an operator ruled that the transaction did not deliver the payout"
	}
	return "the transaction succeeded but moved none of the payout's asset"
}

// Keyed on the signed intent's hash; Bitcoin's retries share coins, so it settles on its own.
// `succeeded IS NOT NULL` asks only for a verdict; filtering on it would strand every failed inclusion.
// The outcome is the schema's: a token call that moved nothing failed, an operator's ruling decides an unclear one.
func (s *Store) SettleNext(ctx context.Context, owner, failureMessage string) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" {
		return ErrInvalidStore
	}
	var refused error
	err := s.transaction(ctx, func(tx *gorm.DB) error {
		var candidate settlementCandidate
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id,
			       withdrawal.blockchain_id, withdrawal.kind, transaction.id AS transaction_id,
			       transaction.tx_hash, transaction.fee::text AS fee,
			       public.withdrawal_transaction_outcome(withdrawal.id, transaction.id) AS succeeded,
			       transaction.succeeded AS receipt_succeeded,
			       EXISTS (SELECT 1 FROM withdrawal_settlement_rulings AS ruling
			                WHERE ruling.withdrawal_id = withdrawal.id
			                  AND ruling.chain_transaction_id = transaction.id) AS ruled
			  FROM withdrawals AS withdrawal
			  JOIN signed_transaction_intents AS intent
			    ON intent.withdrawal_id = withdrawal.id
			   AND intent.blockchain_id = withdrawal.blockchain_id
			   AND intent.protocol = ?
			  JOIN chain_transactions AS transaction
			    ON transaction.blockchain_id = withdrawal.blockchain_id
			   AND transaction.tx_hash = intent.tx_hash
			   AND transaction.state = 'confirmed'
			 WHERE withdrawal.status IN ('broadcast', 'confirming')
			   AND transaction.succeeded IS NOT NULL
			   AND transaction.fee IS NOT NULL
			   AND `+NotQuarantined+`
			   AND EXISTS (
			       SELECT 1 FROM withdrawal_reservations AS hold
			        WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'active'
			   )
			   -- An internal move already linked waits apart for its fee's posting, so it heads no queue meanwhile.
			   AND NOT (withdrawal.kind <> 'payout' AND withdrawal.chain_transaction_id IS NOT DISTINCT FROM transaction.id
			            AND transaction.fee > 0 AND NOT `+FeePosted+`)
			   -- A held payment's send that failed stays live while its window is open: a reorg the scanner follows can
			   -- still make it pay, and the shop is asked again only once it cannot.
			   AND NOT (withdrawal.payment_hold_id IS NOT NULL AND public.signed_intent_window_closed(intent) IS FALSE
			            AND public.withdrawal_transaction_outcome(withdrawal.id, transaction.id) IS NOT TRUE)
			 ORDER BY `+RefusedLast+`, intent.signing_generation DESC
			 LIMIT 1
			   FOR UPDATE OF withdrawal SKIP LOCKED
		`, s.lane.Protocol).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("claim a %s settlement: %w", s.lane.Name, result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNothingToSettle
		}

		var err error
		refused, err = SettleOrRecordRefusal(tx, candidate.WithdrawalID, func(tx *gorm.DB) error {
			now, err := DatabaseTime(tx)
			if err != nil {
				return err
			}
			if err := LinkConfirming(tx, candidate.WithdrawalID, candidate.TransactionID, candidate.TxHash, false,
				now); err != nil {
				return fmt.Errorf("link the %s withdrawal: %w", s.lane.Name, err)
			}
			// Before any wait: the role is what lets the scanner post an internal move's legs and fee.
			if err := LinkWithdrawalLedgerRole(tx, s.lane.Name, candidate.WithdrawalID,
				candidate.TransactionID, candidate.BlockchainID, now); err != nil {
				return err
			}
			if candidate.Kind != string(models.WithdrawalKindPayout) {
				released, err := ReleaseInternalMoveHolds(
					tx, candidate.WithdrawalID, candidate.TransactionID, candidate.FeeText, owner, now)
				if err != nil || !released {
					return err
				}
				return s.finishWithdrawal(tx, candidate, failureMessage, now)
			}
			if err := s.settleHolds(tx, candidate, owner, now); err != nil {
				return err
			}
			return s.finishWithdrawal(tx, candidate, failureMessage, now)
		})
		return err
	})
	if err != nil {
		return err
	}
	return refused
}

// Before posting: the posting validator reads the transaction through withdrawal.chain_transaction_id. The hash becomes
// the landed one's: validate_withdrawal_confirmation_ledger_link requires a match. ownHash links only a broadcast row
// not linked yet whose own hash landed.
func LinkConfirming(
	tx *gorm.DB, withdrawalID, transactionID uuid.UUID, txHash string, ownHash bool, now time.Time,
) error {
	linked := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'confirming', chain_transaction_id = ?, tx_hash = ?,
		       updated_at = ?
		 WHERE id = ? AND status IN ('broadcast', 'confirming')
		   AND (NOT ? OR (status = 'broadcast' AND chain_transaction_id IS NULL AND tx_hash = ?))
	`, transactionID, txHash, now, withdrawalID, ownHash, txHash)
	if linked.Error != nil {
		return linked.Error
	}
	if linked.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// For a lane whose blocks are not final: a withdrawal says confirming once a block holds what it signed, and
// broadcast again, unlinked, once a reorg takes that block. Its settlement still waits for the depth.
func (s *Store) LinkIncluded(ctx context.Context) error {
	if s == nil || s.db == nil || ctx == nil {
		return ErrInvalidStore
	}
	return s.transaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Exec(`
			WITH reorged AS (
			    SELECT withdrawal.id
			      FROM chain_runtime_identities AS runtime
			      JOIN chain_transactions AS reverted
			        ON reverted.blockchain_id = runtime.blockchain_id AND reverted.state = 'reverted'
			      JOIN withdrawals AS withdrawal
			        ON withdrawal.chain_transaction_id = reverted.id AND withdrawal.status = 'confirming'
			     WHERE runtime.namespace = ?
			       FOR UPDATE OF withdrawal SKIP LOCKED
			)
			UPDATE withdrawals AS withdrawal
			   SET status = 'broadcast', chain_transaction_id = NULL, updated_at = clock_timestamp()
			  FROM reorged
			 WHERE withdrawal.id = reorged.id`, s.lane.Namespace).Error; err != nil {
			return fmt.Errorf("return the %s withdrawals a reorg took to broadcast: %w", s.lane.Name, err)
		}
		if err := tx.Exec(`
			WITH included AS (
			    SELECT withdrawal.id, withdrawal.blockchain_id, withdrawal.kind,
			           transaction.id AS transaction_id, transaction.tx_hash
			      FROM chain_runtime_identities AS runtime
			      JOIN chain_transactions AS transaction
			        ON transaction.blockchain_id = runtime.blockchain_id
			       AND transaction.state IN ('detected', 'confirming')
			      JOIN signed_transaction_intents AS intent
			        ON intent.blockchain_id = transaction.blockchain_id AND intent.tx_hash = transaction.tx_hash
			       AND intent.protocol = ?
			      JOIN withdrawals AS withdrawal
			        ON withdrawal.id = intent.withdrawal_id AND withdrawal.blockchain_id = intent.blockchain_id
			       AND withdrawal.status = 'broadcast'
			     WHERE runtime.namespace = ?
			       FOR UPDATE OF withdrawal SKIP LOCKED
			), chosen AS (
			    SELECT DISTINCT ON (id) * FROM included ORDER BY id, transaction_id
			), linked AS (
			    UPDATE withdrawals AS withdrawal
			       SET status = 'confirming', chain_transaction_id = chosen.transaction_id, tx_hash = chosen.tx_hash,
			           updated_at = clock_timestamp()
			      FROM chosen
			     WHERE withdrawal.id = chosen.id
			    RETURNING chosen.transaction_id, chosen.blockchain_id, chosen.kind
			)
			-- The confirmation guard reads this row at COMMIT, as settlement's link writes it.
			INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
			SELECT transaction_id, blockchain_id, CASE WHEN kind = 'payout' THEN ? ELSE ? END, clock_timestamp()
			  FROM linked
			ON CONFLICT DO NOTHING`, s.lane.Protocol, s.lane.Namespace,
			models.LedgerTransactionSourceWithdrawal, models.LedgerTransactionSourceSweep).Error; err != nil {
			return fmt.Errorf("link the %s withdrawals a block holds: %w", s.lane.Name, err)
		}
		return nil
	})
}

var (
	ErrFeeOverrunUnnamed  = errors.New("a fee past its hold was paid by no wallet of ours")
	ErrRentOverrunUnnamed = errors.New("rent past its hold was paid by no wallet of ours")
)

// A charge past its hold stands as the chain took it. The schema posts it either way: only this incident at the payer
// tells an operator, so a charge it cannot name stops the settlement.
func RaiseFeeHoldOverrun(tx *gorm.DB, transactionID, assetID uuid.UUID, held, charged string) error {
	return raiseHoldOverrun(tx, "fee_hold_overrun", ErrFeeOverrunUnnamed, transactionID, assetID, held, charged)
}

func RaiseRentHoldOverrun(tx *gorm.DB, transactionID, assetID uuid.UUID, held, charged string) error {
	return raiseHoldOverrun(tx, "rent_hold_overrun", ErrRentOverrunUnnamed, transactionID, assetID, held, charged)
}

func raiseHoldOverrun(
	tx *gorm.DB, kind string, unnamedErr error, transactionID, assetID uuid.UUID, held, charged string,
) error {
	result := tx.Exec(`
		INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
		SELECT spent.blockchain_id, spent.id, payer.id, ?, ?::numeric - ?::numeric, ?
		  FROM chain_transactions AS spent
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = spent.blockchain_id
		  -- A Bitcoin transaction names no sender: its payer is the network's treasury.
		  LEFT JOIN chain_signer_bindings AS signer ON signer.blockchain_id = spent.blockchain_id
		  JOIN wallet_meta AS meta ON meta.blockchain_id = spent.blockchain_id
		  JOIN wallets AS payer
		    ON payer.meta_id = meta.id
		   AND CASE WHEN runtime.namespace IS NULL OR runtime.namespace = 'eip155'
		            THEN lower(payer.address) = lower(COALESCE(spent.sender_address, signer.main_address))
		            ELSE payer.address = COALESCE(spent.sender_address, signer.main_address) END
		 WHERE spent.id = ? AND ?::numeric > ?::numeric
		 ORDER BY payer.derivation_index, payer.id
		 LIMIT 1
		ON CONFLICT (chain_transaction_id, chain_asset_id, kind) DO NOTHING`,
		assetID, held, charged, kind, transactionID, charged, held)
	if result.Error != nil {
		return fmt.Errorf("raise the %s: %w", kind, result.Error)
	}
	if result.RowsAffected == 1 {
		return nil
	}
	var unnamed bool
	if err := tx.Raw(`
		SELECT ?::numeric > ?::numeric AND NOT EXISTS (
		    SELECT 1 FROM treasury_incidents
		     WHERE chain_transaction_id = ? AND chain_asset_id = ? AND kind = ?
		       AND amount = ?::numeric - ?::numeric)`,
		charged, held, transactionID, assetID, kind, held, charged).Row().Scan(&unnamed); err != nil {
		return fmt.Errorf("check the %s: %w", kind, err)
	}
	if unnamed {
		return unnamedErr
	}
	return nil
}

var ErrShortfallUnnamed = errors.New("a payout's shortfall has no treasury wallet to name it at")

// A token that skims in transit: the principal posts as the treasury paid it, which the schema admits only beside this
// incident naming what the destination lacks, or on an operator's ruling where no wallet of ours can name it.
func RaiseTransferShortfall(tx *gorm.DB, withdrawalID, transactionID uuid.UUID) error {
	var short, named, ruled bool
	if err := tx.Raw(`
		SELECT COALESCE(public.withdrawal_transfer_movement(?, ?) = 'short', FALSE),
		       EXISTS (SELECT 1 FROM treasury_incidents
		                WHERE chain_transaction_id = ? AND kind = 'transfer_shortfall'),
		       EXISTS (SELECT 1 FROM withdrawal_settlement_rulings
		                WHERE withdrawal_id = ? AND chain_transaction_id = ?)`,
		withdrawalID, transactionID, transactionID, withdrawalID, transactionID).Row().Scan(&short, &named, &ruled); err != nil {
		return fmt.Errorf("read the payout's movement: %w", err)
	}
	if !short || named {
		return nil
	}
	result := tx.Exec(`
		INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
		SELECT withdrawal.blockchain_id, ?, treasury.id, withdrawal.chain_asset_id,
		       public.withdrawal_transfer_shortfall(withdrawal.id, ?), 'transfer_shortfall'
		  FROM withdrawals AS withdrawal
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = withdrawal.blockchain_id
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = withdrawal.blockchain_id
		  JOIN wallet_meta AS meta ON meta.blockchain_id = withdrawal.blockchain_id
		  JOIN wallets AS treasury
		    ON treasury.meta_id = meta.id
		   AND CASE WHEN runtime.namespace IS NULL OR runtime.namespace = 'eip155'
		            THEN lower(treasury.address) = lower(signer.main_address)
		            ELSE treasury.address = signer.main_address END
		 WHERE withdrawal.id = ?
		 ORDER BY treasury.derivation_index, treasury.id
		 LIMIT 1`, transactionID, transactionID, withdrawalID)
	if result.Error != nil {
		return fmt.Errorf("raise the transfer shortfall: %w", result.Error)
	}
	if result.RowsAffected != 1 && !ruled {
		return ErrShortfallUnnamed
	}
	return nil
}

// The role follows the row's kind: a payout's transaction is a withdrawal, an internal move's a sweep. Idempotent:
// (chain_transaction_id, role) is the primary key.
func LinkWithdrawalLedgerRole(
	tx *gorm.DB, lane string, withdrawalID, transactionID, blockchainID uuid.UUID, now time.Time,
) error {
	if err := tx.Exec(`
		INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
		SELECT ?, withdrawal.blockchain_id, CASE WHEN withdrawal.kind = 'payout' THEN ? ELSE ? END, ?
		  FROM withdrawals AS withdrawal
		 WHERE withdrawal.id = ? AND withdrawal.blockchain_id = ?
		ON CONFLICT DO NOTHING`, transactionID, models.LedgerTransactionSourceWithdrawal,
		models.LedgerTransactionSourceSweep, now, withdrawalID, blockchainID).Error; err != nil {
		return fmt.Errorf("link the %s withdrawal ledger role: %w", lane, err)
	}
	return nil
}

// The scanner posted the fee of alias transaction, the debit an internal move's settlement waits for. Read by key
// alone (OFFSET 0), whatever the statistics say.
const FeePosted = `EXISTS (
	SELECT 1
	  FROM (SELECT fee_event.id FROM chain_events AS fee_event
	         WHERE fee_event.chain_transaction_id = transaction.id AND fee_event.blockchain_id = transaction.blockchain_id
	           AND fee_event.status = 'canonical' OFFSET 0) AS fee_event
	 CROSS JOIN LATERAL (SELECT fee_effect.id FROM chain_effects AS fee_effect
	         WHERE fee_effect.event_id = fee_event.id AND fee_effect.kind = 'fee' OFFSET 0) AS fee_effect
	 WHERE EXISTS (SELECT 1 FROM ledger_postings AS fee_posting WHERE fee_posting.chain_effect_id = fee_effect.id))`

type ActiveHold struct {
	ID              uuid.UUID `gorm:"column:id"`
	LedgerAccountID uuid.UUID `gorm:"column:ledger_account_id"`
	ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id"`
	Purpose         string    `gorm:"column:purpose"`
	Amount          string    `gorm:"column:amount"`
}

// The withdrawal's holds, locked for its settlement in one order, whichever lane settles it.
func LockActiveHolds(tx *gorm.DB, withdrawalID uuid.UUID) ([]ActiveHold, error) {
	var holds []ActiveHold
	err := tx.Raw(`
		SELECT id, ledger_account_id, chain_asset_id, purpose, amount::text AS amount
		  FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
		 ORDER BY purpose
		   FOR UPDATE
	`, withdrawalID).Scan(&holds).Error
	return holds, err
}

// An internal move (a sweep or a gas top-up) posts nothing: its legs and fee post from chain effects. False while a
// charged fee waits for its posting; then a fee past its hold is named and every hold released.
func ReleaseInternalMoveHolds(
	tx *gorm.DB, withdrawalID, transactionID uuid.UUID, fee, owner string, now time.Time,
) (bool, error) {
	charged, err := ledger.ParseExactAmount(fee)
	if err != nil || charged.Coefficient().Sign() < 0 {
		return false, fmt.Errorf("invalid internal move fee %q", fee)
	}
	var posted bool
	if err := tx.Raw(`SELECT `+FeePosted+` FROM chain_transactions AS transaction WHERE transaction.id = ?`,
		transactionID).Row().Scan(&posted); err != nil {
		return false, fmt.Errorf("read the internal move's fee posting: %w", err)
	}
	if !charged.IsZero() && !posted {
		return false, nil
	}
	holds, err := LockActiveHolds(tx, withdrawalID)
	if err != nil {
		return false, fmt.Errorf("lock the internal move's holds: %w", err)
	}
	if len(holds) == 0 {
		return false, ErrStateConflict
	}
	for _, hold := range holds {
		code := PostedFromChainEffects
		if hold.Purpose == "network_fee" && charged.IsZero() {
			code = FeeNotCharged
		} else if hold.Purpose == "network_fee" {
			if err := RaiseFeeHoldOverrun(tx, transactionID, hold.ChainAssetID, hold.Amount, charged.String()); err != nil {
				return false, err
			}
		}
		if err := releaseHold(tx, "internal move", hold, code, owner, now); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (s *Store) finishWithdrawal(
	tx *gorm.DB, candidate settlementCandidate, failureMessage string, now time.Time,
) error {
	if candidate.ReceiptSucceeded {
		failureMessage = UndeliveredMessage(candidate.Ruled)
	}
	if err := FinishWithdrawal(tx, candidate.WithdrawalID, candidate.TransactionID, candidate.Succeeded,
		failureMessage, now); err != nil {
		return fmt.Errorf("finish the %s withdrawal: %w", s.lane.Name, err)
	}
	return nil
}

// A failed inclusion is terminal: it consumed the sequence, window or fee, so a retry would be a new payment.
// failureMessage is read only for a failed one.
func FinishWithdrawal(
	tx *gorm.DB, withdrawalID, transactionID uuid.UUID, succeeded bool, failureMessage string, now time.Time,
) error {
	statement := `
		UPDATE withdrawals
		   SET status = 'confirmed', completed_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'confirming' AND chain_transaction_id = ?
	`
	arguments := []any{now, now, withdrawalID, transactionID}
	if !succeeded {
		statement = `
			UPDATE withdrawals
			   SET status = 'failed', failure_code = ?, failure_message = ?,
			       completed_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'confirming' AND chain_transaction_id = ?
		`
		arguments = []any{ProtocolExecutionFailed, failureMessage, now, now, withdrawalID, transactionID}
	}
	finished := tx.Exec(statement, arguments...)
	if finished.Error != nil {
		return finished.Error
	}
	if finished.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

func (s *Store) settleHolds(
	tx *gorm.DB, candidate settlementCandidate, owner string, now time.Time,
) error {
	holds, err := LockActiveHolds(tx, candidate.WithdrawalID)
	if err != nil {
		return fmt.Errorf("lock the %s withdrawal holds: %w", s.lane.Name, err)
	}
	return SettleHolds(tx, holds, Settlement{
		Lane: s.lane.Name, WithdrawalID: candidate.WithdrawalID, BlockchainID: candidate.BlockchainID,
		TransactionID: candidate.TransactionID, Delivered: candidate.Succeeded,
		Fee: candidate.FeeText, MayBeFree: true, Owner: owner, At: now,
	})
}

// A payout's landed transaction, as SettleHolds posts it.
type Settlement struct {
	Lane          string
	WithdrawalID  uuid.UUID
	BlockchainID  uuid.UUID
	TransactionID uuid.UUID
	Delivered     bool
	Fee           string
	// Set where a transaction may cost nothing (Tron, Solana, XRPL); elsewhere a zero fee is refused.
	MayBeFree bool
	// The posting's fixed id by its role; nil gives each a random one.
	PostingID func(models.LedgerPostingRole) uuid.UUID
	Owner     string
	At        time.Time
}

// Principal posts at the held amount, fee at the scanned one, rent as charged; a failed tx posts only the fee. The
// holds are the payout's locked ones, and every one of them ends here, in the order given.
func SettleHolds(tx *gorm.DB, holds []ActiveHold, payout Settlement) error {
	if len(holds) == 0 {
		return ErrStateConflict
	}
	if payout.Delivered {
		if err := RaiseTransferShortfall(tx, payout.WithdrawalID, payout.TransactionID); err != nil {
			return err
		}
	}
	for _, hold := range holds {
		amountText := hold.Amount
		role := models.LedgerPostingRolePrincipal
		releaseCode := ""
		var consumedCode *string
		switch {
		case hold.Purpose == "network_fee":
			role = models.LedgerPostingRoleNetworkFee
			amountText = payout.Fee
			if fee, err := ledger.ParseExactAmount(amountText); err == nil && fee.IsZero() && payout.MayBeFree {
				releaseCode = FeeNotCharged
			}
		case !payout.Delivered:
			releaseCode = ProtocolExecutionFailed
		case hold.Purpose == "account_rent":
			// Posted as the landed transaction charged it, never as held.
			role = models.LedgerPostingRoleRent
			charged, code, err := ChargedRent(tx, payout.WithdrawalID, payout.TransactionID, hold.ChainAssetID, hold.Amount)
			if err != nil {
				return fmt.Errorf("settle the %s payout's rent: %w", payout.Lane, err)
			}
			if charged.IsZero() {
				releaseCode = RentNotCharged
			}
			amountText, consumedCode = charged.String(), code
		}
		if releaseCode != "" {
			if err := releaseHold(tx, payout.Lane, hold, releaseCode, payout.Owner, payout.At); err != nil {
				return err
			}
			continue
		}
		amount, err := ledger.ParseExactAmount(amountText)
		if err != nil || amount.IsZero() {
			return fmt.Errorf("invalid settled %s %s amount %q", payout.Lane, hold.Purpose, amountText)
		}
		if hold.Purpose == "network_fee" {
			if err := RaiseFeeHoldOverrun(tx, payout.TransactionID, hold.ChainAssetID, hold.Amount, amountText); err != nil {
				return err
			}
		}
		postingID := uuid.New()
		if payout.PostingID != nil {
			postingID = payout.PostingID(role)
		}
		posting := models.LedgerPosting{
			ID: postingID, LedgerAccountID: hold.LedgerAccountID,
			BlockchainID: payout.BlockchainID, ChainAssetID: hold.ChainAssetID,
			Direction: models.LedgerPostingDirectionDebit, Amount: amount,
			Role: role, SourceType: models.LedgerPostingSourceWithdrawalSettlement,
			WithdrawalID: &payout.WithdrawalID, CreatedBy: payout.Owner,
			EffectiveAt: payout.At, CreatedAt: payout.At,
		}
		if err := tx.Omit(clause.Associations).Create(&posting).Error; err != nil {
			return fmt.Errorf("append the %s %s posting: %w", payout.Lane, hold.Purpose, err)
		}
		consumed := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'consumed', settlement_posting_id = ?, release_reason_code = ?,
			       terminal_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'active'
		`, postingID, consumedCode, payout.At, payout.At, hold.ID)
		if consumed.Error != nil {
			return fmt.Errorf("consume the %s %s hold: %w", payout.Lane, hold.Purpose, consumed.Error)
		}
		if consumed.RowsAffected != 1 {
			return ErrStateConflict
		}
	}
	return nil
}

func releaseHold(tx *gorm.DB, lane string, hold ActiveHold, code, owner string, now time.Time) error {
	released := tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = ?, released_by = ?,
		       terminal_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'active'
	`, code, owner, now, now, hold.ID)
	if released.Error != nil {
		return fmt.Errorf("release the %s %s hold: %w", lane, hold.Purpose, released.Error)
	}
	if released.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}
