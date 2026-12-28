package publicapi

import (
	"net/http"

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
	switch {
	case request.Decision == "release" && request.Destination == nil:
	case request.Decision == "release":
		return fieldError("destination", "destination goes with send alone", nil)
	case request.Decision != "send":
		return fieldError("decision", "decision must be release or send", nil)
	case request.Destination == nil:
		return fieldError("destination", "send needs a destination", nil)
	default:
		if err := validateDestination(*request.Destination); err != nil {
			return err
		}
	}
	held, err := h.store.AnswerHeldPayment(r.Context(), id, (*repositories.HeldPaymentDestination)(request.Destination),
		principal.KeyID(), nil)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toHeldPaymentResponse(held))
}
