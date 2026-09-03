package publicapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/config"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/reqctx"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
)

const (
	testBitcoinSignetP2WPKH = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	testSolanaPublicKey     = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
)

type publicAPICall struct {
	method    string
	projectID uuid.UUID
}

type fakePublicAPIStore struct {
	err error

	calls []publicAPICall

	networks                []repositories.ExternalNetworkRecord
	assets                  []repositories.ExternalAssetRecord
	wallets                 []repositories.DepositWalletRecord
	balances                []repositories.ExternalProjectBalanceRecord
	balanceNetworkIDs       []uuid.UUID
	transactions            []repositories.ExternalTransactionRecord
	wallet                  *repositories.DepositWalletRecord
	transaction             *repositories.ExternalTransactionRecord
	withdrawal              *repositories.WithdrawalRecord
	stored                  repositories.StoredCommandResponse
	withdrawalDescriptor    repositories.WithdrawalDestinationDescriptor
	withdrawalDescriptorErr error

	webhookEndpoint    repositories.WebhookEndpointRecord
	webhookEndpoints   []repositories.WebhookEndpointRecord
	webhookCreated     bool
	webhookQuery       repositories.WebhookEndpointListQuery
	webhookIDs         []uuid.UUID
	webhookReasonCodes []string
	webhookParams      []repositories.RegisterWebhookEndpointParams

	webhookDelivery   repositories.WebhookDeliveryRecord
	webhookDeliveries []repositories.WebhookDeliveryRecord
	deliveryQuery     repositories.WebhookDeliveryListQuery
	replayCreated     bool
	replayRequestedBy []string

	networkQuery     repositories.NetworkListQuery
	assetQuery       repositories.AssetListQuery
	walletQuery      repositories.DepositWalletListQuery
	transactionQuery repositories.TransactionListQuery
	walletIDs        []uuid.UUID
	transactionIDs   []uuid.UUID
	withdrawalIDs    []uuid.UUID
	walletClaims     []repositories.IdempotencyClaim
	withdrawalClaims []repositories.IdempotencyClaim
	walletParams     []repositories.CreateDepositWalletParams
	withdrawalParams []repositories.CreateWithdrawalParams
}

func (s *fakePublicAPIStore) record(method string, projectID uuid.UUID) {
	s.calls = append(s.calls, publicAPICall{method: method, projectID: projectID})
}

func (s *fakePublicAPIStore) ListNetworks(_ context.Context, projectID uuid.UUID, query repositories.NetworkListQuery) ([]repositories.ExternalNetworkRecord, error) {
	s.record("ListNetworks", projectID)
	s.networkQuery = query
	return s.networks, s.err
}

func (s *fakePublicAPIStore) ListAssets(_ context.Context, projectID uuid.UUID, query repositories.AssetListQuery) ([]repositories.ExternalAssetRecord, error) {
	s.record("ListAssets", projectID)
	s.assetQuery = query
	return s.assets, s.err
}

func (s *fakePublicAPIStore) CreateQueuedDepositWallet(_ context.Context, projectID uuid.UUID, claim repositories.IdempotencyClaim, params repositories.CreateDepositWalletParams) (repositories.StoredCommandResponse, error) {
	s.record("CreateQueuedDepositWallet", projectID)
	s.walletClaims = append(s.walletClaims, claim)
	s.walletParams = append(s.walletParams, params)
	return s.stored, s.err
}

func (s *fakePublicAPIStore) GetDepositWallet(_ context.Context, projectID, id uuid.UUID) (*repositories.DepositWalletRecord, error) {
	s.record("GetDepositWallet", projectID)
	s.walletIDs = append(s.walletIDs, id)
	return s.wallet, s.err
}

func (s *fakePublicAPIStore) GetProjectBalances(_ context.Context, projectID, networkID uuid.UUID) ([]repositories.ExternalProjectBalanceRecord, error) {
	s.record("GetProjectBalances", projectID)
	s.balanceNetworkIDs = append(s.balanceNetworkIDs, networkID)
	return s.balances, s.err
}

func (s *fakePublicAPIStore) ListDepositWallets(_ context.Context, projectID uuid.UUID, query repositories.DepositWalletListQuery) ([]repositories.DepositWalletRecord, error) {
	s.record("ListDepositWallets", projectID)
	s.walletQuery = query
	return s.wallets, s.err
}

func (s *fakePublicAPIStore) ListTransactions(_ context.Context, projectID uuid.UUID, query repositories.TransactionListQuery) ([]repositories.ExternalTransactionRecord, error) {
	s.record("ListTransactions", projectID)
	s.transactionQuery = query
	return s.transactions, s.err
}

func (s *fakePublicAPIStore) GetTransaction(_ context.Context, projectID, id uuid.UUID) (*repositories.ExternalTransactionRecord, error) {
	s.record("GetTransaction", projectID)
	s.transactionIDs = append(s.transactionIDs, id)
	return s.transaction, s.err
}

func (s *fakePublicAPIStore) CreateQueuedWithdrawal(_ context.Context, projectID uuid.UUID, claim repositories.IdempotencyClaim, params repositories.CreateWithdrawalParams) (repositories.StoredCommandResponse, error) {
	s.record("CreateQueuedWithdrawal", projectID)
	s.withdrawalClaims = append(s.withdrawalClaims, claim)
	s.withdrawalParams = append(s.withdrawalParams, params)
	return s.stored, s.err
}

func (s *fakePublicAPIStore) GetWithdrawalDestinationDescriptor(_ context.Context, projectID, _ uuid.UUID) (repositories.WithdrawalDestinationDescriptor, error) {
	s.record("GetWithdrawalDestinationDescriptor", projectID)
	if s.withdrawalDescriptorErr != nil {
		return repositories.WithdrawalDestinationDescriptor{}, s.withdrawalDescriptorErr
	}
	return s.withdrawalDescriptor, nil
}

func (s *fakePublicAPIStore) GetWithdrawal(_ context.Context, projectID, id uuid.UUID) (*repositories.WithdrawalRecord, error) {
	s.record("GetWithdrawal", projectID)
	s.withdrawalIDs = append(s.withdrawalIDs, id)
	return s.withdrawal, s.err
}

func (s *fakePublicAPIStore) RegisterWebhookEndpoint(_ context.Context, projectID uuid.UUID, params repositories.RegisterWebhookEndpointParams) (repositories.WebhookEndpointRecord, bool, error) {
	s.record("RegisterWebhookEndpoint", projectID)
	s.webhookParams = append(s.webhookParams, params)
	return s.webhookEndpoint, s.webhookCreated, s.err
}

func (s *fakePublicAPIStore) ListWebhookEndpoints(_ context.Context, projectID uuid.UUID, query repositories.WebhookEndpointListQuery) ([]repositories.WebhookEndpointRecord, error) {
	s.record("ListWebhookEndpoints", projectID)
	s.webhookQuery = query
	return s.webhookEndpoints, s.err
}

