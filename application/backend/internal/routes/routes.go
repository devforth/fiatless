package routes

import (
	"fiatless/internal/apperr"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/pkg/utils"
	"net/http"

	"github.com/ggicci/httpin"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/justinas/alice"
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
func (h *Handler) Register(router *mux.Router) {
	router.Handle("/api/v1/tokens", alice.New(httpin.NewInput(GetTokensRequest{})).ThenFunc(apperr.Wrap(h.GetTokens))).Methods("GET")
	router.Handle("/api/v1/tokens/{token_id}", alice.New(httpin.NewInput(GetTokenRequest{})).ThenFunc(apperr.Wrap(h.GetToken))).Methods("GET")
}

func (h *Handler) GetTokens(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetTokensRequest)
	token := &models.Token{}
	var tokens []models.Token
	var err error
	if !request.IncludeInactive {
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
	request := r.Context().Value(httpin.Input).(*GetTokenRequest)
	tokenID, err := uuid.Parse(request.TokenID)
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
