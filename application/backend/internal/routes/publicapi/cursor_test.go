package publicapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/models"
	"fiatless/internal/repositories"

	"github.com/google/uuid"
)

func TestPageCursorIntegrityContextAndExactExpiry(t *testing.T) {
	now := time.Date(2026, time.July, 25, 12, 0, 0, 123, time.UTC)
	codec := testCursorCodec(t, "cursor-v1", "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s", time.Minute)
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	position := repositories.PageCursor{
		CreatedAt: now.Add(-time.Hour),
		ID:        uuid.MustParse("20000000-0000-0000-0000-000000000002"),
	}
	values := url.Values{
		"network_id": {"30000000-0000-0000-0000-000000000003"},
		"state":      {"active"},
		"limit":      {"10"},
	}
	scope := cursorRequestScope(projectID, listAssetsOperation, values)
	cursor, err := encodePageCursor(codec, position, scope, now)
	if err != nil {
		t.Fatal(err)
	}

	for attempt := 0; attempt < 2; attempt++ {
		decoded, err := decodePageCursor(codec, cursor, scope, now.Add(time.Minute-time.Nanosecond))
		if err != nil {
			t.Fatalf("same-request replay %d: %v", attempt, err)
		}
		if decoded != position {
			t.Fatalf("decoded position = %+v, want %+v", decoded, position)
		}
	}
	if _, err := decodePageCursor(codec, cursor, scope, now.Add(time.Minute)); !errors.Is(err, errInvalidCursor) {
		t.Fatalf("exact expiry error = %v, want %v", err, errInvalidCursor)
	}

	tampered := []byte(cursor)
	if tampered[0] == 'A' {
		tampered[0] = 'B'
	} else {
		tampered[0] = 'A'
	}
	otherProject := cursorRequestScope(uuid.MustParse("10000000-0000-0000-0000-000000000009"), listAssetsOperation, values)
	otherEndpoint := cursorRequestScope(projectID, listWalletsOperation, values)
	otherFilters := cursorRequestScope(projectID, listAssetsOperation, url.Values{
		"network_id": {"30000000-0000-0000-0000-000000000004"},
		"state":      {"active"},
	})
	rotated := testCursorCodec(t, "cursor-v2", "enp6enp6enp6enp6enp6enp6enp6enp6enp6enp6eno", time.Minute)
	unsigned, err := json.Marshal(cursorDocument{
		CreatedAt: position.CreatedAt.Format(time.RFC3339Nano),
		ID:        position.ID.String(),
	})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name  string
		codec cursorCodec
		value string
		scope [32]byte
	}{
		{name: "tampered", codec: codec, value: string(tampered), scope: scope},
		{name: "cross project", codec: codec, value: cursor, scope: otherProject},
		{name: "cross endpoint", codec: codec, value: cursor, scope: otherEndpoint},
		{name: "cross filter", codec: codec, value: cursor, scope: otherFilters},
		{name: "rotated key", codec: rotated, value: cursor, scope: scope},
		{name: "old unsigned", codec: codec, value: base64.RawURLEncoding.EncodeToString(unsigned), scope: scope},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := decodePageCursor(test.codec, test.value, test.scope, now)
			if !errors.Is(err, errInvalidCursor) || err.Error() != errInvalidCursor.Error() {
				t.Fatalf("decode error = %v, want deterministic %v", err, errInvalidCursor)
			}
		})
	}
}

func TestCursorKeyIsRedactedFromFormattingAndJSON(t *testing.T) {
	codec := testCursorCodec(t, "cursor-v1", "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s", time.Minute)
	handler := Handler{cursors: codec, now: time.Now}
	for name, value := range map[string]any{
		"codec":           codec,
		"codec pointer":   &codec,
		"handler":         handler,
		"handler pointer": &handler,
	} {
		for _, rendered := range []string{
			fmt.Sprintf("%v", value),
			fmt.Sprintf("%+v", value),
			fmt.Sprintf("%#v", value),
		} {
			if strings.Contains(rendered, "a2tra2") || strings.Contains(rendered, "107 107 107") {
				t.Fatalf("%s formatting exposed cursor key material: %s", name, rendered)
			}
			if !strings.Contains(rendered, "redacted") {
				t.Fatalf("%s formatting was not explicitly redacted: %s", name, rendered)
			}
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("%s JSON: %v", name, err)
		}
		if strings.Contains(string(encoded), "a2tra2") || strings.Contains(string(encoded), "107") {
			t.Fatalf("%s JSON exposed cursor key material: %s", name, encoded)
		}
	}
}