func (s *fakePublicAPIStore) DisableWebhookEndpoint(_ context.Context, projectID, id uuid.UUID, reasonCode string) (repositories.WebhookEndpointRecord, error) {
	s.record("DisableWebhookEndpoint", projectID)
	s.webhookIDs = append(s.webhookIDs, id)
	s.webhookReasonCodes = append(s.webhookReasonCodes, reasonCode)
	return s.webhookEndpoint, s.err
}

func (s *fakePublicAPIStore) RotateWebhookEndpointSecret(_ context.Context, projectID, id uuid.UUID) (repositories.WebhookEndpointRecord, error) {
	s.record("RotateWebhookEndpointSecret", projectID)
	s.webhookIDs = append(s.webhookIDs, id)
	return s.webhookEndpoint, s.err
}

func (s *fakePublicAPIStore) ListWebhookDeliveries(_ context.Context, projectID uuid.UUID, query repositories.WebhookDeliveryListQuery) ([]repositories.WebhookDeliveryRecord, error) {
	s.record("ListWebhookDeliveries", projectID)
	s.deliveryQuery = query
	return s.webhookDeliveries, s.err
}

func (s *fakePublicAPIStore) ReplayWebhookDelivery(_ context.Context, projectID, id uuid.UUID, requestedBy string) (repositories.WebhookDeliveryRecord, bool, error) {
	s.record("ReplayWebhookDelivery", projectID)
	s.webhookIDs = append(s.webhookIDs, id)
	s.replayRequestedBy = append(s.replayRequestedBy, requestedBy)
	return s.webhookDelivery, s.replayCreated, s.err
}

func TestPublicAPIRegisterMountsOnlyApprovedSlice(t *testing.T) {
	router := mux.NewRouter()
	newTestHandler(&fakePublicAPIStore{}).Register(router)

	got := make(map[string]struct{})
	if err := router.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		template, err := route.GetPathTemplate()
		if err != nil {
			return err
		}
		methods, err := route.GetMethods()
		if err != nil {
			return err
		}
		for _, method := range methods {
			got[method+" "+template] = struct{}{}
		}
		return nil
	}); err != nil {
		t.Fatalf("walk public API routes: %v", err)
	}
	want := map[string]struct{}{
		"GET /api/v1/networks":          {},
		"GET /api/v1/assets":            {},
		"POST /api/v1/wallets":          {},
		"GET /api/v1/wallets":           {},
		"GET /api/v1/wallets/{id}":      {},
		"GET /api/v1/balances":          {},
		"GET /api/v1/transactions":      {},
		"GET /api/v1/transactions/{id}": {},
		"POST /api/v1/withdrawals":      {},
		"GET /api/v1/withdrawals/{id}":  {},

		"POST /api/v1/webhook-endpoints":                    {},
		"GET /api/v1/webhook-endpoints":                     {},
		"POST /api/v1/webhook-endpoints/{id}/disable":       {},
		"POST /api/v1/webhook-endpoints/{id}/rotate-secret": {},
		"GET /api/v1/webhook-deliveries":                    {},
		"POST /api/v1/webhook-deliveries/{id}/replay":       {},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("registered routes = %#v, want %#v", got, want)
	}
}

func TestPublicAPIUsesAuthenticatedProjectForEveryStoreCall(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	resourceID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	now := time.Date(2026, time.July, 12, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		methodName string
		preMethod  string
		handler    func(*Handler) apiHandler
		request    func() *http.Request
		wantStatus int
	}{
		{name: "networks", methodName: "ListNetworks", handler: func(h *Handler) apiHandler { return h.ListNetworks }, request: func() *http.Request { return httptest.NewRequest(http.MethodGet, "/api/v1/networks", nil) }, wantStatus: http.StatusOK},
		{name: "assets", methodName: "ListAssets", handler: func(h *Handler) apiHandler { return h.ListAssets }, request: func() *http.Request { return httptest.NewRequest(http.MethodGet, "/api/v1/assets", nil) }, wantStatus: http.StatusOK},
		{name: "create wallet", methodName: "CreateQueuedDepositWallet", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network_id":%q,"external_id":"order-1","asset_ids":[%q]}`, networkID, assetID), true)
		}, wantStatus: http.StatusAccepted},
		{name: "list wallets", methodName: "ListDepositWallets", handler: func(h *Handler) apiHandler { return h.ListWallets }, request: func() *http.Request { return httptest.NewRequest(http.MethodGet, "/api/v1/wallets", nil) }, wantStatus: http.StatusOK},
		{name: "get wallet", methodName: "GetDepositWallet", handler: func(h *Handler) apiHandler { return h.GetWallet }, request: func() *http.Request {
			return pathRequest(http.MethodGet, "/api/v1/wallets/"+resourceID.String(), resourceID)
		}, wantStatus: http.StatusOK},
		{name: "list balances", methodName: "GetProjectBalances", handler: func(h *Handler) apiHandler { return h.ListBalances }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/balances?network_id="+networkID.String(), nil)
		}, wantStatus: http.StatusOK},
		{name: "list transactions", methodName: "ListTransactions", handler: func(h *Handler) apiHandler { return h.ListTransactions }, request: func() *http.Request { return httptest.NewRequest(http.MethodGet, "/api/v1/transactions", nil) }, wantStatus: http.StatusOK},
		{name: "get transaction", methodName: "GetTransaction", handler: func(h *Handler) apiHandler { return h.GetTransaction }, request: func() *http.Request {
			return pathRequest(http.MethodGet, "/api/v1/transactions/"+resourceID.String(), resourceID)
		}, wantStatus: http.StatusOK},
		{name: "create withdrawal", methodName: "CreateQueuedWithdrawal", preMethod: "GetWithdrawalDestinationDescriptor", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/withdrawals", fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"1.25","destination":{"address":%q,"tag":null,"memo":null},"fee_policy":"normal"}`, assetID, testBitcoinSignetP2WPKH), true)
		}, wantStatus: http.StatusAccepted},
		{name: "get withdrawal", methodName: "GetWithdrawal", handler: func(h *Handler) apiHandler { return h.GetWithdrawal }, request: func() *http.Request {
			return pathRequest(http.MethodGet, "/api/v1/withdrawals/"+resourceID.String(), resourceID)
		}, wantStatus: http.StatusOK},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakePublicAPIStore{
				wallet:      &repositories.DepositWalletRecord{ID: resourceID, ProjectID: projectID, NetworkID: networkID, ExternalID: "order-1", CreatedAt: now, UpdatedAt: now},
				transaction: &repositories.ExternalTransactionRecord{ID: resourceID, NetworkID: networkID, TxHash: "hash", EffectivePolicyID: uuid.New(), ConfirmationCalculatedAt: now, CreatedAt: now, UpdatedAt: now},
				withdrawal:  &repositories.WithdrawalRecord{ID: resourceID, ProjectID: projectID, NetworkID: networkID, AssetID: assetID, Amount: testutil.MustParseExactAmount("1.25"), CreatedAt: now, UpdatedAt: now},
				stored:      queuedStoredResponse(resourceID, false),
				withdrawalDescriptor: repositories.WithdrawalDestinationDescriptor{
					ChainCode: "bitcoin", Network: models.BlockchainNetwork(models.BitcoinSignet), AssetStandard: models.AssetStandardNative,
				},
			}
			handler := newTestHandler(store)
			handler.now = func() time.Time { return now }
			request := withPublicAPIPrincipal(t, test.request(), projectID)
			response := httptest.NewRecorder()

			adaptError(test.handler(handler)).ServeHTTP(response, request)

			if response.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", response.Code, test.wantStatus, response.Body.String())
			}
			wantMethods := []string{test.methodName}
			if test.preMethod != "" {
				wantMethods = []string{test.preMethod, test.methodName}
			}
			if len(store.calls) != len(wantMethods) {
				t.Fatalf("store calls = %+v, want %v", store.calls, wantMethods)
			}
			for index, method := range wantMethods {
				if store.calls[index].method != method || store.calls[index].projectID != projectID {
					t.Fatalf("store calls = %+v, want %v scoped to %s", store.calls, wantMethods, projectID)
				}
			}
		})
	}
}

