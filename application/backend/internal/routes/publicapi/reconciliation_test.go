package publicapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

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

	store := &fakePublicAPIStore{transaction: &repositories.ExternalTransactionRecord{
		ID: transactionID, NetworkID: networkID, TxHash: "0x" + "ab",
		Sources: []models.ProjectTransactionSource{models.ProjectTransactionSourceDeposit},
		State:   models.ChainTransactionStateConfirmed,
		Amounts: []repositories.ExternalTransactionAmountRecord{
			{
				ChainTransactionID: transactionID, ChainAssetID: tokenAssetID,
				Amount: testutil.MustParseExactAmount("100.123456"),
			},
			{
				ChainTransactionID: transactionID, ChainAssetID: nativeAssetID,
				Amount: testutil.MustParseExactAmount("-0.000021"),
			},
		},
		Wallets: []repositories.ExternalTransactionWalletRecord{{
			WalletID: walletID, ExternalID: "customer-7",
			Amounts: []repositories.ExternalTransactionAmountRecord{
				{ChainTransactionID: transactionID, ChainAssetID: tokenAssetID, Amount: testutil.MustParseExactAmount("100.123456")},
			},
		}},
		ConfirmationMode: models.ConfirmationPolicyModeCount, EffectivePolicyID: uuid.New(), EffectivePolicyVersion: 1,
		ConfirmationCalculatedAt: now, CreatedAt: now, UpdatedAt: now,
	}}

	request := pathRequest(http.MethodGet, "/api/v1/transactions/"+transactionID.String(), transactionID)
	response := execute(t, newTestHandler(store).GetTransaction, withPublicAPIPrincipal(t, request))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	assertMatchesSpec(t, "getTransaction", response.Code, response.Body.Bytes())
	document := decodeJSONDocument(t, response)
	wallets, _ := json.Marshal(document["wallets"])
	if want := fmt.Sprintf(`[{"amounts":[{"amount":"100.123456","asset_id":%q}],"external_id":"customer-7","wallet_id":%q}]`,
		tokenAssetID, walletID); string(wallets) != want {
		t.Fatalf("transaction wallets = %s, want %s", wallets, want)
	}
	amounts, ok := document["amounts"].([]any)
	if !ok || len(amounts) != 2 {
		t.Fatalf("transaction amounts = %#v, want one row per moved asset", document["amounts"])
	}
	token := amounts[0].(map[string]any)
	if token["asset_id"] != tokenAssetID.String() || token["amount"] != "100.123456" {
		t.Fatalf("token amount row = %#v, want %s/100.123456", token, tokenAssetID)
	}
	native := amounts[1].(map[string]any)
	if native["asset_id"] != nativeAssetID.String() || native["amount"] != "-0.000021" {
		t.Fatalf("native amount row = %#v, want %s/-0.000021", native, nativeAssetID)
	}
}

func TestPublicAPITransactionWithoutOwnedEffectsCarriesEmptyAmounts(t *testing.T) {
	transactionID := uuid.New()
	now := time.Date(2026, time.July, 25, 10, 0, 0, 0, time.UTC)

	store := &fakePublicAPIStore{transaction: &repositories.ExternalTransactionRecord{
		ID: transactionID, NetworkID: uuid.New(), TxHash: "0xfeed",
		Sources:          []models.ProjectTransactionSource{models.ProjectTransactionSourceManual},
		State:            models.ChainTransactionStateDetected,
		ConfirmationMode: models.ConfirmationPolicyModeCount, EffectivePolicyID: uuid.New(),
		ConfirmationCalculatedAt: now, CreatedAt: now, UpdatedAt: now,
	}}

	request := pathRequest(http.MethodGet, "/api/v1/transactions/"+transactionID.String(), transactionID)
	response := execute(t, newTestHandler(store).GetTransaction, withPublicAPIPrincipal(t, request))
	document := decodeJSONDocument(t, response)
	amounts, ok := document["amounts"].([]any)
	if !ok || len(amounts) != 0 {
		t.Fatalf("transaction amounts = %#v, want an empty array", document["amounts"])
	}
	if wallets, ok := document["wallets"].([]any); !ok || len(wallets) != 0 {
		t.Fatalf("transaction wallets = %#v, want an empty array", document["wallets"])
	}
}