func TestPublicAPICursorBindingAcrossListFlows(t *testing.T) {
	now := time.Date(2026, time.July, 25, 13, 0, 0, 0, time.UTC)
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	otherProjectID := uuid.MustParse("10000000-0000-0000-0000-000000000002")
	position := repositories.PageCursor{
		CreatedAt: now.Add(-time.Hour),
		ID:        uuid.MustParse("20000000-0000-0000-0000-000000000002"),
	}
	store := &fakePublicAPIStore{}
	handler := NewHandler(store, config.APICursorConfig{
		KeyID:   "test-v1",
		HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
		TTL:     15 * time.Minute,
	}, config.WebhookConfig{})
	handler.now = func() time.Time { return now }
	scope := cursorRequestScope(projectID, listNetworksOperation, nil)
	cursor, err := encodePageCursor(handler.cursors, position, scope, now)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		target    string
		projectID uuid.UUID
		handler   apiHandler
	}{
		{name: "cross project", target: "/api/v1/networks?cursor=" + cursor, projectID: otherProjectID, handler: handler.ListNetworks},
		{name: "cross assets endpoint", target: "/api/v1/assets?cursor=" + cursor, projectID: projectID, handler: handler.ListAssets},
		{name: "cross wallets endpoint", target: "/api/v1/wallets?cursor=" + cursor, projectID: projectID, handler: handler.ListWallets},
		{name: "cross transactions endpoint", target: "/api/v1/transactions?cursor=" + cursor, projectID: projectID, handler: handler.ListTransactions},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := withPublicAPIPrincipal(
				t,
				httptest.NewRequest(http.MethodGet, test.target, nil),
				test.projectID,
			)
			response := execute(t, test.handler, request)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			document := decodeJSONDocument(t, response)
			detail, ok := document["error"].(map[string]any)
			if !ok || detail["code"] != "invalid_request" || detail["message"] != "invalid cursor" {
				t.Fatalf("cursor error = %#v", document)
			}
		})
	}
	if len(store.calls) != 0 {
		t.Fatalf("context-mismatched cursors reached store: %+v", store.calls)
	}

	for attempt, limit := range []string{"1", "100"} {
		request := withPublicAPIPrincipal(
			t,
			httptest.NewRequest(http.MethodGet, "/api/v1/networks?cursor="+cursor+"&limit="+limit, nil),
			projectID,
		)
		response := execute(t, handler.ListNetworks, request)
		if response.Code != http.StatusOK {
			t.Fatalf("same-filter replay %d status=%d body=%s", attempt, response.Code, response.Body.String())
		}
		if store.networkQuery.Cursor == nil || *store.networkQuery.Cursor != position {
			t.Fatalf("same-filter replay %d cursor = %+v", attempt, store.networkQuery.Cursor)
		}
	}
}

func TestPublicAPICursorRejectsFilterDriftBeforeStore(t *testing.T) {
	now := time.Date(2026, time.July, 25, 14, 0, 0, 0, time.UTC)
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	otherNetworkID := uuid.MustParse("30000000-0000-0000-0000-000000000004")
	store := &fakePublicAPIStore{}
	handler := NewHandler(store, config.APICursorConfig{
		KeyID:   "test-v1",
		HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
		TTL:     15 * time.Minute,
	}, config.WebhookConfig{})
	handler.now = func() time.Time { return now }
	original := url.Values{"network_id": {networkID.String()}, "state": {"active"}}
	scope := cursorRequestScope(projectID, listAssetsOperation, original)
	cursor, err := encodePageCursor(handler.cursors, repositories.PageCursor{
		CreatedAt: now.Add(-time.Hour),
		ID:        uuid.MustParse("20000000-0000-0000-0000-000000000002"),
	}, scope, now)
	if err != nil {
		t.Fatal(err)
	}
	drifted := url.Values{
		"network_id": {otherNetworkID.String()},
		"state":      {"active"},
		"cursor":     {cursor},
	}
	request := withPublicAPIPrincipal(
		t,
		httptest.NewRequest(http.MethodGet, "/api/v1/assets?"+drifted.Encode(), nil),
		projectID,
	)
	response := execute(t, handler.ListAssets, request)
	assertCodedError(t, response, http.StatusBadRequest, "invalid_request", "public-api-test")
	if len(store.calls) != 0 {
		t.Fatalf("filter-mismatched cursor reached store: %+v", store.calls)
	}
}

