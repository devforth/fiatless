package routes

import (
	"fiatless/internal/apperr"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/pkg/utils"
	"net/http"

	"github.com/google/uuid"
)

// Handler serves the cross-chain token endpoints. blockchainIDs is the set of
// blockchains (one per configured network) the listing is scoped to.
type Handler struct {
	repos         *repositories.Repositories
	blockchainIDs []uuid.UUID
}

func NewHandler(repos *repositories.Repositories, blockchainIDs []uuid.UUID) *Handler {
	return &Handler{repos: repos, blockchainIDs: blockchainIDs}
}

// Register mounts the cross-chain token endpoints on the given router.
func (h *Handler) Register(router *Router) {
	router.Handle("GET /api/v1/tokens", apperr.Wrap(h.GetTokens))
	router.Handle("GET /api/v1/tokens/{token_id}", apperr.Wrap(h.GetToken))
}

func (h *Handler) GetTokens(w http.ResponseWriter, r *http.Request) error {
	includeInactive, err := QueryBool(r, "includeInactive", "IncludeInactive")
	if err != nil {
		return err
	}
	token := &models.Token{}
	var tokens []models.Token
	if !includeInactive {
		tokens, err = h.repos.Token.GetActiveTokensByBlockchains(r.Context(), token, h.blockchainIDs)
	} else {
		tokens, err = h.repos.Token.GetTokensByBlockchains(r.Context(), token, h.blockchainIDs)
	}
	if err != nil {
		return apperr.E(apperr.Internal, "could not list tokens", err)
	}

	return utils.RespondWithJSON(w, http.StatusOK, ToTokenResponses(tokens))
}

func (h *Handler) GetToken(w http.ResponseWriter, r *http.Request) error {
	tokenID, err := uuid.Parse(r.PathValue("token_id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "Invalid token ID", err)
	}

	token, err := h.repos.Token.GetTokensByBlockchains(r.Context(), &models.Token{
		ID: tokenID,
	}, h.blockchainIDs)
	if err != nil {
		return apperr.E(apperr.Internal, "could not get token", err)
	}

	if len(token) == 0 {
		return apperr.E(apperr.NotFound, "Token not found", nil)
	}

	return utils.RespondWithJSON(w, http.StatusOK, ToTokenResponse(token[0]))
}
