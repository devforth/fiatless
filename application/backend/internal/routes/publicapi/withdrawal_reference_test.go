package publicapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

// A customer's reference, as listWallets filters by it too: 255 characters of any width, never 256.
func TestACustomerReferenceIsCountedInCharacters(t *testing.T) {
	networkID := uuid.New()
	store := &fakePublicAPIStore{stored: queuedStoredResponse(uuid.New(), false)}
	handler := newTestHandler(store)
	for _, c := range []struct {
		reference string
		want      int
	}{{strings.Repeat("é", 255), http.StatusAccepted}, {strings.Repeat("\U0001F4B8", 255), http.StatusAccepted},
		{strings.Repeat("é", 256), http.StatusBadRequest}} {
		request := jsonRequest(http.MethodPost, "/api/v1/wallets",
			fmt.Sprintf(`{"network":%q,"external_id":%q}`, networkID, c.reference))
		if code := execute(t, handler.CreateWallet, withPublicAPIPrincipal(t, request)).Code; code != c.want {
			t.Errorf("createWallet with %d characters (%d bytes) answered %d, want %d",
				len([]rune(c.reference)), len(c.reference), code, c.want)
		}
		list := httptest.NewRequest(http.MethodGet, "/api/v1/wallets?external_id="+url.QueryEscape(c.reference), nil)
		if code := execute(t, handler.ListWallets, withPublicAPIPrincipal(t, list)).Code; code != map[int]int{
			http.StatusAccepted: http.StatusOK, http.StatusBadRequest: http.StatusBadRequest}[c.want] {
			t.Errorf("listWallets by %d characters answered %d", len([]rune(c.reference)), code)
		}
	}
}

// A payout needs its reference, the one retry key; an Idempotency-Key header is ignored like any other unknown one.
func TestAPayoutNeedsItsReferenceAndIgnoresAKeyHeader(t *testing.T) {
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000001")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	store := &fakePublicAPIStore{
		stored: queuedStoredResponse(uuid.MustParse("20000000-0000-0000-0000-000000000002"), false),
		withdrawalDescriptor: repositories.WithdrawalDestinationDescriptor{
			NetworkID: networkID, ChainCode: "bitcoin", Network: models.BlockchainNetwork(models.BitcoinSignet),
			AssetStandard: models.AssetStandardNative,
		},
	}
	handler := newTestHandler(store)
	send := func(reference string, keys ...string) int {
		body := fmt.Sprintf(`{"asset":%q,"amount":"1","destination":{"address":%q},`+
			`"fee_policy":"normal"%s}`, assetID, testBitcoinSignetP2WPKH, reference)
		request := jsonRequest(http.MethodPost, "/api/v1/payouts", body)
		request.Header["Idempotency-Key"] = keys
		return execute(t, handler.CreateWithdrawal, withPublicAPIPrincipal(t, request)).Code
	}
	for _, missing := range []string{"", `,"external_id":null`} {
		if code := send(missing); code != http.StatusBadRequest {
			t.Fatalf("a payout without a reference (%q) answered %d, want 400", missing, code)
		}
	}
	// None, one, one that was malformed as a key, and two.
	for _, keys := range [][]string{nil, {"key-1"}, {"payout ☃ key"}, {"key-1", "key-2"}} {
		if code := send(`,"external_id":"order-1"`, keys...); code != http.StatusAccepted {
			t.Fatalf("a payout with Idempotency-Key %q answered %d", keys, code)
		}
	}
	if params := store.withdrawalParams; len(params) != 4 || *params[0].ExternalID != "order-1" ||
		!reflect.DeepEqual(params[0], params[1]) || !reflect.DeepEqual(params[0], params[2]) ||
		!reflect.DeepEqual(params[0], params[3]) {
		t.Fatalf("the header changed what reached the store: %+v", params)
	}
	for _, bad := range []string{`""`, `" order-1"`, `"order\u0001"`, `"` + strings.Repeat("r", 256) + `"`, `7`} {
		if code := send(`,"external_id":` + bad); code != http.StatusBadRequest {
			t.Errorf("external_id %s answered %d, want 400", bad, code)
		}
	}
	if len(store.withdrawalParams) != 4 {
		t.Fatalf("a refused reference reached the store: %d calls", len(store.withdrawalParams))
	}

	// The spec's maxLength counts characters, so 128 two-byte letters were refused as 256.
	for _, reference := range []string{strings.Repeat("é", 255), strings.Repeat("\U0001F4B8", 255)} {
		if code := send(`,"external_id":"` + reference + `"`); code != http.StatusAccepted {
			t.Errorf("a reference of 255 characters (%d bytes) answered %d, want 202", len(reference), code)
		}
	}
	if code := send(`,"external_id":"` + strings.Repeat("é", 256) + `"`); code != http.StatusBadRequest {
		t.Errorf("a reference of 256 characters answered %d, want 400", code)
	}

	store.err = repositories.ErrWithdrawalExternalIDConflict
	request := jsonRequest(http.MethodPost, "/api/v1/payouts", fmt.Sprintf(`{"asset":%q,`+
		`"amount":"2","destination":{"address":%q},"fee_policy":"normal","external_id":"order-1"}`, assetID,
		testBitcoinSignetP2WPKH))
	response := execute(t, handler.CreateWithdrawal, withPublicAPIPrincipal(t, request))
	if body := response.Body.String(); !strings.Contains(body, "external_id was already used") {
		t.Fatalf("the conflict does not name the reference: %s", body)
	}
	assertCodedError(t, response, http.StatusConflict, "resource_conflict", "public-api-test")
}
