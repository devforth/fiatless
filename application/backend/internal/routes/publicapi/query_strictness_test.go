package publicapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// r.URL.Query() drops a malformed pair: the customer filter vanished and the page listed every customer's wallets.
func TestAMalformedQueryPairIsRefusedNotDropped(t *testing.T) {
	handler := func(store *fakePublicAPIStore) map[string]apiHandler {
		h := newTestHandler(store)
		return map[string]apiHandler{
			"/api/v1/networks": h.ListNetworks, "/api/v1/assets": h.ListAssets, "/api/v1/wallets": h.ListWallets,
			"/api/v1/balances": h.ListBalances, "/api/v1/transactions": h.ListTransactions,
			"/api/v1/webhook-endpoints": h.ListWebhookEndpoints, "/api/v1/webhook-deliveries": h.ListWebhookDeliveries,
		}
	}
	for path := range handler(nil) {
		for _, query := range []string{"external_id=order-%ZZ", "cursor=%zz", "limit=1;network_id=x", "%zz=1"} {
			store := &fakePublicAPIStore{}
			response := execute(t, handler(store)[path],
				withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, path+"?"+query, nil)))
			if response.Code != http.StatusBadRequest || len(store.calls) != 0 {
				t.Errorf("GET %s?%s = %d with store calls %v, want 400 before any read", path, query, response.Code,
					store.calls)
			}
		}
	}

	// An unescaped % in a reference is refused; escaped, it filters as sent.
	store := &fakePublicAPIStore{}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/wallets?external_id=promo-50%off", nil)
	if response := execute(t, newTestHandler(store).ListWallets, withPublicAPIPrincipal(t, request)); response.Code !=
		http.StatusBadRequest {
		t.Fatalf("external_id=promo-50%%off = %d, want 400", response.Code)
	}
	request = httptest.NewRequest(http.MethodGet, "/api/v1/wallets?external_id=promo-50%25off", nil)
	if response := execute(t, newTestHandler(store).ListWallets, withPublicAPIPrincipal(t, request)); response.Code !=
		http.StatusOK || store.walletQuery.ExternalID != "promo-50%off" {
		t.Fatalf("external_id=promo-50%%25off = %d filtering %q, want 200 on promo-50%%off", response.Code,
			store.walletQuery.ExternalID)
	}
}
