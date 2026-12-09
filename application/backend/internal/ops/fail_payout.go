package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// The failure code the merchant sees, and the reason every hold the door releases carries.
	OperatorFailedCode    = "failed_by_operator"
	operatorFailedMessage = "An operator failed this payout because it could not be paid; nothing was sent, and its " +
		"amount and fee are available again."
	failPayoutConsoleAction = "admin_console.withdrawals.fail"
	failPayoutAuditAction   = "withdrawal.failed_by_operator"
)

// Counted from the request, not the last requeue: a payout requeued by every claim would otherwise never be overdue.
const PayoutOverdueAfter = time.Hour

// Why the door refused.
const (
	FailPayoutNotQueued         = "payout_not_queued"
	FailPayoutInItsLane         = "payout_still_in_its_lane"
	FailPayoutSendMayLand       = "signed_send_may_land"
	FailPayoutPaidAfterThePoint = "transfer_pays_this_payout"
	FailPayoutRecoveryUnsettled = "recovery_not_settled"
)

type FailPayoutRefusal struct {
	Code    string
	Message string
}

func (r *FailPayoutRefusal) Error() string { return r.Code + ": " + r.Message }

var (
	ErrInvalidFailPayout  = errors.New("invalid fail payout request")
	ErrFailPayoutNotFound = errors.New("no such withdrawal")
)

type FailPayoutRequest struct {
	WithdrawalID uuid.UUID
	Reason       string
	// Who is accountable. From the console, the API key that called; the audit row then names the person.
	Operator string
	// The console's: the audit row it wrote before calling. The CLI has none.
	ConsoleAuditEventID uuid.UUID
}

