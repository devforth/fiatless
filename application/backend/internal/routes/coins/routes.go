package coins

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/apperr"
	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/jsonresponse"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/routes"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type Handler struct {
	repos *repositories.Repositories
}

func NewHandler(repos *repositories.Repositories) *Handler {
	return &Handler{repos: repos}
}

func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/coins", apperr.Wrap(h.GetCoins))
	router.Handle("POST /api/v1/coins", apperr.Wrap(h.CreateCoin))
	router.Handle("POST /api/v1/coins/{id}/rate-sources", apperr.Wrap(h.SetRateSources))
}

// A coin's price sources, the one thing on it an operator changes after it exists.
func (h *Handler) SetRateSources(w http.ResponseWriter, r *http.Request) error {
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok {
		return apperr.E(apperr.Unauthorized, "unauthorized", nil)
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "id must be a coin's uuid", nil)
	}
	var payload *SetRateSourcesRequestBody
	if err := routes.DecodeJSON(r, &payload); err != nil {
		return err
	}
	if payload == nil {
		return apperr.E(apperr.Invalid, "Invalid request body", nil)
	}
	set, err := ops.SetCoinRateSources(r.Context(), h.repos.DB, ops.SetCoinRateSourcesRequest{
		CoinID: id, RateSources: payload.RateSources, Operator: "operator:" + principal.KeyID(), Reason: payload.Reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID,
	})
	switch {
	case errors.Is(err, ops.ErrInvalidRateSources), errors.Is(err, ops.ErrInvalidConsoleDoor):
		return apperr.E(apperr.Invalid, err.Error(), err)
	case errors.Is(err, ops.ErrCoinNotFound):
		return apperr.E(apperr.NotFound, "no such coin", err)
	case errors.Is(err, ops.ErrRateSourceTaken):
		return apperr.E(apperr.Conflict, err.Error(), err)
	case err != nil:
		return apperr.E(apperr.Internal, "could not set the price sources", err)
	}
	applog.L().Info("coin price sources set", "code", set.Code, "coin_id", set.ID.String(),
		"audit_event_id", set.AuditEventID.String(), "request_id", reqctx.RequestID(r.Context()))
	return jsonresponse.RespondWithJSON(w, http.StatusOK, set)
}

const (
	coinCreateAction        = "coin.create"
	coinCreateConsoleAction = "admin_console.coins.create"
)

// Code seeds the coin id, so it has the seeds' shape; a logo must be what custom/shared/chainLogo.ts renders.
var (
	coinCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	coinLogoPattern = regexp.MustCompile(`^/static/[a-z0-9_-]+\.(svg|png)$`)
)

// Writes exactly what the seed would: id derived from the code, and its rate_sources.
func (h *Handler) CreateCoin(w http.ResponseWriter, r *http.Request) error {
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok {
		return apperr.E(apperr.Unauthorized, "unauthorized", nil)
	}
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
	if payload.ConsoleAuditEventID == uuid.Nil {
		return apperr.E(apperr.Invalid, "console_audit_event_id is required", nil)
	}
	// A coin's price sources set what its payouts count against the limits: the console's row records the body as sent.
	door := ops.ConsoleDoor{Operator: "operator:" + principal.KeyID(), ConsoleAuditEventID: payload.ConsoleAuditEventID}
	sources := payload.RateSources
	if sources == nil {
		sources = map[string]string{}
	}
	decision := map[string]any{"code": payload.Code, "name": payload.Name, "symbol": payload.Symbol,
		"logo_url": payload.LogoURL, "rate_sources": sources}
	if err := h.repos.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		person, err := ops.ConsoleDoorActor(tx, coinCreateConsoleAction, coin.Code, door, decision, coinCreateAction)
		if err != nil {
			return err
		}
		if err := ops.RefuseTakenRateSources(tx, coin.ID, payload.RateSources); err != nil {
			return err
		}
		if err := repositories.NewRepositories(tx).Coin.AddCoin(r.Context(), &coin); err != nil {
			return err
		}
		_, err = ops.RecordConsoleDoorAudit(tx, door, person, coinCreateAction, "coin", coin.Code, nil,
			map[string]any{"id": coin.ID, "code": coin.Code, "name": coin.Name, "symbol": coin.Symbol,
				"logo_url": coin.LogoURL, "rate_sources": coin.RateSources})
		return err
	}); err != nil {
		var appErr *apperr.Error
		switch {
		case errors.Is(err, ops.ErrInvalidConsoleDoor):
			return apperr.E(apperr.Invalid, err.Error(), err)
		case errors.As(err, &appErr) && appErr.Kind == apperr.Conflict:
			return apperr.E(apperr.Conflict, fmt.Sprintf("coin %q already exists", coin.Code), err)
		case errors.Is(err, ops.ErrRateSourceTaken):
			return apperr.E(apperr.Conflict, err.Error(), err)
		}
		return apperr.E(apperr.Internal, "could not create coin", err)
	}
	applog.L().Info("coin created",
		"code", coin.Code, "coin_id", coin.ID.String(), "request_id", reqctx.RequestID(r.Context()))
	return jsonresponse.RespondWithJSON(w, http.StatusCreated, toCoinResponse(coin))
}