// TestPublicAPIProjectBalancesStayExactAndOrdered also pins that the resource
// is selected by network and answers with that network — there is no wallet in
// the request or the response, because there is no per-wallet balance.
func TestPublicAPIProjectBalancesStayExactAndOrdered(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetA := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	assetB := uuid.MustParse("50000000-0000-0000-0000-000000000005")
	store := &fakePublicAPIStore{balances: []repositories.ExternalProjectBalanceRecord{
		{
			NetworkID: networkID, ChainAssetID: assetA,
			Confirmed: testutil.MustParseExactAmount("90071992547409931234567890.123456789"),
			Held:      testutil.MustParseExactAmount("0.000000001"),
			Available: testutil.MustParseExactAmount("90071992547409931234567890.123456788"),
		},
		{
			NetworkID: networkID, ChainAssetID: assetB,
			Confirmed: testutil.MustParseExactAmount("-2.5"),
			Held:      testutil.MustParseExactAmount("0"),
			Available: testutil.MustParseExactAmount("-2.5"),
		},
	}}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/balances?network_id="+networkID.String(), nil)
	response := execute(t, newTestHandler(store).ListBalances, withPublicAPIPrincipal(t, request, projectID))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if len(store.balanceNetworkIDs) != 1 || store.balanceNetworkIDs[0] != networkID {
		t.Fatalf("store selected networks %v, want exactly [%s]", store.balanceNetworkIDs, networkID)
	}
	document := decodeJSONDocument(t, response)
	if document["network_id"] != networkID.String() {
		t.Fatalf("network_id = %#v, want %s", document["network_id"], networkID)
	}
	if _, present := document["wallet_id"]; present {
		t.Fatal("project balances must not carry a wallet_id; the v1 wallet-scoped contract was removed")
	}
	balances, ok := document["balances"].([]any)
	if !ok || len(balances) != 2 {
		t.Fatalf("balances = %#v", document["balances"])
	}
	first := balances[0].(map[string]any)
	if first["network_id"] != networkID.String() || first["asset_id"] != assetA.String() ||
		first["confirmed"] != "90071992547409931234567890.123456789" ||
		first["held"] != "0.000000001" ||
		first["available"] != "90071992547409931234567890.123456788" {
		t.Fatalf("first exact balance = %#v", first)
	}
	second := balances[1].(map[string]any)
	if second["asset_id"] != assetB.String() || second["confirmed"] != "-2.5" ||
		second["held"] != "0" || second["available"] != "-2.5" {
		t.Fatalf("negative balance = %#v", second)
	}

	emptyStore := &fakePublicAPIStore{balances: nil}
	emptyRequest := httptest.NewRequest(http.MethodGet, "/api/v1/balances?network_id="+networkID.String(), nil)
	emptyResponse := execute(t, newTestHandler(emptyStore).ListBalances, withPublicAPIPrincipal(t, emptyRequest, projectID))
	emptyDocument := decodeJSONDocument(t, emptyResponse)
	if empty, ok := emptyDocument["balances"].([]any); !ok || len(empty) != 0 {
		t.Fatalf("empty balances must be [], got %#v", emptyDocument["balances"])
	}
}

// TestPublicAPIBalancesRefuseAnUnselectedNetwork keeps the resource honest: a
// project-scoped balance without a network would silently mix networks, so the
// selector is required and the store is never reached without it.
func TestPublicAPIBalancesRefuseAnUnselectedNetwork(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	for _, query := range []string{"", "?network_id=", "?network_id=not-a-uuid",
		"?network_id=00000000-0000-0000-0000-000000000000"} {
		store := &fakePublicAPIStore{}
		request := httptest.NewRequest(http.MethodGet, "/api/v1/balances"+query, nil)
		response := execute(t, newTestHandler(store).ListBalances, withPublicAPIPrincipal(t, request, projectID))
		if response.Code != http.StatusBadRequest {
			t.Errorf("GET /balances%q status = %d, want 400; body=%s",
				query, response.Code, response.Body.String())
		}
		if len(store.calls) != 0 {
			t.Errorf("GET /balances%q reached the store: %+v", query, store.calls)
		}
	}
}

