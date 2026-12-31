package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

const (
	// The failure code the merchant sees on a payout an operator rejected while it waited for approval.
	RejectedByOperatorCode    = "rejected_by_operator"
	rejectedByOperatorMessage = "An operator rejected this payout while it waited for approval."

	// Why the approval doors refused.
	PayoutNotAwaitingApproval  = "payout_not_awaiting_approval"
	PayoutApprovalWhileRecover = "recovery_open"

	approvePayoutConsoleAction  = "admin_console.withdrawals.approve"
	rejectPayoutConsoleAction   = "admin_console.withdrawals.reject"
	payoutApprovalConsoleAction = "admin_console.payout_approval.configure"
	approvePayoutAuditAction    = "withdrawal.approved"
	rejectPayoutAuditAction     = "withdrawal.rejected"
	payoutApprovalAuditAction   = "payout_approval.configured"
)

var (
	ErrInvalidPayoutApproval  = errors.New("invalid payout approval request")
	ErrPayoutApprovalNotFound = errors.New("no such payout")
)

type PayoutDecisionRequest struct {
	WithdrawalID uuid.UUID
	Approve      bool
	// Rejecting: the transfers that look like this payout and that the person says paid something else.
	NotPaidBy []string
	Reason    string
	// The API key that called; the console's audit row names the person.
	Operator            string
	ConsoleAuditEventID uuid.UUID
}

// The door's answer; getPayout reads the payout itself.
type PayoutDecision struct {
	WithdrawalID        uuid.UUID `json:"payout_id"`
	Status              string    `json:"status"`
	AuditEventID        uuid.UUID `json:"audit_event_id"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
	By                  string    `json:"by"`
	At                  time.Time `json:"at"`
}

// Approving queues a payout that waits for approval, and the person stays on it as approved_by; rejecting fails it with
// rejected_by_operator. Nothing it signed can land, and it holds nothing. Refused while a recovery is open: the restored
// database may not show an approval the lost one made.
func DecidePayout(ctx context.Context, db *gorm.DB, request PayoutDecisionRequest) (PayoutDecision, error) {
	reason, operator := strings.TrimSpace(request.Reason), strings.TrimSpace(request.Operator)
	if db == nil || request.WithdrawalID == uuid.Nil || operator == "" || request.ConsoleAuditEventID == uuid.Nil {
		return PayoutDecision{}, fmt.Errorf("%w: a payout, an operator and a console audit event are required",
			ErrInvalidPayoutApproval)
	}
	if refusal := auditTextRefusal(operator, reason); refusal != "" {
		return PayoutDecision{}, fmt.Errorf("%w: %s", ErrInvalidPayoutApproval, refusal)
	}
	consoleAction, auditAction, status := rejectPayoutConsoleAction, rejectPayoutAuditAction, "failed"
	if request.Approve {
		consoleAction, auditAction, status = approvePayoutConsoleAction, approvePayoutAuditAction, "queued"
	}
	decision := PayoutDecision{
		WithdrawalID: request.WithdrawalID, Status: status, ConsoleAuditEventID: request.ConsoleAuditEventID,
	}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// As the fail door: a recovery begun beside this one waits for it, or it waits.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock_shared(` + recoveryLock + `)`).Error; err != nil {
			return fmt.Errorf("serialize with the recovery: %w", err)
		}
		// A payout decided once waits for no approval, which refuses a repeat by its own code.
		decided := map[string]any{"reason": reason}
		if !request.Approve {
			decided["not_paid_by"] = append([]string{}, request.NotPaidBy...)
		}
		person, err := consoleDoorActor(tx, ErrInvalidPayoutApproval, "this console decision", request.ConsoleAuditEventID,
			consoleAction, request.WithdrawalID.String(), decided, "")
		if err != nil {
			return err
		}
		var payout struct {
			Status     string  `gorm:"column:status"`
			Reason     *string `gorm:"column:approval_reason"`
			Recovering bool    `gorm:"column:recovering"`
		}
		found := tx.Raw(`
			SELECT payout.status, payout.approval_reason, public.recovery_hold_open() AS recovering
			  FROM withdrawals AS payout
			 WHERE payout.id = ? AND payout.kind = 'payout'
			   FOR UPDATE OF payout`, request.WithdrawalID).Scan(&payout)
		if found.Error != nil {
			return fmt.Errorf("lock the payout: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return ErrPayoutApprovalNotFound
		}
		switch {
		case payout.Status != string(models.WithdrawalStatusNeedsApproval):
			return &DoorRefusal{Code: PayoutNotAwaitingApproval, Message: fmt.Sprintf(
				"the payout is %s; only a payout waiting for approval is approved or rejected", payout.Status)}
		case payout.Recovering:
			return &DoorRefusal{Code: PayoutApprovalWhileRecover, Message: "a restored database's recovery " +
				"is open; approve or reject the payout once an operator accepts it"}
		}
		metadata := map[string]any{
			"reason": reason, "console_audit_event_id": request.ConsoleAuditEventID.String(), "api_key": operator,
		}
		if !request.Approve {
			if err := refusePaid(tx, request.WithdrawalID, request.NotPaidBy); err != nil {
				return err
			}
			// A restored payout may have signed: it is rejected only once that can land no more.
			var dead bool
			if err := tx.Raw(`SELECT public.payout_can_land_no_more(?)`, request.WithdrawalID).Scan(&dead).Error; err != nil {
				return fmt.Errorf("read whether the payout can still land: %w", err)
			}
			if !dead {
				return refuseMayLand()
			}
			metadata["not_paid_by"] = decided["not_paid_by"]
		}
		if decision.AuditEventID, err = recordAuditTx(tx, auditEntry{
			Operator: person, Action: auditAction, TargetType: "withdrawal", TargetID: request.WithdrawalID.String(),
			Before:   map[string]any{"status": payout.Status, "approval_reason": payout.Reason},
			After:    map[string]any{"status": status},
			Metadata: metadata,
		}); err != nil {
			return err
		}
		// One database time for the whole row: an approval is never stamped before the queue it opens.
		updated := tx.Raw(`
			WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
			UPDATE withdrawals AS payout
			   SET status = 'queued', approved_by = ?, approved_at = db_time.now, next_attempt_at = db_time.now,
			       updated_at = db_time.now
			  FROM db_time
			 WHERE payout.id = ? AND payout.status = 'needs_approval'
			RETURNING payout.updated_at`, person, request.WithdrawalID)
		if !request.Approve {
			updated = tx.Raw(`
				WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
				UPDATE withdrawals AS payout
				   SET status = 'failed', failure_code = ?, failure_message = ?,
				       completed_at = db_time.now, updated_at = db_time.now
				  FROM db_time
				 WHERE payout.id = ? AND payout.status = 'needs_approval'
				RETURNING payout.updated_at`, RejectedByOperatorCode, rejectedByOperatorMessage, request.WithdrawalID)
		}
		if err := updated.Scan(&decision.At).Error; err != nil {
			return fmt.Errorf("decide the payout: %w", err)
		}
		if updated.RowsAffected != 1 {
			return fmt.Errorf("the payout changed while it was decided: %d rows", updated.RowsAffected)
		}
		decision.By, decision.At = person, decision.At.UTC()
		return nil
	})
	if err != nil {
		return PayoutDecision{}, err
	}
	return decision, nil
}

