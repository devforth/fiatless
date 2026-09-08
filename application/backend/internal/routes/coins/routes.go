package coins

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"fiatless/internal/apperr"
	"fiatless/internal/applog"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/rates"
	"fiatless/internal/repositories"
	"fiatless/internal/reqctx"
	"fiatless/internal/routes"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
	"gorm.io/datatypes"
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
	router.Handle("POST /api/v1/coins", apperr.Wrap(h.CreateCoin))
}

// The code is the coin's immutable identity and the seed for its id, so it has
// the seeds' shape: lowercase, no whitespace, nothing the collector's coin-code
// filter would refuse. A logo is a file the console proxies from /static/, in
// exactly the shape custom/chainLogo.ts renders; anything else draws nothing.
var (
	coinCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	coinLogoPattern = regexp.MustCompile(`^/static/[a-z0-9_-]+\.(svg|png)$`)
	instrumentShape = map[string]string{
		"kraken":      "an uppercase Kraken pair ending in USD, e.g. XXBTZUSD",
		"bitfinex":    "a Bitfinex symbol like tBTCUSD",
		"bitstamp":    "a lowercase pair like btcusd",
		"gemini":      "a lowercase pair like btcusd",
		"coinranking": "a Coinranking coin uuid, e.g. Qwsogvtv82FCd",
	}
)

// CreateCoin is the door to the registry the seeds populate: the row it writes
// is what constants.Coins would have written, id derived from the code and
// meta holding rate_sources, so a created coin and a seeded one are the same
// kind of thing. Testnet only, like the rest of this package's mount.
func (h *Handler) CreateCoin(w http.ResponseWriter, r *http.Request) error {
	var payload *CreateCoinRequestBody
	if err := routes.DecodeJSON(r, &payload); err != nil {
		return err
	}
	if payload == nil {
		return apperr.E(apperr.Invalid, "Invalid request body", nil)
	}
	coin, err := prepareCoin(*payload)
	if err != nil {
		return apperr.E(apperr.Invalid, err.Error(), nil)
	}
	if err := h.repos.Coin.AddCoin(r.Context(), &coin); err != nil {
		var appErr *apperr.Error
		if errors.As(err, &appErr) && appErr.Kind == apperr.Conflict {
			return apperr.E(apperr.Conflict, fmt.Sprintf("coin %q already exists", coin.Code), err)
		}
		return apperr.E(apperr.Internal, "could not create coin", err)
	}
	applog.L().Info("coin created",
		"code", coin.Code, "coin_id", coin.ID.String(), "is_active", coin.IsActive,
		"request_id", reqctx.RequestID(r.Context()))
	return utils.RespondWithJSON(w, http.StatusCreated, toCoinResponse(coin))
}

// prepareCoin validates and normalises the request into the row to insert.
// Every message it returns is written here and safe to send to the client.
func prepareCoin(req CreateCoinRequestBody) (models.Coin, error) {
	code := strings.ToLower(strings.TrimSpace(req.Code))
	name, symbol := strings.TrimSpace(req.Name), strings.TrimSpace(req.Symbol)
	switch {
	case !coinCodePattern.MatchString(code):
		return models.Coin{}, errors.New("code must be 1-64 lowercase letters, digits, '-' or '_'")
	case name == "":
		return models.Coin{}, errors.New("name is required")
	case symbol == "" || len(symbol) > 100:
		return models.Coin{}, errors.New("symbol is required and at most 100 characters")
	case req.LogoURL != "" && !coinLogoPattern.MatchString(req.LogoURL):
		return models.Coin{}, errors.New("logo_url must be empty or /static/<file>.svg")
	}
	// ponytail: shape only; two coins mapped to one (provider, instrument) are
	// both dropped by the collector's duplicate fence. Check the registry here
	// if that ever bites.
	sources := map[string]string{}
	for provider, instrument := range req.RateSources {
		if !rates.SupportedProvider(provider) {
			return models.Coin{}, fmt.Errorf("rate_sources.%s: unsupported rate provider", provider)
		}
		if !rates.ValidInstrument(provider, instrument) {
			return models.Coin{}, fmt.Errorf("rate_sources.%s: expected %s", provider, instrumentShape[provider])
		}
		sources[provider] = instrument
	}
	metadata, err := json.Marshal(map[string]any{"rate_sources": sources})
	if err != nil {
		return models.Coin{}, err
	}
	meta := datatypes.JSON(metadata)
	return models.Coin{
		ID: constants.DeriveCoinID(code), Code: code, Name: name, Symbol: symbol,
		LogoURL: req.LogoURL, IsActive: req.IsActive, Meta: &meta,
	}, nil
}

func toCoinResponse(c models.Coin) GetCoinResponse {
	return GetCoinResponse{
		ID:       c.ID,
		Code:     c.Code,
		Name:     c.Name,
		Symbol:   c.Symbol,
		LogoURL:  c.LogoURL,
		IsActive: c.IsActive,
	}
}

func toTokenResponse(t models.Token) GetTokenResponse {
	return GetTokenResponse{
		ID:              t.ID,
		CoinID:          t.CoinID,
		ContractAddress: t.ContractAddress,
		Type:            t.Type,
		Name:            t.Name,
		Symbol:          t.Symbol,
		BlockchainID:    t.BlockchainID,
		LogoURL:         t.LogoURL,
		CreatedAt:       t.CreatedAt,
	}
}

func toTokenResponses(tokens []models.Token) GetTokensResponse {
	resp := GetTokensResponse{}
	for _, t := range tokens {
		resp.Tokens = append(resp.Tokens, toTokenResponse(t))
	}
	return resp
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
	return utils.RespondWithJSON(w, http.StatusOK, toTokenResponses(tokens))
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
	return utils.RespondWithJSON(w, http.StatusOK, toTokenResponse(*token))
}
