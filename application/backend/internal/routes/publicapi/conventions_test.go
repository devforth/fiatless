package publicapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

// The coded error and the field it names, in a body the operation's spec documents; returns the body.
func assertFieldError(t *testing.T, operation string, response *httptest.ResponseRecorder, status int, code, field string) string {
	t.Helper()
	body := response.Body.String()
	assertCodedError(t, response, status, code, "public-api-test")
	if !strings.Contains(body, `"field":"`+field+`"`) {
		t.Fatalf("%s: body %s, want error.field %q", operation, body, field)
	}
	assertMatchesSpec(t, operation, status, []byte(body))
	return body
}

// A reference the store cannot use keeps its class's status and code, and names the field with a sentence for people.
func TestAStoreFieldErrorNamesItsField(t *testing.T) {
	for name, test := range map[string]struct {
		err         error
		status      int
		code, field string
		message     string
		call        func(*Handler, *testing.T) *httptest.ResponseRecorder
		operationID string
	}{
		"an unknown filter": {
			err:    &repositories.FieldError{Field: "wallet_id", Message: "wallet_id names no customer address on this install", Err: repositories.ErrExternalAPIInvalid},
			status: http.StatusBadRequest, code: "invalid_request", field: "wallet_id",
			message: "wallet_id names no customer address on this install", operationID: "listTransactions",
			call: func(handler *Handler, t *testing.T) *httptest.ResponseRecorder {
				request := httptest.NewRequest(http.MethodGet, "/api/v1/transactions?wallet_id="+uuid.NewString(), nil)
				return execute(t, handler.ListTransactions, withPublicAPIPrincipal(t, request))
			},
		},
		"an unknown network on a create": {
			err:    &repositories.FieldError{Field: "network", Message: "network is unknown or not enabled on this install", Err: repositories.ErrExternalAPINotFound},
			status: http.StatusNotFound, code: "resource_not_found", field: "network",
			message: "network is unknown or not enabled on this install", operationID: "createWallet",
			call: func(handler *Handler, t *testing.T) *httptest.ResponseRecorder {
				body := fmt.Sprintf(`{"network":%q,"external_id":"order-1","assets":[%q]}`, uuid.NewString(), uuid.NewString())
				return execute(t, handler.CreateWallet, withPublicAPIPrincipal(t, jsonRequest(http.MethodPost, "/api/v1/wallets", body, true)))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			response := test.call(newTestHandler(&fakePublicAPIStore{err: fmt.Errorf("wrapped: %w", test.err)}), t)
			if body := assertFieldError(t, test.operationID, response, test.status, test.code, test.field); !strings.Contains(body, `"message":"`+test.message+`"`) {
				t.Fatalf("body %s, want the message %q", body, test.message)
			}
		})
	}
}

func bitcoinPayoutHandler(descriptorErr error) *Handler {
	return newTestHandler(&fakePublicAPIStore{
		withdrawalDescriptor: repositories.WithdrawalDestinationDescriptor{
			ChainCode: "bitcoin", Network: models.BlockchainNetwork(models.BitcoinSignet), AssetStandard: models.AssetStandardNative,
		},
		withdrawalDescriptorErr: descriptorErr,
	})
}

func postPayout(t *testing.T, handler *Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	return execute(t, handler.CreateWithdrawal, withPublicAPIPrincipal(t, jsonRequest(http.MethodPost, "/api/v1/payouts", body, true)))
}

// The commonest payout refusal is an end user's mistyped destination: the merchant's app must tell which member.
func TestAPayoutRefusalNamesTheMemberItRefuses(t *testing.T) {
	asset := uuid.NewString()
	for field, body := range map[string]string{
		"destination.address": fmt.Sprintf(`{"asset":%q,"amount":"1","destination":{"address":"not-an-address"},"external_id":"payout-1"}`, asset),
		"destination.tag":     fmt.Sprintf(`{"asset":%q,"amount":"1","destination":{"address":%q,"tag":7},"external_id":"payout-1"}`, asset, testBitcoinSignetP2WPKH),
		// An asset named by its id pays on its own network: another one named beside it is refused.
		"asset":            fmt.Sprintf(`{"network":%q,"asset":%q,"amount":"1","destination":{"address":%q},"external_id":"payout-1"}`, uuid.NewString(), asset, testBitcoinSignetP2WPKH),
		"amount":           fmt.Sprintf(`{"asset":%q,"amount":12.5,"destination":{"address":%q},"external_id":"payout-1"}`, asset, testBitcoinSignetP2WPKH),
		"destination.tag ": fmt.Sprintf(`{"asset":%q,"amount":"1","destination":{"address":%q,"tag":"7"},"external_id":"payout-1"}`, asset, testBitcoinSignetP2WPKH),
		"fee_policy":       fmt.Sprintf(`{"asset":%q,"amount":"1","destination":{"address":%q},"fee_policy":"fast","external_id":"payout-1"}`, asset, testBitcoinSignetP2WPKH),
	} {
		response := postPayout(t, bitcoinPayoutHandler(nil), body)
		assertFieldError(t, "createPayout", response, http.StatusBadRequest, "invalid_request", strings.TrimSpace(field))
	}

	// An unknown asset is unavailable for the call, as a disabled one is: never a missing endpoint.
	unknown := &repositories.FieldError{Field: "asset", Message: "asset names no active asset on this install",
		Err: repositories.ErrAssetUnavailable}
	response := postPayout(t, bitcoinPayoutHandler(unknown), fmt.Sprintf(
		`{"asset":%q,"amount":"1","destination":{"address":%q},"external_id":"payout-1"}`, asset, testBitcoinSignetP2WPKH))
	assertFieldError(t, "createPayout", response, http.StatusUnprocessableEntity, "asset_unavailable", "asset")
}