func TestPublicAPIRejectsMissingPrincipalAndIdempotencyKeyBeforeStore(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")

	t.Run("principal", func(t *testing.T) {
		store := &fakePublicAPIStore{}
		handler := newTestHandler(store)
		request := httptest.NewRequest(http.MethodGet, "/api/v1/networks", nil)
		request = request.WithContext(reqctx.WithRequestID(request.Context(), "missing-principal"))
		response := httptest.NewRecorder()

		adaptError(handler.ListNetworks).ServeHTTP(response, request)

		assertCodedError(t, response, http.StatusUnauthorized, "authentication_required", "missing-principal")
		if len(store.calls) != 0 {
			t.Fatalf("store called without principal: %+v", store.calls)
		}
	})

	tests := []struct {
		name    string
		handler func(*Handler) apiHandler
		body    string
	}{
		{name: "wallet", handler: func(h *Handler) apiHandler { return h.CreateWallet }, body: fmt.Sprintf(`{"network_id":%q,"external_id":"order","asset_ids":[%q]}`, networkID, assetID)},
		{name: "withdrawal", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, body: fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"1","destination":{"address":"destination","tag":null,"memo":null},"fee_policy":"normal"}`, assetID)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakePublicAPIStore{}
			handler := newTestHandler(store)
			request := jsonRequest(http.MethodPost, "/api/v1/"+test.name+"s", test.body, false)
			request = withPublicAPIPrincipal(t, request, projectID)
			response := httptest.NewRecorder()

			adaptError(test.handler(handler)).ServeHTTP(response, request)

			assertCodedError(t, response, http.StatusBadRequest, "idempotency_key_required", "public-api-test")
			if len(store.calls) != 0 {
				t.Fatalf("store called without idempotency key: %+v", store.calls)
			}
		})
	}
}

func TestPublicAPITransactionConfirmationAndMoneyStayExact(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	transactionID := uuid.MustParse("50000000-0000-0000-0000-000000000005")
	policyID := uuid.MustParse("60000000-0000-0000-0000-000000000006")
	now := time.Date(2026, time.July, 12, 10, 0, 0, 0, time.UTC)
	fee := testutil.MustParseExactAmount("12345678901234567890.12345678901234567890123456789")

	t.Run("count snapshot", func(t *testing.T) {
		current, required, remaining := int64(5), int64(19), int64(14)
		progress := int16(26)
		inclusion, processed, requiredPosition := int64(100), int64(104), int64(118)
		store := &fakePublicAPIStore{transaction: &repositories.ExternalTransactionRecord{
			ID: transactionID, NetworkID: networkID, TxHash: "tron-hash",
			Sources: []models.ProjectTransactionSource{
				models.ProjectTransactionSourceDeposit,
				models.ProjectTransactionSourceWithdrawal,
			},
			State:             models.ChainTransactionStateConfirming,
			InclusionPosition: &inclusion, ConfirmationMode: models.ConfirmationPolicyModeCount,
			EffectivePolicyID: policyID, EffectivePolicyVersion: 3, RequiredConfirmationCount: &required,
			CurrentConfirmationCount: &current, RemainingConfirmationCount: &remaining, ProgressPercent: &progress,
			RequiredPosition: &requiredPosition, ProcessedPosition: &processed, ConfirmationCalculatedAt: now,
			Fee: &fee, CreatedAt: now, UpdatedAt: now,
		}}
		response := execute(t, newTestHandler(store).GetTransaction, withPublicAPIPrincipal(t, pathRequest(http.MethodGet, "/api/v1/transactions/"+transactionID.String(), transactionID), projectID))
		if response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		document := decodeJSONDocument(t, response)
		if document["fee"] != fee.String() {
			t.Fatalf("fee JSON = %#v, want exact string %q", document["fee"], fee.String())
		}
		sources, ok := document["sources"].([]any)
		if !ok || len(sources) != 2 || sources[0] != "deposit" || sources[1] != "withdrawal" {
			t.Fatalf("transaction sources = %#v", document["sources"])
		}
		confirmations := document["confirmations"].(map[string]any)
		assertJSONNumber(t, confirmations["current"], "5")
		assertJSONNumber(t, confirmations["required"], "19")
		assertJSONNumber(t, confirmations["remaining"], "14")
		assertJSONNumber(t, confirmations["progress_percent"], "26")
		if confirmations["current_phase"] != nil || confirmations["target_phase"] != nil {
			t.Fatalf("count phase fields = %v/%v, want null/null", confirmations["current_phase"], confirmations["target_phase"])
		}
	})

	t.Run("phase snapshot explicit null counts", func(t *testing.T) {
		currentPhase := models.ConfirmationPhasePendingValidation
		targetPhase := models.ConfirmationPhaseValidated
		store := &fakePublicAPIStore{transaction: &repositories.ExternalTransactionRecord{
			ID: transactionID, NetworkID: networkID, TxHash: "xrpl-hash", State: models.ChainTransactionStateDetected,
			ConfirmationMode: models.ConfirmationPolicyModeValidated, EffectivePolicyID: policyID, EffectivePolicyVersion: 2,
			CurrentPhase: &currentPhase, TargetPhase: &targetPhase, ConfirmationCalculatedAt: now,
			CreatedAt: now, UpdatedAt: now,
		}}
		response := execute(t, newTestHandler(store).GetTransaction, withPublicAPIPrincipal(t, pathRequest(http.MethodGet, "/api/v1/transactions/"+transactionID.String(), transactionID), projectID))
		document := decodeJSONDocument(t, response)
		confirmations := document["confirmations"].(map[string]any)
		for _, field := range []string{"current", "required", "remaining", "progress_percent", "required_position"} {
			value, exists := confirmations[field]
			if !exists || value != nil {
				t.Fatalf("phase field %s = %#v (exists %v), want explicit null", field, value, exists)
			}
		}
		if confirmations["current_phase"] != "pending_validation" || confirmations["target_phase"] != "validated" {
			t.Fatalf("phase response = %v/%v", confirmations["current_phase"], confirmations["target_phase"])
		}
	})

	t.Run("withdrawal amount and linked confirmation", func(t *testing.T) {
		amount := testutil.MustParseExactAmount("99999999999999999999.00000000000000000001")
		linked := repositories.ExternalTransactionRecord{
			ID: transactionID, NetworkID: networkID, TxHash: "linked", State: models.ChainTransactionStateDetected,
			ConfirmationMode: models.ConfirmationPolicyModeCount, EffectivePolicyID: policyID,
			RequiredConfirmationCount: publicAPIPtr(int64(19)), CurrentConfirmationCount: publicAPIPtr(int64(0)),
			RemainingConfirmationCount: publicAPIPtr(int64(19)), ProgressPercent: publicAPIPtr(int16(0)),
			ConfirmationCalculatedAt: now, CreatedAt: now, UpdatedAt: now,
		}
		store := &fakePublicAPIStore{withdrawal: &repositories.WithdrawalRecord{
			ID: uuid.New(), ProjectID: projectID, NetworkID: networkID, AssetID: uuid.New(), Amount: amount,
			RawAmount: amount.String(), Source: "treasury", DestinationAddress: "destination", DestinationType: "address",
			FeePolicy: "normal", Status: models.WithdrawalStatus("confirming"), Transaction: &linked,
			CreatedAt: now, UpdatedAt: now,
		}}
		response := execute(t, newTestHandler(store).GetWithdrawal, withPublicAPIPrincipal(t, pathRequest(http.MethodGet, "/api/v1/withdrawals/"+store.withdrawal.ID.String(), store.withdrawal.ID), projectID))
		document := decodeJSONDocument(t, response)
		if document["amount"] != amount.String() {
			t.Fatalf("withdrawal amount = %#v, want exact string %q", document["amount"], amount.String())
		}
		linkedDocument, ok := document["transaction"].(map[string]any)
		if !ok || linkedDocument["tx_hash"] != "linked" {
			t.Fatalf("linked transaction = %#v", document["transaction"])
		}
	})
}

func TestPublicAPIFailuresAreStructuredAndNeverExposeRawStoreErrors(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	resourceID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	now := time.Date(2026, time.July, 12, 10, 0, 0, 0, time.UTC)
	rawFailure := "provider response included secret api-key-do-not-leak"

	t.Run("wallet history", func(t *testing.T) {
		store := &fakePublicAPIStore{wallet: &repositories.DepositWalletRecord{
			ID: resourceID, ProjectID: projectID, NetworkID: networkID, ExternalID: "failed-wallet",
			RequestedAddressType: "p2tr", Status: models.DepositWalletStatusActive,
			HistorySyncStatus:         models.DepositHistorySyncStatusFailed,
			HistorySyncFailureMessage: &rawFailure,
			HistorySyncFailure: &repositories.ExternalFailure{
				Code: "wallet_history_sync_failed", Message: "wallet history synchronization failed", Retryable: true,
			},
			CreatedAt: now, UpdatedAt: now,
		}}
		request := withPublicAPIPrincipal(t, pathRequest(http.MethodGet, "/api/v1/wallets/"+resourceID.String(), resourceID), projectID)
		response := execute(t, newTestHandler(store).GetWallet, request)
		if strings.Contains(response.Body.String(), rawFailure) || strings.Contains(response.Body.String(), "api-key") {
			t.Fatalf("raw wallet error leaked: %s", response.Body.String())
		}
		document := decodeJSONDocument(t, response)
		history := document["history_sync"].(map[string]any)
		failure := history["failure"].(map[string]any)
		if failure["code"] != "wallet_history_sync_failed" || failure["retryable"] != true {
			t.Fatalf("wallet failure = %#v", failure)
		}
	})

	t.Run("withdrawal", func(t *testing.T) {
		completedAt := now.Add(time.Minute)
		store := &fakePublicAPIStore{withdrawal: &repositories.WithdrawalRecord{
			ID: resourceID, ProjectID: projectID, NetworkID: networkID, AssetID: uuid.New(),
			Amount: testutil.MustParseExactAmount("1"), Source: "treasury", DestinationAddress: "destination",
			DestinationType: "address", FeePolicy: "normal", Status: models.WithdrawalStatusFailed,
			FailureMessage: &rawFailure,
			Failure: &repositories.ExternalFailure{
				Code: "withdrawal_failed", Message: "withdrawal failed", Retryable: false,
			},
			CompletedAt: &completedAt, CreatedAt: now, UpdatedAt: now,
		}}
		request := withPublicAPIPrincipal(t, pathRequest(http.MethodGet, "/api/v1/withdrawals/"+resourceID.String(), resourceID), projectID)
		response := execute(t, newTestHandler(store).GetWithdrawal, request)
		if strings.Contains(response.Body.String(), rawFailure) || strings.Contains(response.Body.String(), "api-key") {
			t.Fatalf("raw withdrawal error leaked: %s", response.Body.String())
		}
		document := decodeJSONDocument(t, response)
		failure := document["failure"].(map[string]any)
		if failure["code"] != "withdrawal_failed" || failure["retryable"] != false {
			t.Fatalf("withdrawal failure = %#v", failure)
		}
		if _, exists := document["raw_amount"]; exists {
			t.Fatalf("internal raw_amount leaked into withdrawal: %#v", document)
		}
		destination := document["destination"].(map[string]any)
		if destination["address"] != "destination" || destination["type"] != "address" {
			t.Fatalf("nested destination = %#v", destination)
		}
		if document["completed_at"] != completedAt.Format(time.RFC3339) {
			t.Fatalf("completed_at = %#v, want %s", document["completed_at"], completedAt.Format(time.RFC3339))
		}
	})
}

func TestPublicAPICanonicalIdempotencyReplayAndQueuedWithdrawal(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetA := uuid.MustParse("40000000-0000-0000-0000-000000000001")
	assetB := uuid.MustParse("40000000-0000-0000-0000-000000000002")
	resourceID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	now := time.Date(2026, time.July, 12, 10, 0, 0, 0, time.UTC)
	stored := queuedStoredResponse(resourceID, true)
	stored.Headers["Set-Cookie"] = "secret=leak"
	stored.Headers["Authorization"] = "Bearer leak"
	stored.Headers["WWW-Authenticate"] = "leak"
	stored.Headers["X-Unreviewed"] = "leak"
	store := &fakePublicAPIStore{
		stored: stored,
		withdrawalDescriptor: repositories.WithdrawalDestinationDescriptor{
			ChainCode: "bitcoin", Network: models.BlockchainNetwork(models.BitcoinSignet), AssetStandard: models.AssetStandardNative,
		},
	}
	handler := newTestHandler(store)
	handler.now = func() time.Time { return now }

	bodies := []string{
		fmt.Sprintf(`{"network_id":%q,"external_id":"order","asset_ids":[%q,%q,%q]}`, networkID, assetB, assetA, assetA),
		fmt.Sprintf(`{"network_id":%q,"external_id":"order","asset_ids":[%q,%q]}`, networkID, assetA, assetB),
	}
	for index, body := range bodies {
		request := jsonRequest(http.MethodPost, "/api/v1/wallets", body, true)
		request.Header.Set("Idempotency-Key", fmt.Sprintf("wallet-key-%d", index))
		request = withPublicAPIPrincipal(t, request, projectID)
		response := execute(t, handler.CreateWallet, request)
		if response.Code != http.StatusAccepted || response.Header().Get("Idempotent-Replayed") != "true" {
			t.Fatalf("replay response = %d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
		}
		if response.Header().Get("Location") == "" || response.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("safe stored headers not preserved: %v", response.Header())
		}
		for _, forbidden := range []string{"Set-Cookie", "Authorization", "WWW-Authenticate", "X-Unreviewed"} {
			if response.Header().Get(forbidden) != "" {
				t.Fatalf("stored %s header was forwarded", forbidden)
			}
		}
	}
	if len(store.walletParams) != 2 || !reflect.DeepEqual(store.walletParams[0].AssetIDs, []uuid.UUID{assetA, assetB}) {
		t.Fatalf("canonical wallet assets = %+v", store.walletParams)
	}
	if store.walletClaims[0].RequestHash != store.walletClaims[1].RequestHash {
		t.Fatal("equivalent wallet asset sets produced different request hashes")
	}
	if store.walletClaims[0].Operation != createWalletOperation || !store.walletClaims[0].ExpiresAt.Equal(now.Add(idempotencyTTL)) {
		t.Fatalf("wallet claim = %+v", store.walletClaims[0])
	}

	withdrawalBody := fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"125.500000","destination":{"address":%q,"tag":null,"memo":null},"fee_policy":"normal"}`, assetA, testBitcoinSignetP2WPKH)
	withdrawalRequest := jsonRequest(http.MethodPost, "/api/v1/withdrawals", withdrawalBody, true)
	withdrawalRequest = withPublicAPIPrincipal(t, withdrawalRequest, projectID)
	withdrawalResponse := execute(t, handler.CreateWithdrawal, withdrawalRequest)
	if withdrawalResponse.Code != http.StatusAccepted || len(store.withdrawalParams) != 1 {
		t.Fatalf("withdrawal response=%d body=%s params=%+v", withdrawalResponse.Code, withdrawalResponse.Body.String(), store.withdrawalParams)
	}
	if got := store.withdrawalParams[0].Amount.String(); got != "125.5" {
		t.Fatalf("canonical withdrawal amount = %q, want 125.5", got)
	}
	store.withdrawalDescriptor = repositories.WithdrawalDestinationDescriptor{
		ChainCode: "solana", Network: models.BlockchainNetwork(models.SolanaDevnet), AssetStandard: models.AssetStandardSolanaSPL,
	}
	for _, feePolicy := range []string{"slow", "fast"} {
		body := fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"1","destination":{"address":%q,"type":"wallet_owner","tag":null,"memo":null},"fee_policy":%q}`, assetA, testSolanaPublicKey, feePolicy)
		request := jsonRequest(http.MethodPost, "/api/v1/withdrawals", body, true)
		request.Header.Set("Idempotency-Key", "withdrawal-"+feePolicy)
		request = withPublicAPIPrincipal(t, request, projectID)
		response := execute(t, handler.CreateWithdrawal, request)
		if response.Code != http.StatusAccepted {
			t.Fatalf("%s fee policy status=%d body=%s", feePolicy, response.Code, response.Body.String())
		}
	}
	if len(store.withdrawalParams) != 3 ||
		store.withdrawalParams[1].FeePolicy != "slow" ||
		store.withdrawalParams[2].FeePolicy != "fast" {
		t.Fatalf("withdrawal fee policies = %+v", store.withdrawalParams)
	}
}

func TestPublicAPIWithdrawalCanonicalizesBeforeIdempotencyHash(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000001")
	resourceID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	store := &fakePublicAPIStore{
		stored: queuedStoredResponse(resourceID, false),
		withdrawalDescriptor: repositories.WithdrawalDestinationDescriptor{
			ChainCode: "bitcoin", Network: models.BlockchainNetwork(models.BitcoinSignet), AssetStandard: models.AssetStandardNative,
		},
	}
	handler := newTestHandler(store)

	for index, address := range []string{strings.ToUpper(testBitcoinSignetP2WPKH), testBitcoinSignetP2WPKH} {
		body := fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"1.000","destination":{"address":%q,"tag":null,"memo":null},"fee_policy":"normal"}`, assetID, address)
		request := jsonRequest(http.MethodPost, "/api/v1/withdrawals", body, true)
		request.Header.Set("Idempotency-Key", fmt.Sprintf("canonical-withdrawal-%d", index))
		request = withPublicAPIPrincipal(t, request, projectID)
		response := execute(t, handler.CreateWithdrawal, request)
		if response.Code != http.StatusAccepted {
			t.Fatalf("request %d status=%d body=%s", index, response.Code, response.Body.String())
		}
	}
	if len(store.withdrawalClaims) != 2 || len(store.withdrawalParams) != 2 {
		t.Fatalf("claims=%d params=%d", len(store.withdrawalClaims), len(store.withdrawalParams))
	}
	if store.withdrawalClaims[0].RequestHash != store.withdrawalClaims[1].RequestHash {
		t.Fatal("equivalent Bitcoin destination forms produced different request hashes")
	}
	for _, params := range store.withdrawalParams {
		if params.DestinationAddress != testBitcoinSignetP2WPKH {
			t.Fatalf("canonical destination = %q", params.DestinationAddress)
		}
	}
}

