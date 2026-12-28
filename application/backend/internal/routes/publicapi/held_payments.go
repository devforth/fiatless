package publicapi

import (
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

type heldPaymentResponse struct {
	ID     uuid.UUID `json:"id"`
	Status string    `json:"status"`
}

func toHeldPaymentResponse(held repositories.HeldPaymentRecord) heldPaymentResponse {
	return heldPaymentResponse{ID: held.ID, Status: held.Status}
}

type heldPaymentDecisionRequest struct {
	Decision string `json:"decision"`
}

// The shop's answer for a payment that waits. It moves no money: the sweep lane does, as for any payment.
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
	if request.Decision != "release" {
		return fieldError("decision", "decision must be release", nil)
	}
	held, err := h.store.ReleaseHeldPayment(r.Context(), id, principal.KeyID())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toHeldPaymentResponse(held))
}
