package publicapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

// A customer's reference, as listWallets filters by it too: 255 characters of any width, never 256.
func TestACustomerReferenceIsCountedInCharacters(t *testing.T) {
	networkID, assetID := uuid.New(), uuid.New()
	store := &fakePublicAPIStore{stored: queuedStoredResponse(uuid.New(), false)}
	handler := newTestHandler(store)
	for index, c := range []struct {
		reference string
		want      int
	}{{strings.Repeat("é", 255), http.StatusAccepted}, {strings.Repeat("\U0001F4B8", 255), http.StatusAccepted},
		{strings.Repeat("é", 256), http.StatusBadRequest}} {
		request := jsonRequest(http.MethodPost, "/api/v1/wallets",
			fmt.Sprintf(`{"network":%q,"external_id":%q,"assets":[%q]}`, networkID, c.reference, assetID), true)
		request.Header.Set("Idempotency-Key", fmt.Sprintf("wallet-characters-%d", index))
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

// A payout needs its reference, which makes a retry safe at any age; the key is optional and a sent one is checked.
func TestAPayoutNeedsItsReferenceAndTakesAKeyOptionally(t *testing.T) {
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
	send := func(key, reference string) int {
		body := fmt.Sprintf(`{"asset":%q,"amount":"1","destination":{"address":%q},`+
			`"fee_policy":"normal"%s}`, assetID, testBitcoinSignetP2WPKH, reference)
		request := jsonRequest(http.MethodPost, "/api/v1/payouts", body, false)
		if key != "" {
			request.Header.Set("Idempotency-Key", key)
		}
		return execute(t, handler.CreateWithdrawal, withPublicAPIPrincipal(t, request)).Code
	}
	for _, missing := range []string{"", `,"external_id":null`} {
		if code := send("reference-missing", missing); code != http.StatusBadRequest {
			t.Fatalf("a payout without a reference (%q) answered %d, want 400", missing, code)
		}
	}
	if code := send("reference-1", `,"external_id":"order-1"`); code != http.StatusAccepted {
		t.Fatalf("a payout with a key answered %d", code)
	}
	if code := send("", `,"external_id":"order-2"`); code != http.StatusAccepted {
		t.Fatalf("a payout without a key answered %d", code)
	}
	if code := send("payout key", `,"external_id":"order-3"`); code != http.StatusBadRequest {
		t.Fatalf("a malformed key answered %d, want 400", code)
	}
	// Hashed by the ids the request resolves to, with the default fee_policy it did not send.
	withHash, err := json.Marshal(createWithdrawalRequest{Network: networkID.String(), Asset: assetID.String(),
		Amount: "1", Destination: withdrawalDestinationRequest{Address: testBitcoinSignetP2WPKH},
		FeePolicy: "normal", ExternalID: "order-1"})
	if err != nil {
		t.Fatal(err)
	}
	claims, params := store.withdrawalClaims, store.withdrawalParams
	if len(params) != 2 || claims[0].Key != "reference-1" || claims[0].RequestHash != sha256.Sum256(withHash) ||
		claims[1].Key != "" || *params[0].ExternalID != "order-1" || *params[1].ExternalID != "order-2" {
		t.Fatalf("the store got claims %+v and references %v, %v", claims, params[0].ExternalID, params[1].ExternalID)
	}

	for _, bad := range []string{`""`, `" order-1"`, `"order\u0001"`, `"` + strings.Repeat("r", 256) + `"`, `7`} {
		if code := send("reference-bad", `,"external_id":`+bad); code != http.StatusBadRequest {
			t.Errorf("external_id %s answered %d, want 400", bad, code)
		}
	}
	if len(store.withdrawalParams) != 2 {
		t.Fatalf("a refused reference reached the store: %d calls", len(store.withdrawalParams))
	}

	// round 22b REF-2: the spec's maxLength counts characters, so 128 two-byte letters were refused as 256.
	for index, reference := range []string{strings.Repeat("é", 255), strings.Repeat("\U0001F4B8", 255)} {
		key := fmt.Sprintf("reference-characters-%d", index)
		if code := send(key, `,"external_id":"`+reference+`"`); code != http.StatusAccepted {
			t.Errorf("a reference of 255 characters (%d bytes) answered %d, want 202", len(reference), code)
		}
	}
	if code := send("reference-characters-256", `,"external_id":"`+strings.Repeat("é", 256)+`"`); code != http.StatusBadRequest {
		t.Errorf("a reference of 256 characters answered %d, want 400", code)
	}

	store.err = repositories.ErrWithdrawalExternalIDConflict
	request := jsonRequest(http.MethodPost, "/api/v1/payouts", fmt.Sprintf(`{"asset":%q,`+
		`"amount":"2","destination":{"address":%q},"fee_policy":"normal","external_id":"order-1"}`, assetID,
		testBitcoinSignetP2WPKH), true)
	request.Header.Set("Idempotency-Key", "reference-conflict")
	response := execute(t, handler.CreateWithdrawal, withPublicAPIPrincipal(t, request))
	if body := response.Body.String(); !strings.Contains(body, "external_id was already used") {
		t.Fatalf("the conflict does not name the reference: %s", body)
	}
	assertCodedError(t, response, http.StatusConflict, "resource_conflict", "public-api-test")
}