// The CLI prints every field; the door sends what is not the payout's own (getPayout reads its status and time).
type FailedPayout struct {
	WithdrawalID        uuid.UUID `json:"payout_id"`
	NetworkID           uuid.UUID `json:"network_id"`
	Status              string    `json:"-"`
	FailureCode         string    `json:"-"`
	SetAside            bool      `json:"set_aside"`
	QueuedSince         time.Time `json:"-"`
	ReleasedHolds       int64     `json:"released_holds"`
	AuditEventID        uuid.UUID `json:"audit_event_id"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
	FailedBy            string    `json:"by"`
	FailedAt            time.Time `json:"at"`
}

// What a payout's signed send can still do: each family's absence proof, as the requeue arm of the lifecycle trigger
// reads them. Bitcoin and EVM have none here: their bytes stay with the payout's own case.
const signedSendMayLand = `EXISTS (
	SELECT 1 FROM signed_transaction_intents AS intent
	 WHERE intent.withdrawal_id = withdrawal.id
	   AND NOT CASE intent.protocol
	       WHEN 'xrpl' THEN xrpl_signed_send_is_provably_absent(withdrawal.id, withdrawal.blockchain_id)
	       WHEN 'solana' THEN solana_signed_send_is_provably_absent(withdrawal.id, withdrawal.blockchain_id)
	       WHEN 'tron' THEN tron_signed_send_is_provably_absent(withdrawal.id, withdrawal.blockchain_id)
	       ELSE FALSE END)`

// Fails a queued payout that can never be paid: one its lane set aside, or one requested over PayoutOverdueAfter ago.
// Its holds go back to the ledger and payout.failed is sent. Refused while anything it signed can still land, and
// during a recovery until it shows the old database did not pay it.
func FailPayout(ctx context.Context, db *gorm.DB, request FailPayoutRequest) (FailedPayout, error) {
	reason, operator := strings.TrimSpace(request.Reason), strings.TrimSpace(request.Operator)
	if db == nil || request.WithdrawalID == uuid.Nil || operator == "" {
		return FailedPayout{}, fmt.Errorf("%w: a withdrawal and an operator are required", ErrInvalidFailPayout)
	}
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return FailedPayout{}, fmt.Errorf("%w: %s", ErrInvalidFailPayout, refusal)
	}
	var failed FailedPayout
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Before the payout's row, as the match door: a recovery begun or accepted beside this one waits, or it waits.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock_shared(` + recoveryLock + `)`).Error; err != nil {
			return fmt.Errorf("serialize with the recovery: %w", err)
		}
		person := operator
		if request.ConsoleAuditEventID != uuid.Nil {
			var err error
			if person, err = failPayoutConsoleActor(tx, request.WithdrawalID, request.ConsoleAuditEventID,
				reason); err != nil {
				return err
			}
		}
		var payout struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			Status       string    `gorm:"column:status"`
			CreatedAt    time.Time `gorm:"column:created_at"`
			SetAside     bool      `gorm:"column:set_aside"`
			Overdue      bool      `gorm:"column:overdue"`
			MayLand      bool      `gorm:"column:may_land"`
		}
		// Locked first: a claim takes the row with SKIP LOCKED, so it passes it by, or this waits for its commit.
		found := tx.Raw(`
			SELECT withdrawal.blockchain_id, withdrawal.status, withdrawal.created_at,
			       (EXISTS (SELECT 1 FROM lane_item_quarantine AS waiting
			                 WHERE waiting.lane = ? AND waiting.item_id = withdrawal.id
			                   AND waiting.quarantined_at IS NOT NULL)
			        -- an outflow already paid it: no lane claims it again
			        OR NOT `+sqlfrag.NoRepeatHold("withdrawal")+`) AS set_aside,
			       withdrawal.created_at <= clock_timestamp() - make_interval(secs => ?) AS overdue,
			       `+signedSendMayLand+` AS may_land
			  FROM withdrawals AS withdrawal
			 WHERE withdrawal.id = ?
			   FOR UPDATE OF withdrawal`, quarantine.Payout, PayoutOverdueAfter.Seconds(), request.WithdrawalID).
			Scan(&payout)
		if found.Error != nil {
			return fmt.Errorf("lock the payout: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return ErrFailPayoutNotFound
		}
		switch {
		case payout.Status != "queued":
			return &FailPayoutRefusal{Code: FailPayoutNotQueued, Message: fmt.Sprintf(
				"the payout is %s; this door fails only a payout waiting in the queue", payout.Status)}
		case !payout.SetAside && !payout.Overdue:
			return &FailPayoutRefusal{Code: FailPayoutInItsLane, Message: fmt.Sprintf(
				"its lane has not set the payout aside and it was requested less than %s ago; it may still be paid",
				PayoutOverdueAfter)}
		case payout.MayLand:
			return &FailPayoutRefusal{Code: FailPayoutSendMayLand, Message: "a transaction this payout signed may " +
				"still land; a Tron, Solana or XRPL send is proven absent once its expiry passes on the chain, and " +
				"a Bitcoin or EVM send stays with its own case"}
		}
		if refusal, err := failPayoutDuringRecovery(tx, request.WithdrawalID, payout.BlockchainID); err != nil {
			return err
		} else if refusal != nil {
			return refusal
		}
		metadata := map[string]any{
			"reason": reason, "blockchain_id": payout.BlockchainID.String(), "queued_since": payout.CreatedAt.UTC(),
		}
		if request.ConsoleAuditEventID != uuid.Nil {
			metadata["console_audit_event_id"], metadata["api_key"] = request.ConsoleAuditEventID.String(), operator
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator:   person,
			Action:     failPayoutAuditAction,
			TargetType: "withdrawal",
			TargetID:   request.WithdrawalID.String(),
			Before:     map[string]any{"status": payout.Status, "set_aside": payout.SetAside},
			After:      map[string]any{"status": "failed", "failure_code": OperatorFailedCode},
			Metadata:   metadata,
		})
		if err != nil {
			return err
		}
		released := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'released', release_reason_code = ?, released_by = ?,
			       terminal_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND status = 'active'`, OperatorFailedCode, person, request.WithdrawalID)
		if released.Error != nil {
			return fmt.Errorf("release the payout's holds: %w", released.Error)
		}
		var failedAt time.Time
		closed := tx.Raw(`
			UPDATE withdrawals
			   SET status = 'failed', failure_code = ?, failure_message = ?,
			       next_attempt_at = NULL, completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'queued'
			RETURNING completed_at`, OperatorFailedCode, operatorFailedMessage, request.WithdrawalID).Scan(&failedAt)
		if closed.Error != nil {
			return fmt.Errorf("fail the payout: %w", closed.Error)
		}
		if closed.RowsAffected != 1 {
			return fmt.Errorf("the payout changed while it was failed: %d rows", closed.RowsAffected)
		}
		if err := quarantine.End(tx, quarantine.Payout, request.WithdrawalID); err != nil {
			return err
		}
		failed = FailedPayout{
			WithdrawalID: request.WithdrawalID, NetworkID: payout.BlockchainID, Status: "failed",
			FailureCode: OperatorFailedCode, SetAside: payout.SetAside, QueuedSince: payout.CreatedAt.UTC(),
			ReleasedHolds: released.RowsAffected, AuditEventID: auditID,
			ConsoleAuditEventID: request.ConsoleAuditEventID, FailedBy: person, FailedAt: failedAt,
		}
		return nil
	})
	if err != nil {
		return FailedPayout{}, err
	}
	return failed, nil
}

// The console writes this row as fiatless_admin right before it calls: it must record this very decision.
func failPayoutConsoleActor(tx *gorm.DB, withdrawalID, eventID uuid.UUID, reason string) (string, error) {
	var audit struct {
		ActorType, ActorID, Action, TargetID string
		Reason                               sql.NullString
		Fresh                                bool
	}
	err := tx.Raw(`
		SELECT audit.actor_type, audit.actor_id, audit.action, audit.target_id, audit.after_state ->> 'reason',
		       audit.occurred_at BETWEEN clock_timestamp() - interval '5 minutes' AND clock_timestamp()
		  FROM audit_events AS audit WHERE audit.id = ?`, eventID).
		Row().Scan(&audit.ActorType, &audit.ActorID, &audit.Action, &audit.TargetID, &audit.Reason, &audit.Fresh)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: console audit event %s does not exist", ErrInvalidFailPayout, eventID)
	}
	if err != nil {
		return "", fmt.Errorf("read the console audit event: %w", err)
	}
	if audit.ActorType != "admin_user" || audit.Action != failPayoutConsoleAction {
		return "", fmt.Errorf("%w: audit event %s is not a console operator's decision to fail a payout",
			ErrInvalidFailPayout, eventID)
	}
	// Once the payout fails it is terminal, so an event naming it can succeed only once.
	if !strings.EqualFold(audit.TargetID, withdrawalID.String()) || audit.Reason.String != reason {
		return "", fmt.Errorf("%w: console audit event %s records another decision", ErrInvalidFailPayout, eventID)
	}
	if !audit.Fresh {
		return "", fmt.Errorf("%w: console audit event %s is not from the last few minutes", ErrInvalidFailPayout,
			eventID)
	}
	return audit.ActorID, nil
}
