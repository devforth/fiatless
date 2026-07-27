package publicapi

import (
	"net/http"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"

	"github.com/google/uuid"
)

func TestPublicAPIWithdrawalReorgOverlayPreservesSettledStatus(t *testing.T) {
	projectID := uuid.New()
	withdrawalID := uuid.New()
	now := time.Date(2026, time.July, 18, 10, 0, 0, 0, time.UTC)
	store := &fakePublicAPIStore{withdrawal: &repositories.WithdrawalRecord{
		ID: withdrawalID, ProjectID: projectID, NetworkID: uuid.New(), AssetID: uuid.New(),
		Amount: ledger.MustParseExactAmount("1"), Status: models.WithdrawalStatusConfirmed,
		EffectiveStatus: "operator_attention", LastSettledStatus: models.WithdrawalStatusConfirmed,
		CreatedAt: now, UpdatedAt: now,
	}}

	request := pathRequest(http.MethodGet, "/api/v1/withdrawals/"+withdrawalID.String(), withdrawalID)
	response := execute(t, newTestHandler(store).GetWithdrawal, withPublicAPIPrincipal(t, request, projectID))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	document := decodeJSONDocument(t, response)
	if document["status"] != "operator_attention" || document["last_settled_status"] != "confirmed" {
		t.Fatalf("withdrawal reorg status overlay = %#v", document)
	}
	for _, forbidden := range []string{"case_id", "reason", "signed_bytes", "signed_transaction"} {
		if _, exposed := document[forbidden]; exposed {
			t.Fatalf("withdrawal exposed internal field %q: %#v", forbidden, document)
		}
	}
}

func TestPublicAPIFrozenBalanceIsTransparentButNotSpendable(t *testing.T) {
	projectID := uuid.New()
	walletID := uuid.New()
	networkID := uuid.New()
	assetID := uuid.New()
	store := &fakePublicAPIStore{balances: []repositories.ExternalWalletBalanceRecord{{
		NetworkID: networkID, ChainAssetID: assetID,
		Confirmed: ledger.MustParseExactAmount("123.456"),
		Held:      ledger.MustParseExactAmount("23.456"),
		Available: ledger.MustParseExactAmount("0"),
		Spendable: false,
	}}}

	request := pathRequest(http.MethodGet, "/api/v1/wallets/"+walletID.String()+"/balances", walletID)
	response := execute(t, newTestHandler(store).GetWalletBalances, withPublicAPIPrincipal(t, request, projectID))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	document := decodeJSONDocument(t, response)
	balances := document["balances"].([]any)
	balance := balances[0].(map[string]any)
	if balance["confirmed"] != "123.456" || balance["held"] != "23.456" ||
		balance["available"] != "0" || balance["spendable"] != false {
		t.Fatalf("frozen balance projection = %#v", balance)
	}
}
