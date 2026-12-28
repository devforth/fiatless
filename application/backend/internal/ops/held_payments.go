package ops

import (
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	releaseHeldPaymentConsoleAction = "admin_console.held_payments.release"
	sendHeldPaymentConsoleAction    = "admin_console.held_payments.send"
	// The shop's own answers are recorded under the same two.
	releaseHeldPaymentAuditAction = "held_payment.release"
	sendHeldPaymentAuditAction    = "held_payment.send"
	// A person lets a send over a limit go to the address the shop named.
	approveHeldPaymentAuditAction = "held_payment.approve"
)

// A person's answer for a held payment, in the shop's place.
type HeldPaymentAnswerRequest struct {
	HoldID uuid.UUID
	// Its status as the page showed it.
	Status string
	// The address and the tag as shown or typed; nil releases the payment.
	To *repositories.HeldPaymentDestination
	ConsoleDoor
}

// HeldPaymentPerson reads who answers from the console's audit row, inside the transaction that locked the hold and
// writes the answer. Refused once the payment is not what the person saw: the shop may have answered meanwhile.
func HeldPaymentPerson(request HeldPaymentAnswerRequest) (func(*gorm.DB) (string, error), error) {
	door, err := request.checked()
	if err != nil {
		return nil, err
	}
	return func(tx *gorm.DB) (string, error) {
		consoleAction, auditAction := releaseHeldPaymentConsoleAction, releaseHeldPaymentAuditAction
		answer, after := map[string]any{"status": request.Status, "reason": door.Reason}, map[string]any{"status": "released"}
		var address *string
		var tag *int64
		if request.To != nil {
			consoleAction, auditAction = sendHeldPaymentConsoleAction, sendHeldPaymentAuditAction
			if request.Status == "needs_approval" {
				auditAction = approveHeldPaymentAuditAction
			}
			address, tag = &request.To.Address, request.To.Tag
			answer["address"], answer["tag"] = address, tag
			after = map[string]any{"status": "sending", "destination": address, "tag": tag}
		}
		person, err := ConsoleDoorActor(tx, consoleAction, request.HoldID.String(), door, answer, auditAction)
		if err != nil {
			return "", err
		}
		var held struct {
			Status  string  `gorm:"column:status"`
			Address *string `gorm:"column:destination_address"`
			Tag     *int64  `gorm:"column:destination_tag"`
			Same    bool    `gorm:"column:same"`
		}
		if err := tx.Raw(`
			SELECT status, destination_address, destination_tag,
			       status = ? AND (status = 'waiting' OR ?::text IS NULL
			                       OR (destination_address, destination_tag) IS NOT DISTINCT FROM (?::text, ?::bigint)) AS same
			  FROM payment_holds WHERE id = ?`, request.Status, address, address, tag, request.HoldID).
			Scan(&held).Error; err != nil {
			return "", fmt.Errorf("read the hold as it stands: %w", err)
		}
		if !held.Same {
			return "", &repositories.ConflictError{Code: "resource_conflict",
				Message: "the held payment changed since the page showed it"}
		}
		_, err = RecordConsoleDoorAudit(tx, door, person, auditAction, "held_payment", request.HoldID.String(),
			map[string]any{"status": held.Status, "destination": held.Address, "tag": held.Tag}, after)
		return person, err
	}, nil
}