// Every message returned here is safe to send to the client.
func prepareCoin(req CreateCoinRequestBody) (models.Coin, error) {
	code := strings.ToLower(strings.TrimSpace(req.Code))
	name, symbol := strings.TrimSpace(req.Name), strings.TrimSpace(req.Symbol)
	switch {
	case !coinCodePattern.MatchString(code):
		return models.Coin{}, errors.New("code must be 1-64 lowercase letters, digits, '-' or '_'")
	case routes.PlainValue(name, 255) != nil:
		return models.Coin{}, errors.New("name must be 1-255 characters, none a control, format, separator or replacement character")
	case routes.PlainValue(symbol, 50) != nil:
		return models.Coin{}, errors.New("symbol must be 1-50 characters, none a control, format, separator or replacement character")
	case req.LogoURL != "" && !coinLogoPattern.MatchString(req.LogoURL):
		return models.Coin{}, errors.New("logo_url must be empty or /static/<file>.svg")
	}
	// Shape only: whether another coin has an instrument is for the transaction that writes the coin.
	sources := map[string]string{}
	for provider, instrument := range req.RateSources {
		if !rates.SupportedProvider(provider) {
			return models.Coin{}, fmt.Errorf("rate_sources: unsupported rate provider %.100q", provider)
		}
		if !rates.ValidInstrument(provider, instrument) {
			return models.Coin{}, fmt.Errorf("rate_sources.%s: expected %s", provider, rates.InstrumentShape(provider))
		}
		sources[provider] = instrument
	}
	encoded, err := json.Marshal(sources)
	if err != nil {
		return models.Coin{}, err
	}
	rateSources := datatypes.JSON(encoded)
	return models.Coin{
		ID: chainids.DeriveCoinID(code), Code: code, Name: name, Symbol: symbol,
		LogoURL: req.LogoURL, RateSources: &rateSources,
	}, nil
}

func toCoinResponse(c models.Coin) CoinResponse {
	response := CoinResponse{ID: c.ID, Code: c.Code, Name: c.Name, Symbol: c.Symbol}
	if c.LogoURL != "" {
		response.LogoURL = &c.LogoURL
	}
	return response
}

// Every coin: a coin is quoted when it has rate sources, not by a flag.
func (h *Handler) GetCoins(w http.ResponseWriter, r *http.Request) error {
	if r.URL.RawQuery != "" {
		return apperr.E(apperr.Invalid, "this call takes no query parameters", nil)
	}
	coins, err := h.repos.Coin.GetCoins(r.Context(), nil)
	if err != nil {
		return apperr.E(apperr.Internal, "could not list coins", err)
	}
	response := CoinsResponse{Data: make([]CoinResponse, 0, len(coins))}
	for _, c := range coins {
		response.Data = append(response.Data, toCoinResponse(c))
	}
	return jsonresponse.RespondWithJSON(w, http.StatusOK, response)
}
