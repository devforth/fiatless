package publicapi

import (
	"net/http"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// A merchant reconciles an invoice from the transaction alone, so the resource
// has to carry what moved and which asset moved. Two assets with different
// amounts, because a projection that reports only the first would satisfy a
// single-asset fixture.
func TestPublicAPITransactionCarriesOwnedAmountPerAsset(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	transactionID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	tokenAssetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	nativeAssetID := uuid.MustParse("50000000-0000-0000-0000-000000000005")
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
		ConfirmationMode: models.ConfirmationPolicyModeCount, EffectivePolicyID: uuid.New(),
		ConfirmationCalculatedAt: now, CreatedAt: now, UpdatedAt: now,
	}}

	request := pathRequest(http.MethodGet, "/api/v1/transactions/"+transactionID.String(), transactionID)
	response := execute(t, newTestHandler(store).GetTransaction, withPublicAPIPrincipal(t, request, projectID))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	document := decodeJSONDocument(t, response)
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

// An empty projection is a JSON array, never null: a merchant iterating the
// field must not have to branch on the absence of movement.
func TestPublicAPITransactionWithoutOwnedEffectsCarriesEmptyAmounts(t *testing.T) {
	projectID := uuid.New()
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
	response := execute(t, newTestHandler(store).GetTransaction, withPublicAPIPrincipal(t, request, projectID))
	document := decodeJSONDocument(t, response)
	amounts, ok := document["amounts"].([]any)
	if !ok || len(amounts) != 0 {
		t.Fatalf("transaction amounts = %#v, want an empty array", document["amounts"])
	}
}
