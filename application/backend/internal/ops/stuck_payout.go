package ops

import (
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A stuck payout ends by one of two doors on its page: "This transaction paid it" (paid_by.go) and "It was not paid"
// (fail_payout.go). Both lock and read it here.

// Why either door refused.
const (
	PayoutEnded       = "payout_ended"
	PayoutInFlight    = "payout_in_flight"
	PayoutSendMayLand = "signed_send_may_land"
)

const settlementRuledAction = "withdrawal.settlement_ruled"

type stuckPayout struct {
	ID           uuid.UUID `gorm:"column:id"`
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	Kind         string    `gorm:"column:kind"`
	Status       string    `gorm:"column:status"`
	CreatedAt    time.Time `gorm:"column:created_at"`
	// A live claim or a running reconciliation holds it.
	InFlight bool `gorm:"column:in_flight"`
	Overdue  bool `gorm:"column:overdue"`
	SetAside bool `gorm:"column:set_aside"`
	// Nothing it signed can land any more.
	Dead  bool  `gorm:"column:dead"`
	Holds int64 `gorm:"column:holds"`
	// The Bitcoin coins every version it signed spends.
	Reservation *uuid.UUID `gorm:"column:reservation_id"`
	// The EVM nonce it holds.
	Nonce *payoutNonce `gorm:"-"`
	// Its own transaction landed and settlement could not read whether it paid.
	Unclear *unclearLanding `gorm:"-"`
}

type payoutNonce struct {
	ID     uuid.UUID `gorm:"column:id"`
	Status string    `gorm:"column:status"`
	Nonce  string    `gorm:"column:nonce"`
}

type unclearLanding struct {
	TransactionID uuid.UUID `gorm:"column:transaction_id"`
	TxHash        string    `gorm:"column:tx_hash"`
	Movement      string    `gorm:"column:movement"`
	Ruled         bool      `gorm:"column:ruled"`
}

// Locks a payout's cases, the payout and its nonce, the order its lanes lock them in, then reads it.
func lockStuckPayout(tx *gorm.DB, withdrawalID uuid.UUID) (stuckPayout, error) {
	if err := tx.Exec(`SELECT 1 FROM outbound_reconciliation_cases WHERE withdrawal_id = ? ORDER BY id FOR UPDATE`,
		withdrawalID).Error; err != nil {
		return stuckPayout{}, fmt.Errorf("lock the payout's reconciliation cases: %w", err)
	}
	// A claim takes the row with SKIP LOCKED, so it passes it by, or this waits for its commit.
	locked := tx.Exec(`SELECT 1 FROM withdrawals WHERE id = ? FOR UPDATE`, withdrawalID)
	if locked.Error != nil {
		return stuckPayout{}, fmt.Errorf("lock the payout: %w", locked.Error)
	}
	if locked.RowsAffected != 1 {
		return stuckPayout{}, fmt.Errorf("%w: payout %s", ErrConsoleDoorNotFound, withdrawalID)
	}
	var nonces []payoutNonce
	if err := tx.Raw(`
		SELECT id, status, nonce::text AS nonce FROM evm_nonce_allocations
		 WHERE withdrawal_id = ? AND status NOT IN ('confirmed', 'replaced') FOR UPDATE`, withdrawalID).
		Scan(&nonces).Error; err != nil {
		return stuckPayout{}, fmt.Errorf("lock the payout's nonce: %w", err)
	}
	if len(nonces) > 1 {
		return stuckPayout{}, fmt.Errorf("payout %s holds %d nonces", withdrawalID, len(nonces))
	}
	// Read by a statement of its own, which sees what the locks waited for.
	var payout stuckPayout
	if err := tx.Raw(`
		SELECT withdrawal.id, withdrawal.blockchain_id, withdrawal.kind, withdrawal.status, withdrawal.created_at,
		       -- a send that went to reconciliation ended its claim, whose lease stays
		       COALESCE(withdrawal.lease_expires_at > clock_timestamp(), FALSE) AND NOT EXISTS (
		           SELECT 1 FROM evm_nonce_allocations AS unanswered
		            WHERE unanswered.withdrawal_id = withdrawal.id AND unanswered.status = 'reconciliation_required')
		       OR EXISTS (
		           SELECT 1 FROM outbound_reconciliation_cases AS running
		            WHERE running.withdrawal_id = withdrawal.id AND running.status = 'running') AS in_flight,
		       withdrawal.created_at <= clock_timestamp() - make_interval(secs => ?) AS overdue,
		       (EXISTS (SELECT 1 FROM lane_item_quarantine AS waiting
		                 WHERE waiting.lane = ? AND waiting.item_id = withdrawal.id
		                   AND waiting.quarantined_at IS NOT NULL)
		        OR EXISTS (SELECT 1 FROM outbound_reconciliation_cases AS open_case
		                    WHERE open_case.withdrawal_id = withdrawal.id
		                      AND open_case.status IN ('pending', 'retry', 'operator_attention'))
		        -- an outflow already paid it: no lane claims it again
		        OR NOT `+sqlfrag.NoRepeatHold("withdrawal")+`) AS set_aside,
		       public.payout_can_land_no_more(withdrawal.id) AS dead,
		       (SELECT count(*) FROM withdrawal_reservations AS hold
		         WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'active') AS holds,
		       (SELECT version.reservation_id FROM bitcoin_transaction_intents AS version
		         WHERE version.withdrawal_id = withdrawal.id LIMIT 1) AS reservation_id
		  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?`,
		PayoutOverdueAfter.Seconds(), quarantine.Payout, withdrawalID).Scan(&payout).Error; err != nil {
		return stuckPayout{}, fmt.Errorf("read the payout: %w", err)
	}
	if len(nonces) == 1 {
		payout.Nonce = &nonces[0]
		// Only a nonce whose send reached a node is given up; its lane brings any other there first.
		payout.Dead = payout.Dead && (nonces[0].Status == "broadcast" || nonces[0].Status == "reconciliation_required")
	}
	var unclear []unclearLanding
	if err := tx.Raw(`
		SELECT landed.id AS transaction_id, landed.tx_hash,
		       public.withdrawal_transfer_movement(withdrawal.id, landed.id) AS movement,
		       EXISTS (SELECT 1 FROM withdrawal_settlement_rulings AS ruling
		                WHERE ruling.withdrawal_id = withdrawal.id AND ruling.chain_transaction_id = landed.id) AS ruled
		  FROM withdrawals AS withdrawal
		  JOIN signed_transaction_intents AS signed ON signed.withdrawal_id = withdrawal.id
		  JOIN chain_transactions AS landed
		    ON landed.blockchain_id = signed.blockchain_id AND landed.tx_hash = signed.tx_hash
		 WHERE withdrawal.id = ? AND withdrawal.status IN ('broadcast', 'confirming') AND withdrawal.last_error = ?
		   AND landed.state = 'confirmed'
		   AND public.withdrawal_transfer_movement(withdrawal.id, landed.id) IN ('short', 'unclear')`,
		withdrawalID, outbound.SettlementRefusedCode).Scan(&unclear).Error; err != nil {
		return stuckPayout{}, fmt.Errorf("read the payout's landed transaction: %w", err)
	}
	if len(unclear) == 1 {
		payout.Unclear = &unclear[0]
		payout.InFlight = payout.InFlight || unclear[0].Ruled
	}
	return payout, nil
}

func (payout stuckPayout) refuseInFlight() error {
	if !payout.InFlight {
		return nil
	}
	return &DoorRefusal{Code: PayoutInFlight, Message: "Fiatless is working on this payout right now. Try again in a minute."}
}

func refuseMayLand() error {
	return &DoorRefusal{Code: PayoutSendMayLand, Message: "It may still land: this payout signed a transaction that the " +
		"network can still include. Wait. If it lands, the payout ends by itself; once it can land no more, try again."}
}

// Rules what the payout's own landed transaction did, where its effects leave the transfer short or unclear: delivered
// or failed. Its lane then settles it as ruled; the schema refuses a ruling on anything the chain decides itself.
func ruleSettlement(tx *gorm.DB, door ConsoleDoor, person string, payout stuckPayout, outcome string) (DoorAnswer, error) {
	answer, err := recordDoorAudit(tx, door, person, auditEntry{
		Action: settlementRuledAction, TargetType: "withdrawal", TargetID: payout.ID.String(),
		After: map[string]any{"outcome": outcome},
		Metadata: map[string]any{
			"blockchain_id":        payout.BlockchainID.String(),
			"chain_transaction_id": payout.Unclear.TransactionID.String(), "tx_hash": payout.Unclear.TxHash,
			"movement": payout.Unclear.Movement,
		},
	})
	if err != nil {
		return DoorAnswer{}, err
	}
	if err := tx.Exec(`
		INSERT INTO withdrawal_settlement_rulings (
			withdrawal_id, blockchain_id, chain_transaction_id, outcome, audit_event_id
		) VALUES (?, ?, ?, ?, ?)`, payout.ID, payout.BlockchainID, payout.Unclear.TransactionID, outcome,
		answer.AuditEventID).Error; err != nil {
		return DoorAnswer{}, fmt.Errorf("record the ruling: %w", err)
	}
	// The ruling is what the set-aside settlement waited for.
	return answer, quarantine.End(tx, quarantine.Payout, payout.ID)
}

// Before the payout moves: the nonce's guard checks its proof, and the holds' guard checks the nonce.
func (payout stuckPayout) giveUpNonce(tx *gorm.DB, now time.Time) error {
	if payout.Nonce == nil {
		return nil
	}
	if err := tx.Exec(`UPDATE evm_nonce_allocations SET status = 'replaced', updated_at = ? WHERE id = ?`,
		now, payout.Nonce.ID).Error; err != nil {
		return fmt.Errorf("mark the payout's nonce taken: %w", err)
	}
	return nil
}

// Gives back what the ended payout held, the ledger's money and the coins no transaction spent, and ends its cases and
// set-aside items.
func (payout stuckPayout) letGo(tx *gorm.DB, code, person string, auditID uuid.UUID, now time.Time) (int64, error) {
	released, err := outbound.ReleaseHolds(tx, payout.ID, person, code)
	if err != nil {
		return 0, fmt.Errorf("release the payout's holds: %w", err)
	}
	if released != payout.Holds {
		return 0, fmt.Errorf("the payout changed while its holds went back: %d of %d", released, payout.Holds)
	}
	if payout.Reservation != nil {
		if _, err := bitcoinutxo.ReleaseTx(tx, *payout.Reservation, person, code); err != nil {
			return 0, fmt.Errorf("release the payout's coins: %w", err)
		}
	}
	var cases []uuid.UUID
	if err := tx.Raw(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'cancelled', next_attempt_at = NULL, resolution_code = ?, resolution_actor_id = ?,
		       resolution_audit_event_id = ?, resolved_at = ?, updated_at = ?
		 WHERE withdrawal_id = ? AND status IN ('pending', 'retry', 'operator_attention')
		RETURNING id`, code, person, auditID, now, now, payout.ID).Scan(&cases).Error; err != nil {
		return 0, fmt.Errorf("cancel the payout's cases: %w", err)
	}
	if err := quarantine.End(tx, quarantine.Reconciliation, cases...); err != nil {
		return 0, err
	}
	return released, quarantine.End(tx, quarantine.Payout, payout.ID)
}
