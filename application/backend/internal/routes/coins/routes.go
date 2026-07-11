package coins

import (
	"net/http"

	"fiatless/internal/apperr"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/pkg/utils"

	"github.com/ggicci/httpin"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/justinas/alice"
)

// Handler serves the logical-coin endpoints: the stable cross-chain asset
// identity and its per-network token deployments.
type Handler struct {
	repos *repositories.Repositories
}

func NewHandler(repos *repositories.Repositories) *Handler {
	return &Handler{repos: repos}
}

// Register mounts the coin endpoints on the given router.
func (h *Handler) Register(router *mux.Router) {
	router.Handle("/api/v1/coins", alice.New(httpin.NewInput(GetCoinsRequest{})).ThenFunc(apperr.Wrap(h.GetCoins))).Methods("GET")
	router.Handle("/api/v1/coins/{coin_id}", alice.New(httpin.NewInput(GetCoinRequest{})).ThenFunc(apperr.Wrap(h.GetCoin))).Methods("GET")
	router.Handle("/api/v1/coins/{coin_id}/tokens", alice.New(httpin.NewInput(GetCoinTokensRequest{})).ThenFunc(apperr.Wrap(h.GetCoinTokens))).Methods("GET")
	router.Handle("/api/v1/coins/{coin_id}/resolve-token", alice.New(httpin.NewInput(ResolveTokenRequest{})).ThenFunc(apperr.Wrap(h.ResolveToken))).Methods("GET")
}

func toCoinResponse(c models.Coin) GetCoinResponse {
	return GetCoinResponse{
		ID:          c.ID,
		Code:        c.Code,
		Name:        c.Name,
		Symbol:      c.Symbol,
		LogoURL:     c.LogoURL,
		YahooSymbol: c.YahooSymbol,
		IsActive:    c.IsActive,
	}
}

func (h *Handler) GetCoins(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetCoinsRequest)
	filter := &models.Coin{}
	if !request.IncludeInactive {
		filter.IsActive = true
	}
	coins, err := h.repos.Coin.GetCoins(r.Context(), filter)
	if err != nil {
		return apperr.E(apperr.Internal, "could not list coins", err)
	}
	resp := GetCoinsResponse{}
	for _, c := range coins {
		resp.Coins = append(resp.Coins, toCoinResponse(c))
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) GetCoin(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetCoinRequest)
	coinID, err := uuid.Parse(request.CoinID)
	if err != nil {
		return apperr.E(apperr.Invalid, "Invalid coin ID", err)
	}
	coin, err := h.repos.Coin.GetCoin(r.Context(), &models.Coin{ID: coinID})
	if err != nil {
		return apperr.E(apperr.NotFound, "Coin not found", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, toCoinResponse(*coin))
}

// GetCoinTokens returns the coin's deployments (active-only unless includeInactive).
func (h *Handler) GetCoinTokens(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetCoinTokensRequest)
	coinID, err := uuid.Parse(request.CoinID)
	if err != nil {
		return apperr.E(apperr.Invalid, "Invalid coin ID", err)
	}
	filter := &models.Token{CoinID: coinID}
	var tokens []models.Token
	if request.IncludeInactive {
		tokens, err = h.repos.Token.GetTokens(r.Context(), filter)
	} else {
		tokens, err = h.repos.Token.GetActiveTokens(r.Context(), filter)
	}
	if err != nil {
		return apperr.E(apperr.Internal, "could not list coin tokens", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, routes.ToTokenResponses(tokens))
}

// ResolveToken resolves coin_id + blockchain_id to the concrete token
// deployment external integrations should use for that network.
func (h *Handler) ResolveToken(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*ResolveTokenRequest)
	coinID, err := uuid.Parse(request.CoinID)
	if err != nil {
		return apperr.E(apperr.Invalid, "Invalid coin ID", err)
	}
	blockchainID, err := uuid.Parse(request.BlockchainID)
	if err != nil {
		return apperr.E(apperr.Invalid, "Invalid blockchainId", err)
	}
	token, err := h.repos.Coin.GetTokenDeployment(r.Context(), coinID, blockchainID)
	if err != nil {
		return apperr.E(apperr.NotFound, "no token deployment for that coin on the requested blockchain", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, routes.ToTokenResponse(*token))
}
