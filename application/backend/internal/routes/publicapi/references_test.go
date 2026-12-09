package publicapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

// A customer address names its network by code or by id; either is stored and hashed as the id, so a replay may
// switch between them, and a code the install does not run answers 400 naming the field.
func TestAWalletNamesItsNetworkByCodeOrIDAndHashesTheID(t *testing.T) {
	networkID, assetID := uuid.New(), uuid.New()
	store := &fakePublicAPIStore{codes: map[string]uuid.UUID{"bitcoin": networkID}, stored: queuedStoredResponse(uuid.New(), false)}
	handler := newTestHandler(store)
	for _, network := range []string{"bitcoin", networkID.String()} {
		body := fmt.Sprintf(`{"network":%q,"external_id":"order-1","assets":[%q]}`, network, assetID)
		response := execute(t, handler.CreateWallet,
			withPublicAPIPrincipal(t, jsonRequest(http.MethodPost, "/api/v1/wallets", body, true)))
		if response.Code != http.StatusAccepted {
			t.Fatalf("network %q: status %d %s", network, response.Code, response.Body.String())
		}
	}
	if len(store.walletParams) != 2 || store.walletParams[0].NetworkID != networkID || store.walletParams[1].NetworkID != networkID {
		t.Fatalf("stored networks %+v, want %s twice", store.walletParams, networkID)
	}
	if store.walletClaims[0].RequestHash != store.walletClaims[1].RequestHash {
		t.Fatal("the code and the id hash apart: a replay naming the network the other way conflicts")
	}

	refused := execute(t, handler.CreateWallet, withPublicAPIPrincipal(t, jsonRequest(http.MethodPost, "/api/v1/wallets",
		fmt.Sprintf(`{"network":"dogecoin","external_id":"order-2","assets":[%q]}`, assetID), true)))
	assertFieldError(t, "createWallet", refused, http.StatusBadRequest, "invalid_request", "network")
	if len(store.walletParams) != 2 {
		t.Fatal("a wallet on a network the install does not run reached the store")
	}
}

// WALLET-ASSETS DX: assets named by code or id are stored and hashed as their ids, each once; none is every asset; a
// code naming none of the network's assets answers 400 naming the codes it takes deposits in.
func TestAWalletNamesItsAssetsByCodeOrIDOrNotAtAll(t *testing.T) {
	networkID, usdt, trx := uuid.New(), uuid.New(), uuid.New()
	store := &fakePublicAPIStore{codes: map[string]uuid.UUID{"tron": networkID, "usdt": usdt},
		stored: queuedStoredResponse(uuid.New(), false), assets: []repositories.ExternalAssetRecord{
			{ID: usdt, Code: "usdt", DepositEnabled: true}, {ID: trx, Code: "trx", DepositEnabled: true},
			{ID: uuid.New(), Code: "btt"}}}
	handler := newTestHandler(store)
	send := func(assets string) *httptest.ResponseRecorder {
		body := `{"network":"tron","external_id":"order-1"` + assets + `}`
		return execute(t, handler.CreateWallet,
			withPublicAPIPrincipal(t, jsonRequest(http.MethodPost, "/api/v1/wallets", body, false)))
	}
	for _, assets := range []string{fmt.Sprintf(`,"assets":["usdt",%q,"usdt"]`, trx),
		fmt.Sprintf(`,"assets":[%q,%q]`, trx, usdt), ""} {
		if response := send(assets); response.Code != http.StatusAccepted {
			t.Fatalf("assets %s: status %d %s", assets, response.Code, response.Body.String())
		}
	}
	listed := []uuid.UUID{usdt, trx}
	slices.SortFunc(listed, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	params, claims := store.walletParams, store.walletClaims
	if len(params) != 3 || !slices.Equal(params[0].AssetIDs, listed) || params[0].AllAssets ||
		claims[0].RequestHash != claims[1].RequestHash || len(params[2].AssetIDs) != 0 || !params[2].AllAssets ||
		claims[2].RequestHash == claims[0].RequestHash {
		t.Fatalf("the store got %+v and hashes %x, %x, %x", params, claims[0].RequestHash, claims[1].RequestHash,
			claims[2].RequestHash)
	}

	body := assertFieldError(t, "createWallet", send(`,"assets":["dai"]`), http.StatusBadRequest, "invalid_request",
		"assets")
	if !strings.Contains(body, `it takes trx, usdt`) {
		t.Fatalf("an unknown code answered %s, want the network's deposit codes", body)
	}
	assertFieldError(t, "createWallet", send(`,"assets":[]`), http.StatusBadRequest, "invalid_request", "assets")
	if len(store.walletParams) != 3 {
		t.Fatal("a refused asset list reached the store")
	}
}

// Every list that takes a network or an asset resolves it before reading: a code the install does not run is refused,
// never read as an empty page.
func TestEveryNetworkAndAssetFilterResolvesBeforeTheRead(t *testing.T) {
	networkID, assetID := uuid.New(), uuid.New()
	codes := map[string]uuid.UUID{"tron": networkID, "usdt": assetID}
	for _, list := range []struct {
		operation, target string
		call              func(*Handler) apiHandler
		read              func(*fakePublicAPIStore) bool
	}{
		{"listAssets", "/api/v1/assets?network=tron", func(h *Handler) apiHandler { return h.ListAssets },
			func(s *fakePublicAPIStore) bool {
				return s.assetQuery.NetworkID != nil && *s.assetQuery.NetworkID == networkID
			}},
		{"listWallets", "/api/v1/wallets?network=tron", func(h *Handler) apiHandler { return h.ListWallets },
			func(s *fakePublicAPIStore) bool {
				return s.walletQuery.NetworkID != nil && *s.walletQuery.NetworkID == networkID
			}},
		{"listBalances", "/api/v1/balances?network=tron", func(h *Handler) apiHandler { return h.ListBalances },
			func(s *fakePublicAPIStore) bool {
				return len(s.balanceNetworkIDs) == 1 && s.balanceNetworkIDs[0] == networkID
			}},
		{"listTransactions", "/api/v1/transactions?network=tron&asset=usdt", func(h *Handler) apiHandler { return h.ListTransactions },
			func(s *fakePublicAPIStore) bool {
				query := s.transactionQuery
				return query.NetworkID != nil && *query.NetworkID == networkID && query.AssetID != nil && *query.AssetID == assetID
			}},
	} {
		store := &fakePublicAPIStore{codes: codes}
		response := execute(t, list.call(newTestHandler(store)),
			withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, list.target, nil)))
		if response.Code != http.StatusOK || !list.read(store) {
			t.Fatalf("%s: status %d, the read %v", list.target, response.Code, store.calls)
		}

		unknown := &fakePublicAPIStore{codes: codes}
		target := list.target + "x"
		response = execute(t, list.call(newTestHandler(unknown)),
			withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, target, nil)))
		field := "network"
		if list.operation == "listTransactions" {
			field = "asset"
		}
		assertFieldError(t, list.operation, response, http.StatusBadRequest, "invalid_request", field)
		if len(unknown.calls) != 0 {
			t.Fatalf("%s reached the store: %v", target, unknown.calls)
		}
	}
}