func TestPublicAPIErrorMapping(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "not found", err: repositories.ErrExternalAPINotFound, wantStatus: 404, wantCode: "resource_not_found"},
		{name: "conflict", err: repositories.ErrExternalAPIConflict, wantStatus: 409, wantCode: "resource_conflict"},
		{name: "idempotency conflict", err: repositories.ErrIdempotencyConflict, wantStatus: 409, wantCode: "idempotency_key_conflict"},
		{name: "idempotency processing", err: repositories.ErrIdempotencyInProgress, wantStatus: 409, wantCode: "idempotency_in_progress"},
		{name: "invalid", err: repositories.ErrExternalAPIInvalid, wantStatus: 400, wantCode: "invalid_request"},
		{name: "asset unavailable", err: repositories.ErrAssetUnavailable, wantStatus: 422, wantCode: "asset_unavailable"},
		{name: "amount precision", err: repositories.ErrAmountPrecision, wantStatus: 422, wantCode: "invalid_amount_precision"},
		{name: "internal", err: errors.New("database secret must not leak"), wantStatus: 500, wantCode: "internal_error"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakePublicAPIStore{err: fmt.Errorf("wrapped store error: %w", test.err)}
			handler := newTestHandler(store)
			request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/networks", nil), projectID)
			response := execute(t, handler.ListNetworks, request)
			assertCodedError(t, response, test.wantStatus, test.wantCode, "public-api-test")
			if strings.Contains(response.Body.String(), "database secret") || strings.Contains(response.Body.String(), "wrapped store") {
				t.Fatalf("internal cause leaked: %s", response.Body.String())
			}
		})
	}
}

