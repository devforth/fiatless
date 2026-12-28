package publicapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// Two assets with different amounts: a projection reporting only the first would pass with one.
func TestPublicAPITransactionCarriesOwnedAmountPerAsset(t *testing.T) {
	transactionID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	tokenAssetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	nativeAssetID := uuid.MustParse("50000000-0000-0000-0000-000000000005")
	walletID := uuid.MustParse("60000000-0000-0000-0000-000000000006")
	now := time.Date(2026, time.July, 25, 10, 0, 0, 0, time.UTC)

	rate := testutil.MustParseExactAmount("1.0002")
	token := repositories.ExternalTransactionAmountRecord{
		ChainTransactionID: transactionID, ChainAssetID: tokenAssetID, Asset: "usdt",
		Amount: testutil.MustParseExactAmount("100.123456"), USDRate: &rate,
	}
	store := &fakePublicAPIStore{transaction: &repositories.ExternalTransactionRecord{
		ID: transactionID, NetworkID: networkID, Network: "ethereum", TxHash: "0x" + "ab", Types: []string{"payment"},
		State: models.ChainTransactionStateConfirmed,
		Amounts: []repositories.ExternalTransactionAmountRecord{token, {
			ChainTransactionID: transactionID, ChainAssetID: nativeAssetID, Asset: "eth",
			Amount: testutil.MustParseExactAmount("-0.000021"),
		}},
		Credits: []repositories.ExternalTransactionCreditRecord{{
			WalletID: walletID, ExternalID: "customer-7", ExternalTransactionAmountRecord: token,
		}},
		CreatedAt: now, UpdatedAt: now,
	}}

	request := pathRequest(http.MethodGet, "/api/v1/transactions/"+transactionID.String(), transactionID)
	response := execute(t, newTestHandler(store).GetTransaction, withPublicAPIPrincipal(t, request))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	assertMatchesSpec(t, "getTransaction", response.Code, response.Body.Bytes())
	document := decodeJSONDocument(t, response)
	credits, _ := json.Marshal(document["credits"])
	if want := fmt.Sprintf(`[{"amount":"100.123456","asset":"usdt","asset_id":%q,"external_id":"customer-7",`+
		`"held_payment":null,"usd_rate":"1.0002","wallet_id":%q}]`, tokenAssetID, walletID); string(credits) != want {
		t.Fatalf("transaction credits = %s, want %s", credits, want)
	}
	amounts, ok := document["amounts"].([]any)
	if !ok || len(amounts) != 2 {
		t.Fatalf("transaction amounts = %#v, want one row per moved asset", document["amounts"])
	}
	tokenRow := amounts[0].(map[string]any)
	if tokenRow["asset_id"] != tokenAssetID.String() || tokenRow["asset"] != "usdt" || tokenRow["amount"] != "100.123456" ||
		tokenRow["usd_rate"] != "1.0002" {
		t.Fatalf("token amount row = %#v, want %s usdt 100.123456 at 1.0002", tokenRow, tokenAssetID)
	}
	native := amounts[1].(map[string]any)
	if native["asset_id"] != nativeAssetID.String() || native["asset"] != "eth" || native["amount"] != "-0.000021" ||
		native["usd_rate"] != nil {
		t.Fatalf("native amount row = %#v, want %s eth -0.000021 with no rate", native, nativeAssetID)
	}
}

func TestPublicAPITransactionWithoutOwnedEffectsCarriesEmptyAmounts(t *testing.T) {
	transactionID := uuid.New()
	now := time.Date(2026, time.July, 25, 10, 0, 0, 0, time.UTC)

	store := &fakePublicAPIStore{transaction: &repositories.ExternalTransactionRecord{
		ID: transactionID, NetworkID: uuid.New(), Network: "ethereum", TxHash: "0xfeed",
		State: models.ChainTransactionStateDetected, CreatedAt: now, UpdatedAt: now,
	}}

	request := pathRequest(http.MethodGet, "/api/v1/transactions/"+transactionID.String(), transactionID)
	response := execute(t, newTestHandler(store).GetTransaction, withPublicAPIPrincipal(t, request))
	assertMatchesSpec(t, "getTransaction", response.Code, response.Body.Bytes())
	document := decodeJSONDocument(t, response)
	amounts, ok := document["amounts"].([]any)
	if !ok || len(amounts) != 0 {
		t.Fatalf("transaction amounts = %#v, want an empty array", document["amounts"])
	}
	if credits, ok := document["credits"].([]any); !ok || len(credits) != 0 {
		t.Fatalf("transaction credits = %#v, want an empty array", document["credits"])
	}
	if types, ok := document["types"].([]any); !ok || len(types) != 0 {
		t.Fatalf("transaction types = %#v, want an empty array", document["types"])
	}
}