// The install's approval mode and limits as the console asks for them; the limits are USD decimal text.
type PayoutApprovalSettingsRequest struct {
	Mode               string
	Destination24hUSD  string
	InstallHourUSD     string
	InstallDayUSD      string
	InstallHourPayouts int64
	InstallDayPayouts  int64
	// The budget of the payouts to addresses new to the install, and the days a paid address takes to be known.
	NewDestinations24hUSD string
	KnownAfterDays        int64
	Reason                string
	Operator              string
	// The console's audit row records the person and every value; the backend refuses any other.
	ConsoleAuditEventID uuid.UUID
}

func ReadPayoutApprovalSettings(ctx context.Context, db *gorm.DB) (models.PayoutApprovalSettings, error) {
	var settings models.PayoutApprovalSettings
	if err := db.WithContext(ctx).Take(&settings).Error; err != nil {
		return models.PayoutApprovalSettings{}, fmt.Errorf("read the payout approval settings: %w", err)
	}
	return settings, nil
}

// Sets the mode and the limits at once; the next payout's create reads them. Audited with the person.
func SetPayoutApprovalSettings(
	ctx context.Context, db *gorm.DB, request PayoutApprovalSettingsRequest,
) (models.PayoutApprovalSettings, error) {
	reason, operator := strings.TrimSpace(request.Reason), strings.TrimSpace(request.Operator)
	if db == nil || operator == "" || request.ConsoleAuditEventID == uuid.Nil {
		return models.PayoutApprovalSettings{}, fmt.Errorf("%w: an operator and a console audit event are required",
			ErrInvalidPayoutApproval)
	}
	if refusal := auditTextRefusal(operator, reason); refusal != "" {
		return models.PayoutApprovalSettings{}, fmt.Errorf("%w: %s", ErrInvalidPayoutApproval, refusal)
	}
	wanted := models.PayoutApprovalSettings{
		Mode:               models.PayoutApprovalMode(request.Mode),
		InstallHourPayouts: request.InstallHourPayouts,
		InstallDayPayouts:  request.InstallDayPayouts,
		KnownAfterDays:     request.KnownAfterDays,
	}
	if !wanted.Mode.Valid() {
		return models.PayoutApprovalSettings{}, fmt.Errorf("%w: mode is off, auto or manual", ErrInvalidPayoutApproval)
	}
	for _, limit := range []struct {
		field string
		text  string
		into  *decimal.Decimal
	}{
		{"destination_24h_usd", request.Destination24hUSD, &wanted.Destination24hUSD},
		{"install_hour_usd", request.InstallHourUSD, &wanted.InstallHourUSD},
		{"install_day_usd", request.InstallDayUSD, &wanted.InstallDayUSD},
		{"new_destinations_24h_usd", request.NewDestinations24hUSD, &wanted.NewDestinations24hUSD},
	} {
		value, err := decimal.NewFromString(limit.text)
		if err != nil || !value.IsPositive() || value.Exponent() < -2 || !value.LessThan(decimal.New(1, 15)) {
			return models.PayoutApprovalSettings{}, fmt.Errorf("%w: %s is a USD amount above 0 and below 10^15, "+
				"in cents at most", ErrInvalidPayoutApproval, limit.field)
		}
		*limit.into = value
	}
	for field, count := range map[string]int64{
		"install_hour_payouts": request.InstallHourPayouts, "install_day_payouts": request.InstallDayPayouts,
	} {
		if count < 1 || count > 1_000_000_000 {
			return models.PayoutApprovalSettings{}, fmt.Errorf("%w: %s is a count from 1 to 1,000,000,000",
				ErrInvalidPayoutApproval, field)
		}
	}
	if request.KnownAfterDays < 1 || request.KnownAfterDays > 365 {
		return models.PayoutApprovalSettings{}, fmt.Errorf("%w: known_after_days is a count of days from 1 to 365",
			ErrInvalidPayoutApproval)
	}
	var saved models.PayoutApprovalSettings
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		person, err := consoleDoorActor(tx, ErrInvalidPayoutApproval, "this console decision", request.ConsoleAuditEventID,
			payoutApprovalConsoleAction, "install", map[string]any{
				"mode": request.Mode, "destination_24h_usd": request.Destination24hUSD,
				"install_hour_usd": request.InstallHourUSD, "install_day_usd": request.InstallDayUSD,
				"install_hour_payouts": request.InstallHourPayouts, "install_day_payouts": request.InstallDayPayouts,
				"new_destinations_24h_usd": request.NewDestinations24hUSD, "known_after_days": request.KnownAfterDays,
				"reason": reason,
			}, payoutApprovalAuditAction)
		if err != nil {
			return err
		}
		var before models.PayoutApprovalSettings
		if err := tx.Raw(`SELECT * FROM payout_approval_settings FOR UPDATE`).Scan(&before).Error; err != nil {
			return fmt.Errorf("lock the payout approval settings: %w", err)
		}
		if _, err := recordAuditTx(tx, auditEntry{
			Operator: person, Action: payoutApprovalAuditAction, TargetType: "payout_approval", TargetID: "install",
			Before: settingsAudit(before), After: settingsAudit(wanted),
			Metadata: map[string]any{
				"reason": reason, "console_audit_event_id": request.ConsoleAuditEventID.String(), "api_key": operator,
			},
		}); err != nil {
			return err
		}
		updated := tx.Raw(`
			UPDATE payout_approval_settings
			   SET mode = ?, destination_24h_usd = ?, install_hour_usd = ?, install_day_usd = ?,
			       install_hour_payouts = ?, install_day_payouts = ?, new_destinations_24h_usd = ?,
			       known_after_days = ?, changed_by = ?, changed_at = clock_timestamp()
			RETURNING *`, wanted.Mode, wanted.Destination24hUSD, wanted.InstallHourUSD, wanted.InstallDayUSD,
			wanted.InstallHourPayouts, wanted.InstallDayPayouts, wanted.NewDestinations24hUSD, wanted.KnownAfterDays,
			person).Scan(&saved)
		if updated.Error != nil {
			return fmt.Errorf("set the payout approval settings: %w", updated.Error)
		}
		if updated.RowsAffected != 1 {
			return fmt.Errorf("the payout approval settings row is missing: %d rows", updated.RowsAffected)
		}
		return nil
	})
	if err != nil {
		return models.PayoutApprovalSettings{}, err
	}
	return saved, nil
}

func settingsAudit(settings models.PayoutApprovalSettings) map[string]any {
	return map[string]any{
		"mode": settings.Mode, "destination_24h_usd": settings.Destination24hUSD.String(),
		"install_hour_usd": settings.InstallHourUSD.String(), "install_day_usd": settings.InstallDayUSD.String(),
		"install_hour_payouts": settings.InstallHourPayouts, "install_day_payouts": settings.InstallDayPayouts,
		"new_destinations_24h_usd": settings.NewDestinations24hUSD.String(), "known_after_days": settings.KnownAfterDays,
	}
}