func TestPublicAPITransactionFiltersAndCursorPagination(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	walletID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	from := time.Date(2026, time.July, 10, 1, 2, 3, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	cursorPosition := repositories.PageCursor{CreatedAt: to, ID: uuid.MustParse("50000000-0000-0000-0000-000000000005")}
	rows := []repositories.ExternalTransactionRecord{
		{ID: uuid.MustParse("60000000-0000-0000-0000-000000000001"), CreatedAt: to.Add(-time.Hour)},
		{ID: uuid.MustParse("60000000-0000-0000-0000-000000000002"), CreatedAt: to.Add(-2 * time.Hour)},
		{ID: uuid.MustParse("60000000-0000-0000-0000-000000000003"), CreatedAt: to.Add(-3 * time.Hour)},
	}
	store := &fakePublicAPIStore{transactions: rows}
	handler := newTestHandler(store)
	handler.now = func() time.Time { return from }
	values := url.Values{
		"wallet_id":         {walletID.String()},
		"network_id":        {networkID.String()},
		"asset_id":          {assetID.String()},
		"status":            {"confirming"},
		"source":            {"deposit"},
		"tx_hash":           {"canonical-hash"},
		"confirmation_mode": {"count"},
		"scanner_stale":     {"true"},
		"created_from":      {from.Format(time.RFC3339)},
		"created_to":        {to.Format(time.RFC3339)},
		"limit":             {"2"},
	}
	scope := cursorRequestScope(projectID, listTransactionsOperation, values)
	cursor, err := encodePageCursor(handler.cursors, cursorPosition, scope, handler.now())
	if err != nil {
		t.Fatal(err)
	}
	values.Set("cursor", cursor)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/transactions?"+values.Encode(), nil)
	request = withPublicAPIPrincipal(t, request, projectID)
	response := execute(t, handler.ListTransactions, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	query := store.transactionQuery
	if query.Limit != 3 || query.Cursor == nil || *query.Cursor != cursorPosition ||
		query.WalletID == nil || *query.WalletID != walletID ||
		query.NetworkID == nil || *query.NetworkID != networkID ||
		query.AssetID == nil || *query.AssetID != assetID ||
		query.State == nil || *query.State != models.ChainTransactionStateConfirming ||
		query.Source != "deposit" || query.TxHash != "canonical-hash" ||
		query.ConfirmationMode == nil || *query.ConfirmationMode != models.ConfirmationPolicyModeCount ||
		query.ScannerStale == nil || !*query.ScannerStale ||
		query.CreatedFrom == nil || !query.CreatedFrom.Equal(from) ||
		query.CreatedTo == nil || !query.CreatedTo.Equal(to) {
		t.Fatalf("transaction query was not preserved: %+v", query)
	}
	document := decodeJSONDocument(t, response)
	data := document["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("page data length = %d, want 2", len(data))
	}
	page := document["page"].(map[string]any)
	if page["has_more"] != true {
		t.Fatalf("page.has_more = %#v, want true", page["has_more"])
	}
	next, ok := page["next_cursor"].(string)
	if !ok || next == "" {
		t.Fatalf("next_cursor = %#v", page["next_cursor"])
	}
	decoded, err := decodePageCursor(handler.cursors, next, scope, handler.now())
	if err != nil {
		t.Fatalf("decode next cursor: %v", err)
	}
	if decoded.ID != rows[1].ID || !decoded.CreatedAt.Equal(rows[1].CreatedAt) {
		t.Fatalf("next cursor = %+v, want row %+v", decoded, rows[1])
	}
}

func TestPublicAPIAssetAndWalletFiltersRemainProjectScoped(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	walletID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	now := time.Date(2026, time.July, 12, 10, 0, 0, 0, time.UTC)

	t.Run("asset", func(t *testing.T) {
		store := &fakePublicAPIStore{assets: []repositories.ExternalAssetRecord{{
			ID: assetID, CoinID: uuid.New(), NetworkID: networkID, AssetKey: "xrpl:USD:rIssuer",
			Standard: models.AssetStandardXRPLIssued, AmountModel: ledger.AmountModelXRPLDecimal,
			Identity: json.RawMessage(`{"currency":"USD","issuer":"rIssuer"}`), Name: "USD", Symbol: "USD",
			State: models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
			AllowlistRevision: 2, Verification: json.RawMessage(`{"validated":true}`), CreatedAt: now,
		}}}
		request := httptest.NewRequest(
			http.MethodGet,
			"/api/v1/assets?network_id="+networkID.String()+"&state=active&limit=5",
			nil,
		)
		request = withPublicAPIPrincipal(t, request, projectID)
		response := execute(t, newTestHandler(store).ListAssets, request)
		if response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		if store.assetQuery.NetworkID == nil || *store.assetQuery.NetworkID != networkID ||
			store.assetQuery.State == nil || *store.assetQuery.State != models.ChainAssetStateActive ||
			store.assetQuery.Limit != 6 || store.calls[0].projectID != projectID {
			t.Fatalf("asset query = %+v calls=%+v", store.assetQuery, store.calls)
		}
		document := decodeJSONDocument(t, response)
		asset := document["data"].([]any)[0].(map[string]any)
		if asset["amount_model"] != "xrpl_decimal" || asset["decimals"] != nil {
			t.Fatalf("asset amount shape = model:%v decimals:%v", asset["amount_model"], asset["decimals"])
		}
		capabilities := asset["capabilities"].(map[string]any)
		if capabilities["deposit"] != true || capabilities["withdraw"] != true || capabilities["sweep"] != false {
			t.Fatalf("asset capabilities = %#v", capabilities)
		}
	})

	t.Run("wallet", func(t *testing.T) {
		cursorPosition := repositories.PageCursor{CreatedAt: now.Add(time.Hour), ID: uuid.New()}
		address := "bc1ptest"
		addressType := "p2tr"
		routingTag := "48291"
		store := &fakePublicAPIStore{wallets: []repositories.DepositWalletRecord{{
			ID: walletID, ProjectID: projectID, NetworkID: networkID, ExternalID: "order-48291",
			Address: &address, ActualAddressType: &addressType, RequestedAddressType: "bech32", RoutingTag: &routingTag,
			Status: models.DepositWalletStatusActive, HistorySyncStatus: models.DepositHistorySyncStatus("pending"),
			CreatedAt: now, UpdatedAt: now,
		}}}
		values := url.Values{
			"network_id":  {networkID.String()},
			"external_id": {"order-48291"},
			"status":      {"active"},
			"limit":       {"7"},
		}
		handler := newTestHandler(store)
		handler.now = func() time.Time { return now }
		scope := cursorRequestScope(projectID, listWalletsOperation, values)
		cursor, err := encodePageCursor(handler.cursors, cursorPosition, scope, handler.now())
		if err != nil {
			t.Fatal(err)
		}
		values.Set("cursor", cursor)
		request := httptest.NewRequest(http.MethodGet, "/api/v1/wallets?"+values.Encode(), nil)
		request = withPublicAPIPrincipal(t, request, projectID)
		response := execute(t, handler.ListWallets, request)
		if response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		query := store.walletQuery
		if query.NetworkID == nil || *query.NetworkID != networkID || query.ExternalID != "order-48291" ||
			query.Status == nil || *query.Status != models.DepositWalletStatusActive ||
			query.Cursor == nil || *query.Cursor != cursorPosition || query.Limit != 8 ||
			store.calls[0].projectID != projectID {
			t.Fatalf("wallet query = %+v calls=%+v", query, store.calls)
		}
		document := decodeJSONDocument(t, response)
		wallet := document["data"].([]any)[0].(map[string]any)
		if wallet["external_id"] != "order-48291" || wallet["address"] != address ||
			wallet["address_type"] != "p2tr" || wallet["routing_tag"] != routingTag {
			t.Fatalf("wallet response = %#v", wallet)
		}
	})
}

func TestPublicAPIRejectsMalformedRequestsWithoutStoreCalls(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")

	tests := []struct {
		name    string
		handler func(*Handler) apiHandler
		request func() *http.Request
	}{
		{name: "unknown wallet field", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network_id":%q,"external_id":"order","unknown":true}`, networkID), true)
		}},
		{name: "trailing JSON", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network_id":%q,"external_id":"order"} {}`, networkID), true)
		}},
		{name: "missing content type", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			r := jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network_id":%q,"external_id":"order"}`, networkID), true)
			r.Header.Del("Content-Type")
			return r
		}},
		{name: "nil network", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/wallets", `{"network_id":"00000000-0000-0000-0000-000000000000","external_id":"order"}`, true)
		}},
		{name: "unknown address type", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network_id":%q,"external_id":"order","address_type":"custom_address"}`, networkID), true)
		}},
		{name: "amount as JSON number", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/withdrawals", fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":1.25,"destination":{"address":"destination","tag":null,"memo":null},"fee_policy":"normal"}`, assetID), true)
		}},
		{name: "negative amount", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/withdrawals", fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"-1","destination":{"address":"destination","tag":null,"memo":null},"fee_policy":"normal"}`, assetID), true)
		}},
		{name: "exponent amount", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/withdrawals", fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"1e3","destination":{"address":"destination","tag":null,"memo":null},"fee_policy":"normal"}`, assetID), true)
		}},
		{name: "leading plus amount", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/withdrawals", fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"+1","destination":{"address":"destination","tag":null,"memo":null},"fee_policy":"normal"}`, assetID), true)
		}},
		{name: "leading zero amount", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/withdrawals", fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"01.25","destination":{"address":"destination","tag":null,"memo":null},"fee_policy":"normal"}`, assetID), true)
		}},
		{name: "unsupported destination type", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/withdrawals", fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"1","destination":{"address":"destination","type":"contract","tag":null,"memo":null},"fee_policy":"normal"}`, assetID), true)
		}},
		{name: "unsupported fee policy", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/withdrawals", fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"1","destination":{"address":"destination","tag":null,"memo":null},"fee_policy":"priority"}`, assetID), true)
		}},
		{name: "unicode idempotency key", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			r := jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network_id":%q,"external_id":"order","asset_ids":[%q]}`, networkID, assetID), true)
			r.Header.Set("Idempotency-Key", "wallet-☃")
			return r
		}},
		{name: "unknown query", handler: func(h *Handler) apiHandler { return h.ListNetworks }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/networks?project_id="+projectID.String(), nil)
		}},
		{name: "duplicate limit", handler: func(h *Handler) apiHandler { return h.ListNetworks }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/networks?limit=1&limit=2", nil)
		}},
		{name: "invalid cursor", handler: func(h *Handler) apiHandler { return h.ListTransactions }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/transactions?cursor=not-base64", nil)
		}},
		{name: "invalid source", handler: func(h *Handler) apiHandler { return h.ListTransactions }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/transactions?source=credit", nil)
		}},
		{name: "reversed time range", handler: func(h *Handler) apiHandler { return h.ListTransactions }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/transactions?created_from=2026-07-12T00%3A00%3A00Z&created_to=2026-07-11T00%3A00%3A00Z", nil)
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakePublicAPIStore{}
			handler := newTestHandler(store)
			request := withPublicAPIPrincipal(t, test.request(), projectID)
			response := execute(t, test.handler(handler), request)
			if response.Code < 400 || response.Code >= 500 {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			if len(store.calls) != 0 {
				t.Fatalf("store was called for malformed request: %+v", store.calls)
			}
		})
	}
}

