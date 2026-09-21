package publicapi

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/repositories"

	"github.com/google/uuid"
)

type listFlow struct {
	name     string
	target   string
	store    *fakePublicAPIStore
	list     func(*Handler) apiHandler
	query    func(*fakePublicAPIStore) (*repositories.PageCursor, int)
	kept     uuid.UUID
	keptTime time.Time
}

// Each flow builds its own query, so a mistake in one is invisible in the
// others; the shared helper covers only networks and webhook endpoints.
func listFlows(newer, older uuid.UUID, newerAt, olderAt time.Time) []listFlow {
	return []listFlow{
		{
			name:   "networks",
			target: "/api/v1/networks",
			store: &fakePublicAPIStore{networks: []repositories.ExternalNetworkRecord{
				{ID: newer, CreatedAt: newerAt},
				{ID: older, CreatedAt: olderAt},
			}},
			list: func(h *Handler) apiHandler { return h.ListNetworks },
			query: func(s *fakePublicAPIStore) (*repositories.PageCursor, int) {
				return s.networkQuery.Cursor, s.networkQuery.Limit
			},
			kept: newer, keptTime: newerAt,
		},
		{
			name:   "assets",
			target: "/api/v1/assets",
			store: &fakePublicAPIStore{assets: []repositories.ExternalAssetRecord{
				{ID: newer, State: models.ChainAssetStateActive, CreatedAt: newerAt},
				{ID: older, State: models.ChainAssetStateActive, CreatedAt: olderAt},
			}},
			list: func(h *Handler) apiHandler { return h.ListAssets },
			query: func(s *fakePublicAPIStore) (*repositories.PageCursor, int) {
				return s.assetQuery.Cursor, s.assetQuery.Limit
			},
			kept: newer, keptTime: newerAt,
		},
		{
			name:   "wallets",
			target: "/api/v1/wallets",
			store: &fakePublicAPIStore{wallets: []repositories.DepositWalletRecord{
				{ID: newer, CreatedAt: newerAt},
				{ID: older, CreatedAt: olderAt},
			}},
			list: func(h *Handler) apiHandler { return h.ListWallets },
			query: func(s *fakePublicAPIStore) (*repositories.PageCursor, int) {
				return s.walletQuery.Cursor, s.walletQuery.Limit
			},
			kept: newer, keptTime: newerAt,
		},
		{
			name:   "transactions",
			target: "/api/v1/transactions",
			store: &fakePublicAPIStore{transactions: []repositories.ExternalTransactionRecord{
				{ID: newer, CreatedAt: newerAt},
				{ID: older, CreatedAt: olderAt},
			}},
			list: func(h *Handler) apiHandler { return h.ListTransactions },
			query: func(s *fakePublicAPIStore) (*repositories.PageCursor, int) {
				return s.transactionQuery.Cursor, s.transactionQuery.Limit
			},
			kept: newer, keptTime: newerAt,
		},
	}
}

// One page must ask the store for one record past the limit (without it
// has_more is a guess), trim that record, and hand back the position of the
// last row it kept — not the one it dropped, which would skip a row on the
// next page.
func TestEveryListFlowBoundsItsPageAndPointsAtTheLastKeptRow(t *testing.T) {
	now := time.Date(2026, time.July, 25, 15, 0, 0, 0, time.UTC)
	newer := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	older := uuid.MustParse("20000000-0000-0000-0000-000000000001")
	newerAt, olderAt := now.Add(-time.Hour), now.Add(-2*time.Hour).Add(137*time.Nanosecond)

	for _, flow := range listFlows(newer, older, newerAt, olderAt) {
		t.Run(flow.name, func(t *testing.T) {
			handler := NewHandler(flow.store, testWebhookConfig)
			handler.now = func() time.Time { return now }

			response := execute(t, flow.list(handler), withPublicAPIPrincipal(
				t, httptest.NewRequest(http.MethodGet, flow.target+"?limit=1", nil)))
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			if _, limit := flow.query(flow.store); limit != 2 {
				t.Fatalf("store asked for %d records, want limit+1 = 2", limit)
			}

			document := decodeJSONDocument(t, response)
			if data, ok := document["data"].([]any); !ok || len(data) != 1 {
				t.Fatalf("data = %#v, want exactly the 1 requested record", document["data"])
			}
			page := document["page"].(map[string]any)
			if page["has_more"] != true {
				t.Fatalf("page = %#v, want has_more true", page)
			}
			cursor, ok := page["next_cursor"].(string)
			if !ok || cursor == "" {
				t.Fatalf("next_cursor = %#v", page["next_cursor"])
			}

			decoded, err := decodePageCursor(cursor)
			if err != nil {
				t.Fatalf("decode next_cursor: %v", err)
			}
			want := repositories.PageCursor{CreatedAt: flow.keptTime.UTC(), ID: flow.kept}
			if decoded != want {
				t.Fatalf("next position = %+v, want the last KEPT row %+v", decoded, want)
			}

			// The second request must carry that position into the store.
			second := execute(t, flow.list(handler), withPublicAPIPrincipal(
				t,
				httptest.NewRequest(http.MethodGet, flow.target+"?limit=1&cursor="+url.QueryEscape(cursor), nil),
			))
			if second.Code != http.StatusOK {
				t.Fatalf("second page status=%d body=%s", second.Code, second.Body.String())
			}
			got, _ := flow.query(flow.store)
			if got == nil || *got != want {
				t.Fatalf("repository cursor = %+v, want %+v", got, want)
			}
		})
	}
}

