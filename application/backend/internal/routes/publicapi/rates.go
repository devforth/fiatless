package publicapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/routes"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const errorCodeRatesUnavailable errorCode = "rates_unavailable"

const maximumRateFilterCoins = 100

// Reads stored data only, never a provider; SetSourceState is the operator's POST-only switch.
type RateStore interface {
	Quoted(context.Context, []string, rates.Policy) ([]rates.Rate, error)
	ProviderStatuses(context.Context) ([]rates.ProviderStatus, error)
	SourceStates(context.Context) ([]rates.SourceState, error)
	SetSourceState(ctx context.Context, coinCode, provider string, enabled bool, reason, changedBy string,
		bind rates.SourceStateBinding) (rates.SourceState, error)
}

type RatesHandler struct {
	store   RateStore
	policy  rates.Policy
	enabled bool
}

func NewRatesHandler(store RateStore, policy rates.Policy, enabled bool) *RatesHandler {
	return &RatesHandler{store: store, policy: policy, enabled: enabled}
}

func (h *RatesHandler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/rates", adaptError(h.ListRates))
	router.Handle("GET /api/v1/admin/rates/sources", adaptError(h.ListRateSources))
	router.Handle("POST /api/v1/admin/rates/sources", adaptError(h.SetRateSource))
}

func (h *RatesHandler) ListRates(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	codes, err := rateCoinCodes(r.URL.RawQuery)
	if err != nil {
		return err
	}
	if h.store == nil {
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", nil)
	}
	data, err := h.store.Quoted(r.Context(), codes, h.policy)
	if err != nil {
		if errors.Is(err, rates.ErrUnknownCoin) {
			return unknownCoin("codes", err)
		}
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", err)
	}
	if data == nil {
		data = []rates.Rate{}
	}
	return writeJSON(w, http.StatusOK, ratesResponse{Data: data})
}

type ratesResponse struct {
	Data []rates.Rate `json:"data"`
}

// The operator's read of what is behind every price: each provider's polling, each pair's switch, each observation.
func (h *RatesHandler) ListRateSources(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	if h.store == nil {
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", nil)
	}
	quoted, err := h.store.Quoted(r.Context(), nil, h.policy)
	if err != nil {
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", err)
	}
	providers, err := h.store.ProviderStatuses(r.Context())
	if err != nil {
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", err)
	}
	// Every pair, its coin quoted or not: an operator must find a suspension without guessing its coin.
	sources, err := h.store.SourceStates(r.Context())
	if err != nil {
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", err)
	}
	response := rateSourcesResponse{CollectionEnabled: h.enabled,
		Providers: make([]providerStatusResponse, 0, len(providers)),
		Sources:   make([]sourceStateResponse, 0, len(sources)), Observations: []rateObservation{}}
	for _, provider := range providers {
		response.Providers = append(response.Providers, providerStatusResponse{
			Provider: provider.Provider, LastAttemptAt: provider.LastAttemptAt, LastSuccessAt: provider.LastSuccessAt,
			NextPollAt: provider.NextPollAt, LastErrorCode: orNull(provider.LastErrorCode),
			ConsecutiveFailures: provider.ConsecutiveFailures,
		})
	}
	for _, source := range sources {
		response.Sources = append(response.Sources, toSourceStateResponse(source))
	}
	for _, rate := range quoted {
		for _, observation := range rate.Observations {
			response.Observations = append(response.Observations, rateObservation{
				Observation: observation, Contributes: slices.Contains(rate.Sources, observation.Provider),
			})
		}
	}
	return writeJSON(w, http.StatusOK, response)
}

type rateSourcesResponse struct {
	CollectionEnabled bool                     `json:"collection_enabled"`
	Providers         []providerStatusResponse `json:"providers"`
	Sources           []sourceStateResponse    `json:"sources"`
	Observations      []rateObservation        `json:"observations"`
}

type rateObservation struct {
	rates.Observation
	// It backs its coin's price now.
	Contributes bool `json:"contributes"`
}

