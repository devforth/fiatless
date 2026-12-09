package publicapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

func TestPublicAPIWithdrawalReorgOverlayReadsReorged(t *testing.T) {
	withdrawalID := uuid.New()
	now := time.Date(2026, time.July, 18, 10, 0, 0, 0, time.UTC)
	store := &fakePublicAPIStore{withdrawal: &repositories.WithdrawalRecord{
		ID: withdrawalID, NetworkID: uuid.New(), Network: "bitcoin", AssetID: uuid.New(), Asset: "btc",
		Amount: testutil.MustParseExactAmount("1"), DestinationAddress: testBitcoinSignetP2WPKH,
		FeePolicy: "normal", Status: models.WithdrawalStatusConfirmed,
		EffectiveStatus: "reorged",
		CreatedAt:       now, UpdatedAt: now,
	}}

	request := pathRequest(http.MethodGet, "/api/v1/payouts/"+withdrawalID.String(), withdrawalID)
	response := execute(t, newTestHandler(store).GetWithdrawal, withPublicAPIPrincipal(t, request))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	assertMatchesSpec(t, "getPayout", response.Code, response.Body.Bytes())
	document := decodeJSONDocument(t, response)
	if _, settled := document["last_settled_status"]; document["status"] != "reorged" || settled {
		t.Fatalf("withdrawal reorg status overlay = %#v", document)
	}
	for _, forbidden := range []string{"case_id", "reason", "signed_bytes", "signed_transaction"} {
		if _, exposed := document[forbidden]; exposed {
			t.Fatalf("withdrawal exposed internal field %q: %#v", forbidden, document)
		}
	}
}

func TestPublicAPIFrozenBalanceIsTransparentButNotSpendable(t *testing.T) {
	networkID := uuid.New()
	assetID := uuid.New()
	store := &fakePublicAPIStore{balances: []repositories.ExternalLedgerBalanceRecord{{
		NetworkID: networkID, ChainAssetID: assetID,
		Confirmed: testutil.MustParseExactAmount("123.456"),
		Held:      testutil.MustParseExactAmount("23.456"),
		Available: testutil.MustParseExactAmount("0"),
		Spendable: false,
	}}}

	request := httptest.NewRequest(http.MethodGet, "/api/v1/balances?network="+networkID.String(), nil)
	response := execute(t, newTestHandler(store).ListBalances, withPublicAPIPrincipal(t, request))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	document := decodeJSONDocument(t, response)
	balances := document["data"].([]any)
	balance := balances[0].(map[string]any)
	if balance["confirmed"] != "123.456" || balance["held"] != "23.456" ||
		balance["available"] != "0" || balance["spendable"] != false {
		t.Fatalf("frozen balance projection = %#v", balance)
	}
}