func TestPublicAPIRejectsEmptyWalletAssetSetBeforeStore(t *testing.T) {
	projectID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	store := &fakePublicAPIStore{}
	request := jsonRequest(
		http.MethodPost,
		"/api/v1/wallets",
		fmt.Sprintf(`{"network_id":%q,"external_id":"order","asset_ids":[]}`, networkID),
		true,
	)
	response := execute(
		t,
		newTestHandler(store).CreateWallet,
		withPublicAPIPrincipal(t, request, projectID),
	)
	assertCodedError(t, response, http.StatusBadRequest, "invalid_request", "public-api-test")
	if len(store.calls) != 0 {
		t.Fatalf("store called for empty wallet asset set: %+v", store.calls)
	}
}

func queuedStoredResponse(id uuid.UUID, replayed bool) repositories.StoredCommandResponse {
	body := json.RawMessage(fmt.Sprintf(`{"id":%q,"status":"queued"}`, id))
	return repositories.StoredCommandResponse{
		ResourceID: id,
		StatusCode: http.StatusAccepted,
		Headers: map[string]string{
			"Content-Type": "application/json",
			"Location":     "/api/v1/commands/" + id.String(),
		},
		Body:     body,
		Replayed: replayed,
	}
}

func jsonRequest(method, target, body string, includeIdempotency bool) *http.Request {
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if includeIdempotency {
		request.Header.Set("Idempotency-Key", "test-idempotency-key")
	}
	return request
}