func TestPublicAPICursorPaginationStaysStableAcrossEveryListFlow(t *testing.T) {
	now := time.Date(2026, time.July, 25, 15, 0, 0, 0, time.UTC)
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	firstID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	secondID := uuid.MustParse("20000000-0000-0000-0000-000000000001")
	firstPosition := repositories.PageCursor{CreatedAt: now.Add(-time.Hour), ID: firstID}
	secondCreatedAt := now.Add(-2 * time.Hour)
	configuration := config.APICursorConfig{
		KeyID:   "test-v1",
		HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
		TTL:     15 * time.Minute,
	}

	t.Run("networks", func(t *testing.T) {
		store := &fakePublicAPIStore{networks: []repositories.ExternalNetworkRecord{
			{ID: firstID, CreatedAt: firstPosition.CreatedAt},
			{ID: secondID, CreatedAt: secondCreatedAt},
		}}
		handler := NewHandler(store, configuration, config.WebhookConfig{})
		handler.now = func() time.Time { return now }
		assertStableListCursor(t, handler, handler.ListNetworks, "/api/v1/networks", listNetworksOperation, projectID, firstPosition, func() *repositories.PageCursor {
			return store.networkQuery.Cursor
		})
	})

	t.Run("assets", func(t *testing.T) {
		store := &fakePublicAPIStore{assets: []repositories.ExternalAssetRecord{
			{ID: firstID, State: models.ChainAssetStateActive, CreatedAt: firstPosition.CreatedAt},
			{ID: secondID, State: models.ChainAssetStateActive, CreatedAt: secondCreatedAt},
		}}
		handler := NewHandler(store, configuration, config.WebhookConfig{})
		handler.now = func() time.Time { return now }
		assertStableListCursor(t, handler, handler.ListAssets, "/api/v1/assets", listAssetsOperation, projectID, firstPosition, func() *repositories.PageCursor {
			return store.assetQuery.Cursor
		})
	})

	t.Run("wallets", func(t *testing.T) {
		store := &fakePublicAPIStore{wallets: []repositories.DepositWalletRecord{
			{ID: firstID, ProjectID: projectID, CreatedAt: firstPosition.CreatedAt},
			{ID: secondID, ProjectID: projectID, CreatedAt: secondCreatedAt},
		}}
		handler := NewHandler(store, configuration, config.WebhookConfig{})
		handler.now = func() time.Time { return now }
		assertStableListCursor(t, handler, handler.ListWallets, "/api/v1/wallets", listWalletsOperation, projectID, firstPosition, func() *repositories.PageCursor {
			return store.walletQuery.Cursor
		})
	})

	t.Run("transactions", func(t *testing.T) {
		store := &fakePublicAPIStore{transactions: []repositories.ExternalTransactionRecord{
			{ID: firstID, CreatedAt: firstPosition.CreatedAt},
			{ID: secondID, CreatedAt: secondCreatedAt},
		}}
		handler := NewHandler(store, configuration, config.WebhookConfig{})
		handler.now = func() time.Time { return now }
		assertStableListCursor(t, handler, handler.ListTransactions, "/api/v1/transactions", listTransactionsOperation, projectID, firstPosition, func() *repositories.PageCursor {
			return store.transactionQuery.Cursor
		})
	})
}

func assertStableListCursor(
	t *testing.T,
	handler *Handler,
	list apiHandler,
	target string,
	endpoint string,
	projectID uuid.UUID,
	want repositories.PageCursor,
	captured func() *repositories.PageCursor,
) {
	t.Helper()
	firstRequest := withPublicAPIPrincipal(
		t,
		httptest.NewRequest(http.MethodGet, target+"?limit=1", nil),
		projectID,
	)
	firstResponse := execute(t, list, firstRequest)
	if firstResponse.Code != http.StatusOK {
		t.Fatalf("first page status=%d body=%s", firstResponse.Code, firstResponse.Body.String())
	}
	document := decodeJSONDocument(t, firstResponse)
	page := document["page"].(map[string]any)
	cursor, ok := page["next_cursor"].(string)
	if !ok || cursor == "" || page["has_more"] != true {
		t.Fatalf("first page metadata = %#v", page)
	}
	scope := cursorRequestScope(projectID, endpoint, url.Values{"limit": {"1"}})
	decoded, err := decodePageCursor(handler.cursors, cursor, scope, handler.now())
	if err != nil {
		t.Fatalf("decode next cursor: %v", err)
	}
	if decoded != want {
		t.Fatalf("next position = %+v, want %+v", decoded, want)
	}

	secondRequest := withPublicAPIPrincipal(
		t,
		httptest.NewRequest(http.MethodGet, target+"?limit=1&cursor="+url.QueryEscape(cursor), nil),
		projectID,
	)
	secondResponse := execute(t, list, secondRequest)
	if secondResponse.Code != http.StatusOK {
		t.Fatalf("second page status=%d body=%s", secondResponse.Code, secondResponse.Body.String())
	}
	if got := captured(); got == nil || *got != want {
		t.Fatalf("repository cursor = %+v, want %+v", got, want)
	}
}

func testCursorCodec(t *testing.T, keyID, key string, ttl time.Duration) cursorCodec {
	t.Helper()
	codec, err := newCursorCodec(config.APICursorConfig{KeyID: keyID, HMACKey: key, TTL: ttl})
	if err != nil {
		t.Fatal(err)
	}
	return codec
}
