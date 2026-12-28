package publicapi

import (
	"errors"
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

type heldPaymentResponse struct {
	ID          uuid.UUID                      `json:"id"`
	Status      string                         `json:"status"`
	Destination *withdrawalDestinationResponse `json:"destination"`
	AmountSent  *string                        `json:"amount_sent"`
	TxHash      *string                        `json:"tx_hash"`
	Reason      *string                        `json:"reason"`
}

func toHeldPaymentResponse(held repositories.HeldPaymentRecord) heldPaymentResponse {
	return heldPaymentResponse{ID: held.ID, Status: held.Status,
		Destination: (*withdrawalDestinationResponse)(held.Destination), AmountSent: held.AmountSent,
		TxHash: held.TxHash, Reason: held.Reason}
}

type heldPaymentDecisionRequest struct {
	Decision    string                        `json:"decision"`
	Destination *withdrawalDestinationRequest `json:"destination,omitempty"`
}

// A release names no address, a send names one.
func (r heldPaymentDecisionRequest) validate() error {
	switch {
	case r.Decision == "release" && r.Destination == nil:
		return nil
	case r.Decision == "release":
		return fieldError("destination", "destination goes with send alone", nil)
	case r.Decision != "send":
		return fieldError("decision", "decision must be release or send", nil)
	case r.Destination == nil:
		return fieldError("destination", "send needs a destination", nil)
	}
	return validateDestination(*r.Destination)
}

// The shop's answer for a payment that waits. The sweep lane carries it out: it moves the money to the treasury as any
// payment, or to the address named here.
func (h *Handler) DecideHeldPayment(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	if err := refuseQuery(r); err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var request heldPaymentDecisionRequest
	if err := decodeStrictJSON(w, r, &request); err != nil {
		return err
	}
	if err := request.validate(); err != nil {
		return err
	}
	held, err := h.store.AnswerHeldPayment(r.Context(), id, (*repositories.HeldPaymentDestination)(request.Destination),
		principal.KeyID(), nil)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toHeldPaymentResponse(held))
}

type answerHeldPaymentRequest struct {
	heldPaymentDecisionRequest
	Status string `json:"status"`
	consoleDoorRequest
}

type heldPaymentAnswer struct {
	ID     uuid.UUID `json:"held_payment_id"`
	Status string    `json:"status"`
}

// The console's door: a person answers in the shop's place, by the same rules but past the payout limits.
func (h *Handler) AnswerHeldPaymentAsOperator(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var request answerHeldPaymentRequest
	if err := decodeStrictJSON(w, r, &request); err != nil {
		return err
	}
	if err := request.validate(); err != nil {
		return err
	}
	if request.ConsoleAuditEventID == uuid.Nil {
		return fieldError("console_audit_event_id", "console_audit_event_id is required", nil)
	}
	to := (*repositories.HeldPaymentDestination)(request.Destination)
	person, err := ops.HeldPaymentPerson(ops.HeldPaymentAnswerRequest{HoldID: id, Status: request.Status, To: to,
		Operator: "operator:" + principal.KeyID(), Reason: request.Reason,
		ConsoleAuditEventID: request.ConsoleAuditEventID})
	if err == nil {
		var held repositories.HeldPaymentRecord
		if held, err = h.store.AnswerHeldPayment(r.Context(), id, to, principal.KeyID(), person); err == nil {
			return writeJSON(w, http.StatusOK, heldPaymentAnswer{ID: held.ID, Status: held.Status})
		}
	}
	if errors.Is(err, ops.ErrInvalidConsoleDoor) {
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), err)
	}
	return err
}
