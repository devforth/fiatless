package publicapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"

	"github.com/google/uuid"
)

// An identifier is stored and shown back, so nothing in it may reorder or hide what a reader sees.
func TestAnIdentifierRefusesDirectionalInvisibleAndControlCharacters(t *testing.T) {
	refused := map[string]string{
		"right-to-left override": "order-\u202e1234-cba",
		"isolate":                "\u2067abc\u2069",
		"right-to-left mark":     "order\u200f-1",
		"C1 CSI":                 "x\u009b2J",
		"zero width space":       "ord\u200ber-1",
		"byte order mark":        "\ufefforder-1",
		"line separator":         "order\u20281",
		"paragraph separator":    "order\u20291",
		"C0":                     "order\x1b[2J",
		"DEL":                    "order\x7f",
		"invalid UTF-8":          "order-\xff",
		"replacement character":  "order-\ufffd",
	}
	for name, value := range refused {
		if err := routes.PlainValue(value, 255); err == nil || !strings.HasPrefix(err.Error(), "value contains") &&
			err.Error() != "value is not UTF-8" {
			t.Errorf("%s: %q = %v, want it refused for its characters", name, value, err)
		}
	}
	for _, value := range []string{"console:" + uuid.NewString(), "order-48291", "клиент-7", "顧客 42", "a.b_c~d"} {
		if err := routes.PlainValue(value, 255); err != nil {
			t.Errorf("%q was refused: %v", value, err)
		}
	}

	// As a merchant sends it: the body reaches no store.
	for name, value := range refused {
		store := &fakePublicAPIStore{stored: repositories.StoredCommandResponse{StatusCode: http.StatusAccepted,
			Body: []byte(`{}`)}}
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		body := `{"network":"30000000-0000-0000-0000-000000000003","external_id":` + string(encoded) +
			`,"assets":["40000000-0000-0000-0000-000000000004"]}`
		request := httptest.NewRequest(http.MethodPost, "/api/v1/wallets", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", "f26-"+uuid.NewString())
		response := execute(t, newTestHandler(store).CreateWallet, withPublicAPIPrincipal(t, request))
		if response.Code != http.StatusBadRequest || len(store.walletParams) != 0 {
			t.Errorf("createWallet with %s = %d, stored %d, want 400 and nothing stored", name, response.Code,
				len(store.walletParams))
		}
	}
	// In a filter: an escaped byte that is no UTF-8 is a 400, not a database error.
	store := &fakePublicAPIStore{}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/wallets?external_id=order-%FF", nil)
	if response := execute(t, newTestHandler(store).ListWallets, withPublicAPIPrincipal(t, request)); response.Code !=
		http.StatusBadRequest || len(store.calls) != 0 {
		t.Fatalf("external_id=order-%%FF = %d with store calls %v, want 400", response.Code, store.calls)
	}
}

// A JSON decoder reads a byte that is no UTF-8, and a lone surrogate escape, as U+FFFD with no error: two such
// references would replay one wallet or one payout. Each form is refused at creation.
func TestAReferenceTheDecoderWouldReplaceIsRefusedAtCreation(t *testing.T) {
	for name, reference := range map[string]string{"a byte that is no UTF-8": "caf\xe9", "a lone surrogate": `caf\udce9`} {
		store := &fakePublicAPIStore{withdrawalDescriptor: repositories.WithdrawalDestinationDescriptor{
			ChainCode: "bitcoin", Network: models.BlockchainNetwork(models.BitcoinSignet), AssetStandard: models.AssetStandardNative,
		}}
		handler := newTestHandler(store)
		wallet := `{"network":"30000000-0000-0000-0000-000000000003","external_id":"` + reference + `"}`
		assertFieldError(t, "createWallet", execute(t, handler.CreateWallet, withPublicAPIPrincipal(t,
			jsonRequest(http.MethodPost, "/api/v1/wallets", wallet, true))), http.StatusBadRequest, "invalid_request",
			"external_id")
		payout := fmt.Sprintf(`{"asset":%q,"amount":"1","destination":{"address":%q},"external_id":"%s"}`,
			uuid.NewString(), testBitcoinSignetP2WPKH, reference)
		assertFieldError(t, "createPayout", postPayout(t, handler, payout), http.StatusBadRequest, "invalid_request",
			"external_id")
		if len(store.walletParams) != 0 || len(store.withdrawalParams) != 0 {
			t.Errorf("%s: stored %d wallets and %d payouts, want none", name, len(store.walletParams),
				len(store.withdrawalParams))
		}
	}
}
