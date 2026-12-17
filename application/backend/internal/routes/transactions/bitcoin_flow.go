// Package transactions serves read-only operator evidence from the runtime's nodes; never a generic RPC proxy.
package transactions

import (
	"context"
	"net/http"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apperr"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/jsonresponse"
	"github.com/devforth/fiatless/application/backend/internal/routes"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type Handler struct {
	db      *gorm.DB
	readers map[uuid.UUID]bitcoin.TransactionReader
}

func NewHandler(db *gorm.DB, readers map[uuid.UUID]bitcoin.TransactionReader) *Handler {
	return &Handler{db: db, readers: readers}
}

func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/transactions/{id}/bitcoin-flow", apperr.Wrap(h.BitcoinFlow))
}

type FlowResponse struct {
	Supported    bool      `json:"supported"`
	Status       string    `json:"status"`
	Reason       string    `json:"reason,omitempty"`
	TxHash       string    `json:"tx_hash"`
	BlockchainID uuid.UUID `json:"network_id"`
	Source       string    `json:"source"`
	ObservedAt   time.Time `json:"observed_at"`
	bitcoin.TransactionFlow
}

func (h *Handler) BitcoinFlow(w http.ResponseWriter, r *http.Request) error {
	if r.URL.RawQuery != "" {
		return apperr.E(apperr.Invalid, "this call takes no query parameters", nil)
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil || id == uuid.Nil {
		return apperr.E(apperr.Invalid, "a valid transaction id is required", nil)
	}
	if h.db == nil {
		return apperr.E(apperr.Unavailable, "transaction evidence is unavailable", nil)
	}
	// Every RPC input comes from the stored record; the request cannot pick a node, block or hash.
	var record struct {
		BlockchainID       uuid.UUID
		TxHash             string
		InclusionBlockHash *string
		Namespace          string
	}
	result := h.db.WithContext(r.Context()).Table("chain_transactions AS tx").
		Select("tx.blockchain_id, tx.tx_hash, tx.inclusion_block_hash, identity.namespace").
		Joins("JOIN chain_runtime_identities AS identity ON identity.blockchain_id = tx.blockchain_id").
		Where("tx.id = ?", id).Limit(1).Scan(&record)
	if result.Error != nil {
		return apperr.E(apperr.Internal, "could not read transaction evidence", result.Error)
	}
	if result.RowsAffected == 0 {
		return apperr.E(apperr.NotFound, "transaction not found", nil)
	}
	response := FlowResponse{
		Supported: record.Namespace == "bip122", Status: "unavailable",
		TxHash: record.TxHash, BlockchainID: record.BlockchainID,
		Source: "bitcoin-core", ObservedAt: time.Now().UTC(),
		Inputs: []bitcoin.TransactionInput{}, Outputs: []bitcoin.TransactionOutput{},
	}
	reader := h.readers[record.BlockchainID]
	switch {
	case !response.Supported:
		response.Reason = "Input and output details are available for Bitcoin transactions."
	case reader == nil:
		response.Reason = "A Bitcoin node for this network is unavailable in this deployment."
	case record.InclusionBlockHash == nil:
		response.Reason = "This transaction has no current indexed inclusion block."
	default:
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		flow, err := reader(ctx, record.TxHash, *record.InclusionBlockHash)
		if err != nil {
			// Provider errors can carry credentials or private node addresses; never show them.
			response.Reason = "The Bitcoin node could not provide this transaction's inputs and outputs."
		} else {
			response.Status, response.TransactionFlow = "available", flow
			response.ObservedAt = time.Now().UTC()
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	return jsonresponse.RespondWithJSON(w, http.StatusOK, response)
}
