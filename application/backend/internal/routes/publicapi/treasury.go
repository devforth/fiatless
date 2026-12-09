package publicapi

import (
	"errors"
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The operator's view of custody against the ledger, and the Count.
type TreasuryHandler struct {
	db       *gorm.DB
	ceilings func() map[uuid.UUID]treasurycustody.PayoutCeiling
	paths    treasurycustody.Paths
}

func NewTreasuryHandler(
	db *gorm.DB, ceilings map[uuid.UUID]treasurycustody.PayoutCeiling, paths treasurycustody.Paths,
) *TreasuryHandler {
	return NewLiveTreasuryHandler(db, func() map[uuid.UUID]treasurycustody.PayoutCeiling { return ceilings }, paths)
}

// Asks the lanes at every request: a ceiling they learn while running (Solana's rent minimums) reaches the figure.
func NewLiveTreasuryHandler(
	db *gorm.DB, ceilings func() map[uuid.UUID]treasurycustody.PayoutCeiling, paths treasurycustody.Paths,
) *TreasuryHandler {
	return &TreasuryHandler{db: db, ceilings: ceilings, paths: paths}
}

func (h *TreasuryHandler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/admin/treasury", adaptError(h.Overview))
	router.Handle("POST /api/v1/admin/treasury/counts", adaptError(h.Count))
}

func (h *TreasuryHandler) Overview(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	networks, err := treasurycustody.Overview(r.Context(), h.db, h.ceilings())
	if err != nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	return writeJSON(w, http.StatusOK, treasuryOverviewResponse{Networks: networks})
}

type treasuryOverviewResponse struct {
	Networks []treasurycustody.NetworkOverview `json:"networks"`
}

// The asset names its network.
type countTreasuryRequest struct {
	AssetID             uuid.UUID `json:"asset_id"`
	Position            *int64    `json:"position"`
	ExpectedGap         string    `json:"expected_gap"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

// Every operator door's 409 here: nothing changed, and the code says why.
type refusalBody struct {
	Error     refusalDetail `json:"error"`
	RequestID string        `json:"request_id"`
}

type refusalDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// A Count refused as not_settled: the reason, as the overview's not_settled_reason names it.
	NotSettledReason string `json:"not_settled_reason,omitempty"`
}

func refuse(w http.ResponseWriter, r *http.Request, detail refusalDetail) error {
	return writeJSON(w, http.StatusConflict, refusalBody{Error: detail, RequestID: reqctx.RequestID(r.Context())})
}

func (h *TreasuryHandler) Count(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	var payload countTreasuryRequest
	if err := decodeStrictJSON(w, r, &payload); err != nil {
		return err
	}
	if payload.AssetID == uuid.Nil || payload.Position == nil || payload.ConsoleAuditEventID == uuid.Nil {
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest,
			"asset_id, position and console_audit_event_id are required", nil)
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	count, err := ops.CountTreasury(r.Context(), h.db, ops.CountRequest{
		ChainAssetID: payload.AssetID, Position: *payload.Position,
		ExpectedGap: payload.ExpectedGap, Reason: payload.Reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID, Operator: "operator:" + principal.KeyID(),
	}, h.paths)
	var refusal *ops.CountRefusal
	switch {
	case errors.As(err, &refusal):
		return refuse(w, r, refusalDetail{Code: refusal.Code, Message: refusal.Message, NotSettledReason: refusal.Rule})
	case errors.Is(err, ops.ErrInvalidCount):
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, err.Error(), err)
	case errors.Is(err, ops.ErrCountAssetNotFound):
		return apiError(http.StatusNotFound, errorCodeNotFound, "no treasury holds this asset", err)
	case err != nil:
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	return writeJSON(w, http.StatusCreated, count)
}