// A refused query or header parameter is named as the field, as a body member is.
func TestARefusedParameterIsNamedAsTheField(t *testing.T) {
	handler := newTestHandler(&fakePublicAPIStore{})
	get := func(list apiHandler, target string) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder {
			return execute(t, list, withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, target, nil)))
		}
	}
	for _, test := range []struct {
		field, operation string
		call             func() *httptest.ResponseRecorder
	}{
		{"limit", "listNetworks", get(handler.ListNetworks, "/api/v1/networks?limit=0")},
		{"limit", "listNetworks", get(handler.ListNetworks, "/api/v1/networks?limit=1&limit=2")},
		{"unknown", "listNetworks", get(handler.ListNetworks, "/api/v1/networks?unknown=1")},
		{"cursor", "listTransactions", get(handler.ListTransactions, "/api/v1/transactions?cursor=not-base64")},
		{"Idempotency-Key", "createWallet", func() *httptest.ResponseRecorder {
			request := jsonRequest(http.MethodPost, "/api/v1/wallets",
				fmt.Sprintf(`{"network":%q,"external_id":"order","assets":[%q]}`, uuid.NewString(), uuid.NewString()), true)
			request.Header.Set("Idempotency-Key", "wallet-☃")
			return execute(t, handler.CreateWallet, withPublicAPIPrincipal(t, request))
		}},
		{"console_audit_event_id", "failPayout", func() *httptest.ResponseRecorder {
			id := uuid.New()
			request := jsonRequest(http.MethodPost, "/api/v1/admin/payouts/"+id.String()+"/fail", `{"reason":"never payable"}`, false)
			request.SetPathValue("id", id.String())
			return execute(t, NewFailPayoutHandler(nil).Fail, withPublicAPIPrincipal(t, request))
		}},
	} {
		assertFieldError(t, test.operation, test.call(), http.StatusBadRequest, "invalid_request", test.field)
	}
}

// Both rates calls answer an unknown coin code alike, and a provider outside the five is the caller's input.
func TestTheRatesCallsNameTheFieldTheyRefuse(t *testing.T) {
	list := execute(t, NewRatesHandler(&fakeRateStore{listErr: fmt.Errorf("lookup: %w", rates.ErrUnknownCoin)}, rates.DefaultPolicy(), true).ListRates,
		withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/rates?codes=nope", nil)))
	assertFieldError(t, "listRates", list, http.StatusBadRequest, "invalid_request", "codes")

	set := postRateSource(t, &fakeRateStore{setErr: fmt.Errorf("lookup: %w", rates.ErrUnknownCoin)},
		`{"code":"nope","provider":"gemini","enabled":false,"reason":"x"}`)
	assertFieldError(t, "setRateSourceState", set, list.Code, "invalid_request", "code")

	store := &fakeRateStore{}
	outside := postRateSource(t, store, `{"code":"btc","provider":"binance","enabled":false,"reason":"x"}`)
	assertFieldError(t, "setRateSourceState", outside, http.StatusBadRequest, "invalid_request", "provider")
	if len(store.setCalls) != 0 {
		t.Fatalf("a provider outside the five reached the store: %v", store.setCalls)
	}
	unmapped := postRateSource(t, &fakeRateStore{setErr: fmt.Errorf("lookup: %w", rates.ErrUnmappedProvider)},
		`{"code":"btc","provider":"bitfinex","enabled":false,"reason":"x"}`)
	assertFieldError(t, "setRateSourceState", unmapped, http.StatusNotFound, "resource_not_found", "provider")
}

// A source or provider with nothing recorded answers null, never an empty string.
func TestARateSourceWithNothingRecordedAnswersNull(t *testing.T) {
	store := &fakeRateStore{sources: []rates.SourceState{{CoinCode: "btc", Provider: "gemini", Enabled: true}}}
	response := execute(t, NewRatesHandler(store, rates.DefaultPolicy(), true).ListRateSources,
		withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/admin/rates/sources", nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	assertMatchesSpec(t, "listRateSources", response.Code, response.Body.Bytes())
	source := decodeJSONDocument(t, response)["sources"].([]any)[0].(map[string]any)
	for _, field := range []string{"reason", "peer_count", "by"} {
		if value, present := source[field]; !present || value != nil {
			t.Fatalf("sources[0].%s = %#v, want null: %v", field, value, source)
		}
	}

	set := postRateSource(t, &fakeRateStore{}, `{"code":"btc","provider":"gemini","enabled":true,"reason":"operator review"}`)
	if state := decodeJSONDocument(t, set); state["reason"] != "operator review" || state["peer_count"] != nil {
		t.Fatalf("a set state = %v, want its reason and a null peer_count", state)
	}
}

// The driver scans times in the host's zone; the API spells every one in UTC with Z.
func TestEveryTimeAnAnswerCarriesIsUTC(t *testing.T) {
	kyiv := time.FixedZone("EET", 2*60*60)
	at := time.Date(2026, 11, 20, 14, 8, 2, 319556000, kyiv)
	id := uuid.New()
	store := &fakePublicAPIStore{wallet: &repositories.DepositWalletRecord{
		ID: id, NetworkID: uuid.New(), ExternalID: "order-1", Address: "tb1ptime", CreatedAt: at,
	}}
	response := execute(t, newTestHandler(store).GetWallet, withPublicAPIPrincipal(t, pathRequest(http.MethodGet, "/api/v1/wallets/"+id.String(), id)))
	body := response.Body.String()
	if response.Code != http.StatusOK || strings.Count(body, `"2026-11-20T12:08:02.319556Z"`) != 1 || strings.Contains(body, "+02:00") {
		t.Fatalf("status=%d body=%s, want the time in UTC", response.Code, body)
	}
}
