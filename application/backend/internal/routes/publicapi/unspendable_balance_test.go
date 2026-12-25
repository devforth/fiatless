package publicapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

func TestPublicAPIUnspendableBalanceIsShownWhole(t *testing.T) {
	networkID := uuid.New()
	assetID := uuid.New()
	store := &fakePublicAPIStore{balances: []repositories.ExternalLedgerBalanceRecord{{
		NetworkID: networkID, ChainAssetID: assetID,
		Confirmed: testutil.MustParseExactAmount("123.456"),
		Held:      testutil.MustParseExactAmount("23.456"),
		Available: testutil.MustParseExactAmount("0"),
		Spendable: false,
	}}}

	request := httptest.NewRequest(http.MethodGet, "/api/v1/balances?network="+networkID.String(), nil)
	response := execute(t, newTestHandler(store).ListBalances, withPublicAPIPrincipal(t, request))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	document := decodeJSONDocument(t, response)
	balances := document["data"].([]any)
	balance := balances[0].(map[string]any)
	if balance["confirmed"] != "123.456" || balance["held"] != "23.456" ||
		balance["available"] != "0" || balance["spendable"] != false {
		t.Fatalf("unspendable balance = %#v", balance)
	}
}