type providerStatusResponse struct {
	Provider            string     `json:"provider"`
	LastAttemptAt       *time.Time `json:"last_attempt_at"`
	LastSuccessAt       *time.Time `json:"last_success_at"`
	NextPollAt          *time.Time `json:"next_poll_at"`
	LastErrorCode       *string    `json:"last_error_code"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
}

type sourceStateResponse struct {
	Code          string           `json:"code"`
	Provider      string           `json:"provider"`
	Enabled       bool             `json:"enabled"`
	Reason        *string          `json:"reason"`
	ObservedPrice *decimal.Decimal `json:"observed_price"`
	PeerMedian    *decimal.Decimal `json:"peer_median"`
	PeerCount     *int             `json:"peer_count"`
	DeviationBPS  *int             `json:"deviation_bps"`
	ChangedAt     *time.Time       `json:"at"`
	ChangedBy     *string          `json:"by"`
}

func toSourceStateResponse(state rates.SourceState) sourceStateResponse {
	return sourceStateResponse{
		Code: state.CoinCode, Provider: state.Provider, Enabled: state.Enabled, Reason: orNull(state.Reason),
		ObservedPrice: state.ObservedPrice, PeerMedian: state.PeerMedian, PeerCount: state.PeerCount,
		DeviationBPS: state.DeviationBPS, ChangedAt: state.ChangedAt, ChangedBy: orNull(state.ChangedBy),
	}
}

// No value is null, never an empty string.
func orNull(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

type setRateSourceRequest struct {
	Code                string    `json:"code"`
	Provider            string    `json:"provider"`
	Enabled             *bool     `json:"enabled"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

const (
	rateSourceAction        = "rate_source.configure"
	rateSourceConsoleAction = "admin_console.rate_sources.configure"
)

// A person's switch, either way, named by the console's audit row; the collector returns only its own suspensions,
// after rates.RecoveryCooldown.
func (h *RatesHandler) SetRateSource(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	var payload setRateSourceRequest
	if err := decodeStrictJSON(w, r, &payload); err != nil {
		return err
	}
	if payload.Enabled == nil {
		return fieldError("enabled", "enabled is required", nil)
	}
	if payload.ConsoleAuditEventID == uuid.Nil {
		return fieldError("console_audit_event_id", "console_audit_event_id is required", nil)
	}
	reason := strings.TrimSpace(payload.Reason)
	if !ops.PrintableText(reason) {
		return fieldError("reason", "reason must be 1 to 200 printable characters", nil)
	}
	if !rates.ValidCoinCode(payload.Code) {
		return fieldError("code", "invalid coin code", nil)
	}
	if !rates.SupportedProvider(payload.Provider) {
		return fieldError("provider", "provider is not one of kraken, bitfinex, bitstamp, gemini and btse", nil)
	}
	if h.store == nil {
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", nil)
	}
	door := ops.ConsoleDoor{Operator: "operator:" + principal.KeyID(), Reason: reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID}
	// The console's row records the switch as sent.
	decision := map[string]any{"enabled": *payload.Enabled, "reason": payload.Reason}
	bind := func(tx *gorm.DB, pair string) (string, map[string]any, error) {
		person, err := ops.ConsoleDoorActor(tx, rateSourceConsoleAction, pair, door, decision, rateSourceAction)
		return person, map[string]any{"reason": reason, "console_audit_event_id": door.ConsoleAuditEventID.String(),
			"api_key": door.Operator}, err
	}
	state, err := h.store.SetSourceState(r.Context(), payload.Code, payload.Provider,
		*payload.Enabled, reason, door.Operator, bind)
	if err != nil {
		switch {
		case errors.Is(err, ops.ErrInvalidConsoleDoor):
			return fieldError("console_audit_event_id", err.Error(), err)
		case errors.Is(err, rates.ErrUnknownCoin):
			return unknownCoin("code", err)
		case errors.Is(err, rates.ErrUnmappedProvider):
			refused := apiError(http.StatusNotFound, errorCodeNotFound, "provider is not mapped for this coin", err)
			refused.field = "provider"
			return refused
		}
		return apiError(http.StatusServiceUnavailable, errorCodeRatesUnavailable, "rates are unavailable", err)
	}
	return writeJSON(w, http.StatusOK, toSourceStateResponse(state))
}

// One answer on both rates calls: a coin code is the caller's input, not a resource the path names.
func unknownCoin(field string, cause error) error {
	return fieldError(field, "unknown coin code", cause)
}

// codes, compared without regard to case: a code repeated in another case is refused as repeated.
func rateCoinCodes(rawQuery string) ([]string, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid query string", err)
	}
	for key, entries := range values {
		if key != "codes" || len(entries) != 1 || entries[0] == "" {
			return nil, fieldError("codes", "only one non-empty codes parameter is supported", nil)
		}
	}
	if len(values) == 0 {
		return nil, nil
	}
	codes := strings.Split(values.Get("codes"), ",")
	if len(codes) > maximumRateFilterCoins {
		return nil, fieldError("codes", "too many coin codes", nil)
	}
	seen := make(map[string]bool, len(codes))
	for _, code := range codes {
		if !rates.ValidCoinCode(code) || seen[strings.ToLower(code)] {
			return nil, fieldError("codes", "coin codes must be valid and unique", nil)
		}
		seen[strings.ToLower(code)] = true
	}
	return codes, nil
}
