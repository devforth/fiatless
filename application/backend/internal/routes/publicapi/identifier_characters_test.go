package publicapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"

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
	}
	for name, value := range refused {
		if err := validatePlainValue(value, 255); err == nil || !strings.HasPrefix(err.Error(), "value contains") &&
			err.Error() != "value is not UTF-8" {
			t.Errorf("%s: %q = %v, want it refused for its characters", name, value, err)
		}
	}
	for _, value := range []string{"console:" + uuid.NewString(), "order-48291", "клиент-7", "顧客 42", "a.b_c~d"} {
		if err := validatePlainValue(value, 255); err != nil {
			t.Errorf("%q was refused: %v", value, err)
		}
	}

	// As a merchant sends it: the body reaches no store.
	for name, value := range refused {
		if name == "invalid UTF-8" {
			continue // a JSON decoder reads it as U+FFFD
		}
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