func pathRequest(method, target string, id uuid.UUID) *http.Request {
	return mux.SetURLVars(httptest.NewRequest(method, target, nil), map[string]string{"id": id.String()})
}

func withPublicAPIPrincipal(t *testing.T, request *http.Request, projectID uuid.UUID) *http.Request {
	t.Helper()
	digest := sha256.Sum256([]byte("public-api-test-secret"))
	config := fmt.Sprintf(
		`[{"id":"public-api-test-key","project_id":%q,"sha256":%q,"scopes":["ledger:read"]}]`,
		projectID,
		hex.EncodeToString(digest[:]),
	)
	verifier, err := apiauth.NewVerifier(config)
	if err != nil {
		t.Fatalf("create public API verifier: %v", err)
	}
	principal, ok := verifier.Authenticate("public-api-test-secret")
	if !ok {
		t.Fatal("authenticate public API test principal")
	}
	ctx := apiauth.WithPrincipal(request.Context(), principal)
	ctx = reqctx.WithRequestID(ctx, "public-api-test")
	return request.WithContext(ctx)
}

func execute(t *testing.T, handler apiHandler, request *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	adaptError(handler).ServeHTTP(response, request)
	return response
}

func assertCodedError(t *testing.T, response *httptest.ResponseRecorder, status int, code, requestID string) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("status=%d want=%d body=%s", response.Code, status, response.Body.String())
	}
	document := decodeJSONDocument(t, response)
	detail, ok := document["error"].(map[string]any)
	if !ok || detail["code"] != code || detail["message"] == "" || document["request_id"] != requestID {
		t.Fatalf("coded error = %#v", document)
	}
}

func decodeJSONDocument(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(response.Body)
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, response.Body.String())
	}
	return document
}

func assertJSONNumber(t *testing.T, got any, want string) {
	t.Helper()
	number, ok := got.(json.Number)
	if !ok || number.String() != want {
		t.Fatalf("JSON number = %#v, want %s", got, want)
	}
}

func publicAPIPtr[T any](value T) *T { return &value }

func newTestHandler(store Store) *Handler {
	return NewHandler(store, config.APICursorConfig{
		KeyID:   "test-v1",
		HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
		TTL:     15 * time.Minute,
	}, testWebhookConfig)
}

// testWebhookConfig keeps the webhook routes reachable in handler tests; the
// unconfigured case is asserted separately.
var testWebhookConfig = config.WebhookConfig{
	SigningKey:     "d2Vlay13ZWJob29rLXNpZ25pbmcta2V5LWZvci10ZXN0cw",
	RequestTimeout: 10 * time.Second,
	LeaseDuration:  2 * time.Minute,
}
