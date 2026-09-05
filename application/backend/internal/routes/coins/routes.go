package coins

import (
	"net/http"

	"fiatless/internal/apperr"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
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
func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/coins", apperr.Wrap(h.GetCoins))
	router.Handle("GET /api/v1/coins/{coin_id}", apperr.Wrap(h.GetCoin))
	router.Handle("GET /api/v1/coins/{coin_id}/tokens", apperr.Wrap(h.GetCoinTokens))
	router.Handle("GET /api/v1/coins/{coin_id}/resolve-token", apperr.Wrap(h.ResolveToken))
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
	includeInactive, err := routes.QueryBool(r, "includeInactive", "IncludeInactive")
	if err != nil {
		return err
	}
	filter := &models.Coin{}
	if !includeInactive {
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
	coinID, err := uuid.Parse(r.PathValue("coin_id"))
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
	includeInactive, err := routes.QueryBool(r, "includeInactive", "IncludeInactive")
	if err != nil {
		return err
	}
	coinID, err := uuid.Parse(r.PathValue("coin_id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "Invalid coin ID", err)
	}
	filter := &models.Token{CoinID: coinID}
	var tokens []models.Token
	if includeInactive {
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
	coinID, err := uuid.Parse(r.PathValue("coin_id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "Invalid coin ID", err)
	}
	blockchainID, err := uuid.Parse(r.URL.Query().Get("blockchainId"))
	if err != nil {
		return apperr.E(apperr.Invalid, "Invalid blockchainId", err)
	}
	token, err := h.repos.Coin.GetTokenDeployment(r.Context(), coinID, blockchainID)
	if err != nil {
		return apperr.E(apperr.NotFound, "no token deployment for that coin on the requested blockchain", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, routes.ToTokenResponse(*token))
}
