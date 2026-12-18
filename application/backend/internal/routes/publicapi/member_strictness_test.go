package publicapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/rates"

	"github.com/google/uuid"
)

type recordingRateStore struct {
	enabled bool
	calls   int
}

func (s *recordingRateStore) Quoted(context.Context, []string, rates.Policy) ([]rates.Rate, error) {
	return nil, nil
}
func (s *recordingRateStore) ProviderStatuses(context.Context) ([]rates.ProviderStatus, error) {
	return nil, nil
}
func (s *recordingRateStore) SourceStates(context.Context) ([]rates.SourceState, error) {
	return nil, nil
}
func (s *recordingRateStore) SetSourceState(_ context.Context, _, _ string, enabled bool, _, _ string,
	_ rates.SourceStateBinding) (rates.SourceState, error) {
	s.enabled, s.calls = enabled, s.calls+1
	return rates.SourceState{}, nil
}

// The console audits a body by exact member names; the decoder must not apply another member in its place.
func TestABodyWithACaseVariantOrRepeatedMemberIsRefused(t *testing.T) {
	post := func(handler apiHandler, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", "f10-"+uuid.NewString())
		return execute(t, handler, withPublicAPIPrincipal(t, request))
	}
	for _, body := range []string{
		`{"code":"btc","provider":"bitstamp","enabled":false,"Enabled":true,"reason":"weekly review"}`,
		`{"code":"btc","provider":"bitstamp","ENABLED":true,"reason":"weekly review"}`,
		`{"code":"btc","provider":"bitstamp","enabled":false,"enabled":true,"reason":"weekly review"}`,
	} {
		store := &recordingRateStore{}
		response := post(NewRatesHandler(store, rates.Policy{}, true).SetRateSource, "/api/v1/admin/rates/sources", body)
		if response.Code != http.StatusBadRequest || store.calls != 0 {
			t.Errorf("%s = %d with %d writes (enabled=%v), want 400 and none", body, response.Code, store.calls,
				store.enabled)
		}
	}
	store := &recordingRateStore{}
	if response := post(NewRatesHandler(store, rates.Policy{}, true).SetRateSource, "/api/v1/admin/rates/sources",
		`{"code":"btc","provider":"bitstamp","enabled":false,"reason":"weekly review",`+
			`"console_audit_event_id":"`+uuid.NewString()+`"}`); response.Code !=
		http.StatusOK || store.calls != 1 || store.enabled {
		t.Fatalf("the exact body = %d with %d writes (enabled=%v), want 200 and one disabling write", response.Code,
			store.calls, store.enabled)
	}

	payouts := &fakePublicAPIStore{}
	response := post(newTestHandler(payouts).CreateWithdrawal, "/api/v1/payouts",
		`{"asset":"40000000-0000-0000-0000-000000000004","amount":"1",`+
			`"destination":{"address":"tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx","address":"tb1qother"}}`)
	if response.Code != http.StatusBadRequest || len(payouts.calls) != 0 {
		t.Fatalf("a payout naming its destination address twice = %d with store calls %v, want 400 first",
			response.Code, payouts.calls)
	}
}