// Nanosecond precision has to survive the round trip: a position truncated to
// the second re-serves every row that shares that second.
func TestACursorSurvivesTheRoundTripExactly(t *testing.T) {
	want := repositories.PageCursor{
		CreatedAt: time.Date(2026, time.July, 25, 15, 0, 0, 113847231, time.UTC),
		ID:        uuid.MustParse("3f2a91c4-77de-4f0b-9a12-8e5c0d4b6a31"),
	}
	decoded, err := decodePageCursor(encodePageCursor(want))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded != want {
		t.Fatalf("round trip = %+v, want %+v", decoded, want)
	}
}

// A cursor is not a credential, but it is still caller input: every malformed
// shape must be refused before it reaches the store.
func TestAMalformedCursorIsRefusedBeforeTheStore(t *testing.T) {
	// Nanoseconds make this 67 bytes, so the padded encoding below really does
	// carry "="; at a length that is a multiple of three the two encodings are
	// identical and the padded case would silently test nothing.
	position := "2026-07-25T15:00:00.113847231Z|3f2a91c4-77de-4f0b-9a12-8e5c0d4b6a31"
	encode := func(raw string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(raw))
	}
	padded := base64.URLEncoding.EncodeToString([]byte(position))
	if !strings.Contains(padded, "=") {
		t.Fatalf("fixture is vacuous: %q carries no padding", padded)
	}
	for _, test := range []struct {
		name  string
		value string
	}{
		{name: "empty", value: ""},
		{name: "not base64url", value: "!!!not base64!!!"},
		{name: "padded base64", value: padded},
		{name: "no separator", value: encode("2026-07-25T15:00:00Z3f2a91c4-77de-4f0b-9a12-8e5c0d4b6a31")},
		{name: "unparseable time", value: encode("yesterday|3f2a91c4-77de-4f0b-9a12-8e5c0d4b6a31")},
		{name: "unparseable uuid", value: encode("2026-07-25T15:00:00Z|not-a-uuid")},
		{name: "nil uuid", value: encode("2026-07-25T15:00:00Z|00000000-0000-0000-0000-000000000000")},
		{name: "over the length bound", value: encode(position + strings.Repeat("x", 200))},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := decodePageCursor(test.value); err == nil {
				t.Fatal("decoded a malformed cursor")
			}
			store := &fakePublicAPIStore{}
			handler := NewHandler(store, testWebhookConfig)
			request := httptest.NewRequest(
				http.MethodGet, "/api/v1/networks?cursor="+url.QueryEscape(test.value), nil)
			response := execute(t, handler.ListNetworks, withPublicAPIPrincipal(
				t, request))
			// The empty value is dropped by validateQuery as an empty parameter;
			// either way the answer is 400 and the store was never called.
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s, want 400", response.Code, response.Body.String())
			}
			if len(store.calls) != 0 {
				t.Fatalf("store was called %d times for a malformed cursor", len(store.calls))
			}
		})
	}
}

// An answer the bound did not truncate must not offer a next page, or a
// draining caller loops forever.
func TestAListShorterThanItsLimitOffersNoNextPage(t *testing.T) {
	store := &fakePublicAPIStore{networks: []repositories.ExternalNetworkRecord{
		{ID: uuid.MustParse("20000000-0000-0000-0000-000000000002"), CreatedAt: time.Unix(1, 0).UTC()},
	}}
	handler := NewHandler(store, testWebhookConfig)
	response := execute(t, handler.ListNetworks, withPublicAPIPrincipal(
		t,
		httptest.NewRequest(http.MethodGet, "/api/v1/networks?limit=50", nil),
	))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	page := decodeJSONDocument(t, response)["page"].(map[string]any)
	if page["has_more"] != false || page["next_cursor"] != nil {
		t.Fatalf("page = %#v, want has_more false and a null next_cursor", page)
	}
}
