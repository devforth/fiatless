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

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

const (
	testBitcoinSignetP2WPKH = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	testSolanaPublicKey     = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	testEVMAddress          = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
)

type fakePublicAPIStore struct {
	err error

	calls []string
	// The network and asset codes the fake resolves, as ResolveNetwork and ResolveAsset take them.
	codes map[string]uuid.UUID

	networks          []repositories.ExternalNetworkRecord
	assets            []repositories.ExternalAssetRecord
	wallets           []repositories.DepositWalletRecord
	balances          []repositories.ExternalLedgerBalanceRecord
	balanceNetworkIDs []uuid.UUID
	transactions      []repositories.ExternalTransactionRecord
	wallet            *repositories.DepositWalletRecord
	transaction       *repositories.ExternalTransactionRecord
	withdrawal        *repositories.WithdrawalRecord
	withdrawals       []repositories.WithdrawalRecord
	withdrawalQuery   repositories.WithdrawalListQuery
	stored            repositories.StoredCommandResponse
	// What CreateDepositWallet answers when set; stored otherwise.
	storedWallet            repositories.StoredCommandResponse
	withdrawalDescriptor    repositories.WithdrawalDestinationDescriptor
	withdrawalDescriptorErr error

	webhookEndpoint  repositories.WebhookEndpointRecord
	webhookEndpoints []repositories.WebhookEndpointRecord
	webhookCreated   bool
	webhookQuery     repositories.WebhookEndpointListQuery
	webhookIDs       []uuid.UUID
	webhookParams    []repositories.RegisterWebhookEndpointParams
	webhookSettings  []repositories.WebhookEndpointSettings

	webhookDelivery   repositories.WebhookDeliveryRecord
	webhookDeliveries []repositories.WebhookDeliveryRecord
	webhookBody       []byte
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

func (s *fakePublicAPIStore) record(method string) {
	s.calls = append(s.calls, method)
}

// As the SQL store: an id as sent, a code only through codes; unrecorded, so call lists show the reads.
func (s *fakePublicAPIStore) ResolveNetwork(_ context.Context, field, reference string) (uuid.UUID, error) {
	return s.resolve(field, reference)
}

func (s *fakePublicAPIStore) ResolveAsset(_ context.Context, field, reference string, _ *uuid.UUID) (uuid.UUID, error) {
	return s.resolve(field, reference)
}

func (s *fakePublicAPIStore) resolve(field, reference string) (uuid.UUID, error) {
	if id, err := uuid.Parse(reference); err == nil && id != uuid.Nil {
		return id, nil
	}
	if id, ok := s.codes[reference]; ok {
		return id, nil
	}
	return uuid.Nil, &repositories.FieldError{Field: field, Message: field + " names nothing this install runs",
		Err: repositories.ErrUnknownCode}
}

func (s *fakePublicAPIStore) ListNetworks(_ context.Context, query repositories.NetworkListQuery) ([]repositories.ExternalNetworkRecord, error) {
	s.record("ListNetworks")
	s.networkQuery = query
	return s.networks, s.err
}

func (s *fakePublicAPIStore) ListAssets(_ context.Context, query repositories.AssetListQuery) ([]repositories.ExternalAssetRecord, error) {
	s.record("ListAssets")
	s.assetQuery = query
	return s.assets, s.err
}

func (s *fakePublicAPIStore) CreateDepositWallet(_ context.Context, claim repositories.IdempotencyClaim, params repositories.CreateDepositWalletParams) (repositories.StoredCommandResponse, error) {
	s.record("CreateDepositWallet")
	s.walletClaims = append(s.walletClaims, claim)
	s.walletParams = append(s.walletParams, params)
	if s.storedWallet.StatusCode != 0 {
		return s.storedWallet, s.err
	}
	return s.stored, s.err
}

func (s *fakePublicAPIStore) GetDepositWallet(_ context.Context, id uuid.UUID) (*repositories.DepositWalletRecord, error) {
	s.record("GetDepositWallet")
	s.walletIDs = append(s.walletIDs, id)
	return s.wallet, s.err
}

func (s *fakePublicAPIStore) GetLedgerBalances(_ context.Context, networkID uuid.UUID) ([]repositories.ExternalLedgerBalanceRecord, error) {
	s.record("GetLedgerBalances")
	s.balanceNetworkIDs = append(s.balanceNetworkIDs, networkID)
	return s.balances, s.err
}

func (s *fakePublicAPIStore) GetAllLedgerBalances(context.Context) ([]repositories.ExternalLedgerBalanceRecord, error) {
	s.record("GetAllLedgerBalances")
	return s.balances, s.err
}

func (s *fakePublicAPIStore) ListDepositWallets(_ context.Context, query repositories.DepositWalletListQuery) ([]repositories.DepositWalletRecord, error) {
	s.record("ListDepositWallets")
	s.walletQuery = query
	return s.wallets, s.err
}

func (s *fakePublicAPIStore) ListTransactions(_ context.Context, query repositories.TransactionListQuery) ([]repositories.ExternalTransactionRecord, error) {
	s.record("ListTransactions")
	s.transactionQuery = query
	return s.transactions, s.err
}

func (s *fakePublicAPIStore) GetTransaction(_ context.Context, id uuid.UUID) (*repositories.ExternalTransactionRecord, error) {
	s.record("GetTransaction")
	s.transactionIDs = append(s.transactionIDs, id)
	return s.transaction, s.err
}

func (s *fakePublicAPIStore) CreateQueuedWithdrawal(_ context.Context, claim repositories.IdempotencyClaim, params repositories.CreateWithdrawalParams) (repositories.StoredCommandResponse, error) {
	s.record("CreateQueuedWithdrawal")
	s.withdrawalClaims = append(s.withdrawalClaims, claim)
	s.withdrawalParams = append(s.withdrawalParams, params)
	return s.stored, s.err
}

func (s *fakePublicAPIStore) GetWithdrawalDestinationDescriptor(_ context.Context, _ uuid.UUID) (repositories.WithdrawalDestinationDescriptor, error) {
	s.record("GetWithdrawalDestinationDescriptor")
	if s.withdrawalDescriptorErr != nil {
		return repositories.WithdrawalDestinationDescriptor{}, s.withdrawalDescriptorErr
	}
	return s.withdrawalDescriptor, nil
}

func (s *fakePublicAPIStore) GetWithdrawal(_ context.Context, id uuid.UUID) (*repositories.WithdrawalRecord, error) {
	s.record("GetWithdrawal")
	s.withdrawalIDs = append(s.withdrawalIDs, id)
	return s.withdrawal, s.err
}

func (s *fakePublicAPIStore) ListWithdrawals(_ context.Context, query repositories.WithdrawalListQuery) ([]repositories.WithdrawalRecord, error) {
	s.record("ListWithdrawals")
	s.withdrawalQuery = query
	return s.withdrawals, s.err
}

func (s *fakePublicAPIStore) RegisterWebhookEndpoint(_ context.Context, params repositories.RegisterWebhookEndpointParams) (repositories.WebhookEndpointRecord, bool, error) {
	s.record("RegisterWebhookEndpoint")
	s.webhookParams = append(s.webhookParams, params)
	return s.webhookEndpoint, s.webhookCreated, s.err
}

func (s *fakePublicAPIStore) ListWebhookEndpoints(_ context.Context, query repositories.WebhookEndpointListQuery) ([]repositories.WebhookEndpointRecord, error) {
	s.record("ListWebhookEndpoints")
	s.webhookQuery = query
	return s.webhookEndpoints, s.err
}

func (s *fakePublicAPIStore) UpdateWebhookEndpoint(_ context.Context, id uuid.UUID, settings repositories.WebhookEndpointSettings, _ string) (repositories.WebhookEndpointRecord, error) {
	s.record("UpdateWebhookEndpoint")
	s.webhookIDs = append(s.webhookIDs, id)
	s.webhookSettings = append(s.webhookSettings, settings)
	return s.webhookEndpoint, s.err
}

func (s *fakePublicAPIStore) DisableWebhookEndpoint(_ context.Context, id uuid.UUID, _ string) (repositories.WebhookEndpointRecord, error) {
	s.record("DisableWebhookEndpoint")
	s.webhookIDs = append(s.webhookIDs, id)
	return s.webhookEndpoint, s.err
}

func (s *fakePublicAPIStore) SendWebhookTestEvent(_ context.Context, id uuid.UUID, _ string) (repositories.WebhookDeliveryRecord, error) {
	s.record("SendWebhookTestEvent")
	s.webhookIDs = append(s.webhookIDs, id)
	return s.webhookDelivery, s.err
}

func (s *fakePublicAPIStore) GetWebhookDelivery(_ context.Context, id uuid.UUID) (repositories.WebhookDeliveryDetail, error) {
	s.record("GetWebhookDelivery")
	s.webhookIDs = append(s.webhookIDs, id)
	return repositories.WebhookDeliveryDetail{WebhookDeliveryRecord: s.webhookDelivery, Body: s.webhookBody}, s.err
}

func (s *fakePublicAPIStore) RotateWebhookEndpointSecret(_ context.Context, id uuid.UUID, _ string) (repositories.WebhookEndpointRecord, error) {
	s.record("RotateWebhookEndpointSecret")
	s.webhookIDs = append(s.webhookIDs, id)
	return s.webhookEndpoint, s.err
}

func (s *fakePublicAPIStore) ListWebhookDeliveries(_ context.Context, query repositories.WebhookDeliveryListQuery) ([]repositories.WebhookDeliveryRecord, error) {
	s.record("ListWebhookDeliveries")
	s.deliveryQuery = query
	return s.webhookDeliveries, s.err
}

func (s *fakePublicAPIStore) ReplayWebhookDelivery(_ context.Context, id uuid.UUID, requestedBy string) (repositories.WebhookDeliveryRecord, bool, error) {
	s.record("ReplayWebhookDelivery")
	s.webhookIDs = append(s.webhookIDs, id)
	s.replayRequestedBy = append(s.replayRequestedBy, requestedBy)
	return s.webhookDelivery, s.replayCreated, s.err
}

func TestPublicAPIRegisterMountsOnlyApprovedSlice(t *testing.T) {
	router := routes.NewRouter()
	newTestHandler(&fakePublicAPIStore{}).Register(router)

	got := make(map[string]struct{})
	for _, pattern := range router.Patterns {
		got[pattern] = struct{}{}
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
		"POST /api/v1/payouts":          {},
		"GET /api/v1/payouts":           {},
		"GET /api/v1/payouts/{id}":      {},

		"POST /api/v1/webhook-endpoints":                    {},
		"GET /api/v1/webhook-endpoints":                     {},
		"POST /api/v1/webhook-endpoints/{id}":               {},
		"POST /api/v1/webhook-endpoints/{id}/disable":       {},
		"POST /api/v1/webhook-endpoints/{id}/rotate-secret": {},
		"POST /api/v1/webhook-endpoints/{id}/test":          {},
		"GET /api/v1/webhook-deliveries":                    {},
		"GET /api/v1/webhook-deliveries/{id}":               {},
		"POST /api/v1/webhook-deliveries/{id}/replay":       {},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("registered routes = %#v, want %#v", got, want)
	}
}

// Order matters: the withdrawal flow must read the destination descriptor before it queues.
// Every body is checked against the spec; the store builds 202 bodies, so TestStoreBuiltBodiesMatchTheSpec checks those.
func TestPublicAPIReachesExactlyTheExpectedStoreCalls(t *testing.T) {
	resourceID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	now := time.Date(2026, time.July, 12, 10, 0, 0, 0, time.UTC)
	decimals := 8

	tests := []struct {
		name        string
		operationID string
		methodName  string
		preMethod   string
		created     bool
		handler     func(*Handler) apiHandler
		request     func() *http.Request
		wantStatus  int
	}{
		{name: "networks", operationID: "listNetworks", methodName: "ListNetworks", handler: func(h *Handler) apiHandler { return h.ListNetworks }, request: func() *http.Request { return httptest.NewRequest(http.MethodGet, "/api/v1/networks", nil) }, wantStatus: http.StatusOK},
		{name: "assets", operationID: "listAssets", methodName: "ListAssets", handler: func(h *Handler) apiHandler { return h.ListAssets }, request: func() *http.Request { return httptest.NewRequest(http.MethodGet, "/api/v1/assets", nil) }, wantStatus: http.StatusOK},
		{name: "create wallet", operationID: "createWallet", methodName: "CreateDepositWallet", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network":%q,"external_id":"order-1","assets":[%q]}`, networkID, assetID), true)
		}, wantStatus: http.StatusCreated},
		{name: "list wallets", operationID: "listWallets", methodName: "ListDepositWallets", handler: func(h *Handler) apiHandler { return h.ListWallets }, request: func() *http.Request { return httptest.NewRequest(http.MethodGet, "/api/v1/wallets", nil) }, wantStatus: http.StatusOK},
		{name: "get wallet", operationID: "getWallet", methodName: "GetDepositWallet", handler: func(h *Handler) apiHandler { return h.GetWallet }, request: func() *http.Request {
			return pathRequest(http.MethodGet, "/api/v1/wallets/"+resourceID.String(), resourceID)
		}, wantStatus: http.StatusOK},
		{name: "list balances", operationID: "listBalances", methodName: "GetLedgerBalances", handler: func(h *Handler) apiHandler { return h.ListBalances }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/balances?network="+networkID.String(), nil)
		}, wantStatus: http.StatusOK},
		{name: "list transactions", operationID: "listTransactions", methodName: "ListTransactions", handler: func(h *Handler) apiHandler { return h.ListTransactions }, request: func() *http.Request { return httptest.NewRequest(http.MethodGet, "/api/v1/transactions", nil) }, wantStatus: http.StatusOK},
		{name: "get transaction", operationID: "getTransaction", methodName: "GetTransaction", handler: func(h *Handler) apiHandler { return h.GetTransaction }, request: func() *http.Request {
			return pathRequest(http.MethodGet, "/api/v1/transactions/"+resourceID.String(), resourceID)
		}, wantStatus: http.StatusOK},
		{name: "create withdrawal", operationID: "createPayout", methodName: "CreateQueuedWithdrawal", preMethod: "GetWithdrawalDestinationDescriptor", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/payouts", fmt.Sprintf(`{"asset":%q,"amount":"1.25","destination":{"address":%q,"tag":null},"external_id":"payout-1"}`, assetID, testBitcoinSignetP2WPKH), true)
		}, wantStatus: http.StatusAccepted},
		{name: "get withdrawal", operationID: "getPayout", methodName: "GetWithdrawal", handler: func(h *Handler) apiHandler { return h.GetWithdrawal }, request: func() *http.Request {
			return pathRequest(http.MethodGet, "/api/v1/payouts/"+resourceID.String(), resourceID)
		}, wantStatus: http.StatusOK},
		{name: "list withdrawals", operationID: "listPayouts", methodName: "ListWithdrawals", handler: func(h *Handler) apiHandler { return h.ListWithdrawals }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/payouts?status=queued&external_id=payout-1", nil)
		}, wantStatus: http.StatusOK},
		{name: "register webhook endpoint", operationID: "registerWebhookEndpoint", methodName: "RegisterWebhookEndpoint", created: true, handler: func(h *Handler) apiHandler { return h.RegisterWebhookEndpoint }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/webhook-endpoints", `{"url":"https://example.com/hooks"}`, false)
		}, wantStatus: http.StatusCreated},
		{name: "register a registered webhook endpoint", operationID: "registerWebhookEndpoint", methodName: "RegisterWebhookEndpoint", handler: func(h *Handler) apiHandler { return h.RegisterWebhookEndpoint }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/webhook-endpoints", `{"url":"https://example.com/hooks"}`, false)
		}, wantStatus: http.StatusOK},
		{name: "list webhook endpoints", operationID: "listWebhookEndpoints", methodName: "ListWebhookEndpoints", handler: func(h *Handler) apiHandler { return h.ListWebhookEndpoints }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/webhook-endpoints", nil)
		}, wantStatus: http.StatusOK},
		{name: "update webhook endpoint", operationID: "updateWebhookEndpoint", methodName: "UpdateWebhookEndpoint", handler: func(h *Handler) apiHandler { return h.UpdateWebhookEndpoint }, request: func() *http.Request {
			request := jsonRequest(http.MethodPost, "/api/v1/webhook-endpoints/"+resourceID.String(), `{"events":["payout.failed"]}`, false)
			request.SetPathValue("id", resourceID.String())
			return request
		}, wantStatus: http.StatusOK},
		{name: "send a webhook test event", operationID: "sendWebhookTestEvent", methodName: "SendWebhookTestEvent", handler: func(h *Handler) apiHandler { return h.SendWebhookTestEvent }, request: func() *http.Request {
			return pathRequest(http.MethodPost, "/api/v1/webhook-endpoints/"+resourceID.String()+"/test", resourceID)
		}, wantStatus: http.StatusCreated},
		{name: "get webhook delivery", operationID: "getWebhookDelivery", methodName: "GetWebhookDelivery", handler: func(h *Handler) apiHandler { return h.GetWebhookDelivery }, request: func() *http.Request {
			return pathRequest(http.MethodGet, "/api/v1/webhook-deliveries/"+resourceID.String(), resourceID)
		}, wantStatus: http.StatusOK},
		{name: "disable webhook endpoint", operationID: "disableWebhookEndpoint", methodName: "DisableWebhookEndpoint", handler: func(h *Handler) apiHandler { return h.DisableWebhookEndpoint }, request: func() *http.Request {
			return pathRequest(http.MethodPost, "/api/v1/webhook-endpoints/"+resourceID.String()+"/disable", resourceID)
		}, wantStatus: http.StatusOK},
		{name: "rotate webhook endpoint secret", operationID: "rotateWebhookEndpointSecret", methodName: "RotateWebhookEndpointSecret", handler: func(h *Handler) apiHandler { return h.RotateWebhookEndpointSecret }, request: func() *http.Request {
			return pathRequest(http.MethodPost, "/api/v1/webhook-endpoints/"+resourceID.String()+"/rotate-secret", resourceID)
		}, wantStatus: http.StatusOK},
		{name: "list webhook deliveries", operationID: "listWebhookDeliveries", methodName: "ListWebhookDeliveries", handler: func(h *Handler) apiHandler { return h.ListWebhookDeliveries }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/webhook-deliveries", nil)
		}, wantStatus: http.StatusOK},
		{name: "replay webhook delivery", operationID: "replayWebhookDelivery", methodName: "ReplayWebhookDelivery", handler: func(h *Handler) apiHandler { return h.ReplayWebhookDelivery }, request: func() *http.Request {
			return pathRequest(http.MethodPost, "/api/v1/webhook-deliveries/"+resourceID.String()+"/replay", resourceID)
		}, wantStatus: http.StatusOK},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wallet := repositories.DepositWalletRecord{
				ID: resourceID, NetworkID: networkID, Network: "bitcoin", ExternalID: "order-1",
				Address: testBitcoinSignetP2WPKH, Assets: []string{"btc"}, CreatedAt: now,
			}
			walletBody, err := json.Marshal(toWalletResponse(wallet))
			if err != nil {
				t.Fatal(err)
			}
			transaction := repositories.ExternalTransactionRecord{
				ID: resourceID, NetworkID: networkID, Network: "bitcoin", TxHash: "hash", Types: []string{"payment"},
				State: models.ChainTransactionStateDetected, CreatedAt: now, UpdatedAt: now,
			}
			endpoint := repositories.WebhookEndpointRecord{
				ID: resourceID, URL: "https://example.com/hooks", Status: "active", SecretVersion: 1, CreatedAt: now, UpdatedAt: now,
			}
			delivery := repositories.WebhookDeliveryRecord{
				ID: resourceID, EndpointID: resourceID, EventID: resourceID, EventType: "payout.queued", Status: "failed",
				AttemptCount: 12, CompletedAt: &now, OccurredAt: now, CreatedAt: now, UpdatedAt: now,
			}
			store := &fakePublicAPIStore{
				networks: []repositories.ExternalNetworkRecord{{
					ID: networkID, Code: "bitcoin", Family: "bitcoin", Name: "Bitcoin Signet", NativeSymbol: "BTC",
					Testnet: true, RequiredConfirmations: 6, AddressType: "bech32", CreatedAt: now,
				}},
				assets: []repositories.ExternalAssetRecord{{
					ID: assetID, Code: "btc", Network: "bitcoin", NetworkID: networkID, AssetKey: "native",
					Standard: models.AssetStandardNative, Decimals: &decimals,
					Identity: json.RawMessage(`{"kind":"native"}`), Name: "Bitcoin", Symbol: "BTC",
					State: models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
					CreatedAt: now,
				}},
				wallets:      []repositories.DepositWalletRecord{wallet},
				wallet:       &wallet,
				transactions: []repositories.ExternalTransactionRecord{transaction},
				transaction:  &transaction,
				balances: []repositories.ExternalLedgerBalanceRecord{{
					NetworkID: networkID, Network: "bitcoin", ChainAssetID: assetID, Asset: "btc",
					Confirmed: testutil.MustParseExactAmount("2"), Held: testutil.MustParseExactAmount("0.5"),
					Available: testutil.MustParseExactAmount("1.5"), Spendable: true,
				}},
				withdrawal: &repositories.WithdrawalRecord{
					ID: resourceID, NetworkID: networkID, Network: "bitcoin", AssetID: assetID, Asset: "btc",
					Amount:             testutil.MustParseExactAmount("1.25"),
					DestinationAddress: testBitcoinSignetP2WPKH,
					FeePolicy:          "normal", Status: models.WithdrawalStatusQueued, CreatedAt: now, UpdatedAt: now,
				},
				withdrawals: []repositories.WithdrawalRecord{{
					ID: resourceID, NetworkID: networkID, Network: "bitcoin", AssetID: assetID, Asset: "btc",
					Amount:             testutil.MustParseExactAmount("1.25"),
					DestinationAddress: testBitcoinSignetP2WPKH,
					FeePolicy:          "normal", Status: models.WithdrawalStatusQueued, CreatedAt: now, UpdatedAt: now,
				}},
				stored: queuedStoredResponse(resourceID, false),
				storedWallet: repositories.StoredCommandResponse{
					ResourceID: resourceID, StatusCode: http.StatusCreated, Body: walletBody,
					Headers: map[string]string{
						"Content-Type": "application/json", "Location": "/api/v1/wallets/" + resourceID.String(),
					},
				},
				withdrawalDescriptor: repositories.WithdrawalDestinationDescriptor{
					NetworkID: networkID, ChainCode: "bitcoin", Network: models.BlockchainNetwork(models.BitcoinSignet),
					AssetStandard: models.AssetStandardNative,
				},
				webhookEndpoint:   endpoint,
				webhookEndpoints:  []repositories.WebhookEndpointRecord{endpoint},
				webhookCreated:    test.created,
				webhookDelivery:   delivery,
				webhookDeliveries: []repositories.WebhookDeliveryRecord{delivery},
				webhookBody: fmt.Appendf(nil, `{"id":%q,"type":"payout.queued",`+
					`"occurred_at":"2026-07-12T10:00:00Z","data":{}}`, resourceID),
			}
			handler := newTestHandler(store)
			handler.now = func() time.Time { return now }
			request := withPublicAPIPrincipal(t, test.request())
			response := httptest.NewRecorder()

			adaptError(test.handler(handler)).ServeHTTP(response, request)

			if response.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", response.Code, test.wantStatus, response.Body.String())
			}
			if test.wantStatus != http.StatusAccepted {
				assertMatchesSpec(t, test.operationID, response.Code, response.Body.Bytes())
			}
			wantMethods := []string{test.methodName}
			if test.preMethod != "" {
				wantMethods = []string{test.preMethod, test.methodName}
			}
			if len(store.calls) != len(wantMethods) {
				t.Fatalf("store calls = %+v, want %v", store.calls, wantMethods)
			}
			for index, method := range wantMethods {
				if store.calls[index] != method {
					t.Fatalf("store calls = %+v, want %v", store.calls, wantMethods)
				}
			}
		})
	}
}

// Also: selected by network, answered with that network, and never per wallet.
func TestPublicAPILedgerBalancesStayExactAndOrdered(t *testing.T) {
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetA := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	assetB := uuid.MustParse("50000000-0000-0000-0000-000000000005")
	store := &fakePublicAPIStore{balances: []repositories.ExternalLedgerBalanceRecord{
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
	request := httptest.NewRequest(http.MethodGet, "/api/v1/balances?network="+networkID.String(), nil)
	response := execute(t, newTestHandler(store).ListBalances, withPublicAPIPrincipal(t, request))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if len(store.balanceNetworkIDs) != 1 || store.balanceNetworkIDs[0] != networkID {
		t.Fatalf("store selected networks %v, want exactly [%s]", store.balanceNetworkIDs, networkID)
	}
	document := decodeJSONDocument(t, response)
	if len(document) != 1 {
		t.Fatalf("balances envelope = %#v, want data alone", document)
	}
	balances, ok := document["data"].([]any)
	if !ok || len(balances) != 2 {
		t.Fatalf("balances = %#v", document["data"])
	}
	if _, present := balances[0].(map[string]any)["wallet_id"]; present {
		t.Fatal("ledger balances must not carry a wallet_id; the v1 wallet-scoped contract was removed")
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
	emptyRequest := httptest.NewRequest(http.MethodGet, "/api/v1/balances?network="+networkID.String(), nil)
	emptyResponse := execute(t, newTestHandler(emptyStore).ListBalances, withPublicAPIPrincipal(t, emptyRequest))
	emptyDocument := decodeJSONDocument(t, emptyResponse)
	if empty, ok := emptyDocument["data"].([]any); !ok || len(empty) != 0 {
		t.Fatalf("empty balances must be [], got %#v", emptyDocument["data"])
	}

	// No network: every network, one store read.
	allRequest := httptest.NewRequest(http.MethodGet, "/api/v1/balances", nil)
	all := &fakePublicAPIStore{balances: store.balances}
	allResponse := execute(t, newTestHandler(all).ListBalances, withPublicAPIPrincipal(t, allRequest))
	if allResponse.Code != http.StatusOK || !reflect.DeepEqual(all.calls, []string{"GetAllLedgerBalances"}) {
		t.Fatalf("GET /balances status=%d calls=%v body=%s", allResponse.Code, all.calls, allResponse.Body.String())
	}
	if rows, ok := decodeJSONDocument(t, allResponse)["data"].([]any); !ok || len(rows) != 2 {
		t.Fatalf("every network's balances = %s", allResponse.Body.String())
	}
}

func TestPublicAPIBalancesRefuseAnUnselectedNetwork(t *testing.T) {
	for _, query := range []string{"?network=", "?network=not-a-code",
		"?network=00000000-0000-0000-0000-000000000000"} {
		store := &fakePublicAPIStore{}
		request := httptest.NewRequest(http.MethodGet, "/api/v1/balances"+query, nil)
		response := execute(t, newTestHandler(store).ListBalances, withPublicAPIPrincipal(t, request))
		if response.Code != http.StatusBadRequest {
			t.Errorf("GET /balances%q status = %d, want 400; body=%s",
				query, response.Code, response.Body.String())
		}
		if len(store.calls) != 0 {
			t.Errorf("GET /balances%q reached the store: %+v", query, store.calls)
		}
	}
}

func TestPublicAPIRejectsAMissingPrincipalBeforeStore(t *testing.T) {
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
}

// The network and external_id replay a wallet's retry, so its key is optional; one sent is checked, and hashed with
// the ids the body names.
func TestAWalletTakesAKeyOptionally(t *testing.T) {
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	store := &fakePublicAPIStore{stored: queuedStoredResponse(uuid.New(), false)}
	handler := newTestHandler(store)
	send := func(key string, set bool) int {
		request := jsonRequest(http.MethodPost, "/api/v1/wallets",
			fmt.Sprintf(`{"network":%q,"external_id":"order","assets":[%q]}`, networkID, assetID), false)
		if set {
			request.Header.Set("Idempotency-Key", key)
		}
		return execute(t, handler.CreateWallet, withPublicAPIPrincipal(t, request)).Code
	}
	if code := send("", false); code != http.StatusAccepted {
		t.Fatalf("a wallet without a key answered %d", code)
	}
	if code := send("wallet-1", true); code != http.StatusAccepted {
		t.Fatalf("a wallet with a key answered %d", code)
	}
	for _, bad := range []string{"", " ", "wallet key"} {
		if code := send(bad, true); code != http.StatusBadRequest {
			t.Errorf("key %q answered %d, want 400", bad, code)
		}
	}
	if claims := store.walletClaims; len(claims) != 2 || claims[0].Key != "" || claims[1].Key != "wallet-1" ||
		claims[0].RequestHash != claims[1].RequestHash {
		t.Fatalf("the store got claims %+v", claims)
	}
}

func TestPublicAPITransactionConfirmationAndMoneyStayExact(t *testing.T) {
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	transactionID := uuid.MustParse("50000000-0000-0000-0000-000000000005")
	now := time.Date(2026, time.July, 12, 10, 0, 0, 0, time.UTC)
	fee := testutil.MustParseExactAmount("12345678901234567890.12345678901234567890123456789")

	t.Run("count snapshot", func(t *testing.T) {
		current, required, inclusion := int64(5), int64(19), int64(100)
		store := &fakePublicAPIStore{transaction: &repositories.ExternalTransactionRecord{
			ID: transactionID, NetworkID: networkID, Network: "tron", TxHash: "tron-hash", Types: []string{"payment", "payout"},
			State: models.ChainTransactionStateConfirming, InclusionPosition: &inclusion,
			RequiredConfirmationCount: &required, CurrentConfirmationCount: &current,
			Fee: &fee, CreatedAt: now, UpdatedAt: now,
		}}
		response := execute(t, newTestHandler(store).GetTransaction, withPublicAPIPrincipal(t, pathRequest(http.MethodGet, "/api/v1/transactions/"+transactionID.String(), transactionID)))
		if response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		assertMatchesSpec(t, "getTransaction", response.Code, response.Body.Bytes())
		document := decodeJSONDocument(t, response)
		if document["fee"] != fee.String() {
			t.Fatalf("fee JSON = %#v, want exact string %q", document["fee"], fee.String())
		}
		types, ok := document["types"].([]any)
		if !ok || len(types) != 2 || types[0] != "payment" || types[1] != "payout" {
			t.Fatalf("transaction types = %#v", document["types"])
		}
		// Confirming is pending, as detected is; the block is its number, and the count is current and required alone.
		if document["status"] != "pending" || document["network"] != "tron" {
			t.Fatalf("status %v network %v, want pending on tron", document["status"], document["network"])
		}
		assertJSONNumber(t, document["block_number"], "100")
		confirmations := document["confirmations"].(map[string]any)
		assertJSONNumber(t, confirmations["current"], "5")
		assertJSONNumber(t, confirmations["required"], "19")
		if len(confirmations) != 2 {
			t.Fatalf("confirmations = %v, want current and required alone", confirmations)
		}
	})

	t.Run("withdrawal amount and linked confirmation", func(t *testing.T) {
		amount := testutil.MustParseExactAmount("99999999999999999999.00000000000000000001")
		linked := repositories.ExternalTransactionRecord{
			ID: transactionID, NetworkID: networkID, Network: "tron", TxHash: "linked",
			State:                     models.ChainTransactionStateDetected,
			RequiredConfirmationCount: new(int64(19)), CurrentConfirmationCount: new(int64(0)),
			CreatedAt: now, UpdatedAt: now,
		}
		store := &fakePublicAPIStore{withdrawal: &repositories.WithdrawalRecord{
			ID: uuid.New(), NetworkID: networkID, AssetID: uuid.New(), Amount: amount,
			DestinationAddress: "destination",
			FeePolicy:          "normal", Status: models.WithdrawalStatus("confirming"), Transaction: &linked,
			ChainTransactionID: &transactionID, CreatedAt: now, UpdatedAt: now,
		}}
		response := execute(t, newTestHandler(store).GetWithdrawal, withPublicAPIPrincipal(t, pathRequest(http.MethodGet, "/api/v1/payouts/"+store.withdrawal.ID.String(), store.withdrawal.ID)))
		document := decodeJSONDocument(t, response)
		if document["amount"] != amount.String() {
			t.Fatalf("withdrawal amount = %#v, want exact string %q", document["amount"], amount.String())
		}
		linkedDocument, ok := document["transaction"].(map[string]any)
		if !ok || linkedDocument["tx_hash"] != "linked" || linkedDocument["id"] != transactionID.String() {
			t.Fatalf("linked transaction = %#v", document["transaction"])
		}
		// transaction.id is the one id of the payout's transaction.
		if _, present := document["chain_transaction_id"]; present {
			t.Fatalf("chain_transaction_id is still published: %#v", document)
		}
	})
}

func TestPublicAPIFailuresAreStructuredAndNeverExposeRawStoreErrors(t *testing.T) {
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	resourceID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	now := time.Date(2026, time.July, 12, 10, 0, 0, 0, time.UTC)
	rawFailure := "provider response included secret api-key-do-not-leak"

	t.Run("withdrawal", func(t *testing.T) {
		completedAt := now.Add(time.Minute)
		store := &fakePublicAPIStore{withdrawal: &repositories.WithdrawalRecord{
			ID: resourceID, NetworkID: networkID, AssetID: uuid.New(),
			Amount: testutil.MustParseExactAmount("1"), DestinationAddress: "destination",
			FeePolicy: "normal", Status: models.WithdrawalStatusFailed,
			FailureMessage: &rawFailure,
			Failure:        &repositories.ExternalFailure{Code: "withdrawal_failed", Message: "withdrawal failed"},
			CompletedAt:    &completedAt, CreatedAt: now, UpdatedAt: now,
		}}
		request := withPublicAPIPrincipal(t, pathRequest(http.MethodGet, "/api/v1/payouts/"+resourceID.String(), resourceID))
		response := execute(t, newTestHandler(store).GetWithdrawal, request)
		if strings.Contains(response.Body.String(), rawFailure) || strings.Contains(response.Body.String(), "api-key") {
			t.Fatalf("raw withdrawal error leaked: %s", response.Body.String())
		}
		document := decodeJSONDocument(t, response)
		failure := document["failure"].(map[string]any)
		if _, retryable := failure["retryable"]; failure["code"] != "withdrawal_failed" || retryable {
			t.Fatalf("withdrawal failure = %#v", failure)
		}
		if _, exists := document["raw_amount"]; exists {
			t.Fatalf("internal raw_amount leaked into withdrawal: %#v", document)
		}
		destination := document["destination"].(map[string]any)
		if _, typed := destination["type"]; destination["address"] != "destination" || typed {
			t.Fatalf("nested destination = %#v", destination)
		}
		if document["completed_at"] != completedAt.Format(time.RFC3339) {
			t.Fatalf("completed_at = %#v, want %s", document["completed_at"], completedAt.Format(time.RFC3339))
		}
	})
}

func TestPublicAPICanonicalIdempotencyReplayAndQueuedWithdrawal(t *testing.T) {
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
		fmt.Sprintf(`{"network":%q,"external_id":"order","assets":[%q,%q,%q]}`, networkID, assetB, assetA, assetA),
		fmt.Sprintf(`{"network":%q,"external_id":"order","assets":[%q,%q]}`, networkID, assetA, assetB),
	}
	for index, body := range bodies {
		request := jsonRequest(http.MethodPost, "/api/v1/wallets", body, true)
		request.Header.Set("Idempotency-Key", fmt.Sprintf("wallet-key-%d", index))
		request = withPublicAPIPrincipal(t, request)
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
	if store.walletClaims[0].Operation != createWalletOperation {
		t.Fatalf("wallet claim = %+v", store.walletClaims[0])
	}

	// A replay answers with the payout as it is now, never the first 202 re-told.
	store.withdrawal = &repositories.WithdrawalRecord{
		ID: resourceID, NetworkID: networkID, Network: "bitcoin", AssetID: assetA, Asset: "btc",
		Amount: testutil.MustParseExactAmount("125.5"), DestinationAddress: testBitcoinSignetP2WPKH, FeePolicy: "normal",
		Status: models.WithdrawalStatusConfirmed, CreatedAt: now, UpdatedAt: now.Add(time.Hour),
	}
	withdrawalBody := fmt.Sprintf(`{"asset":%q,"amount":"125.500000","destination":{"address":%q,"tag":null},"external_id":"payout-1"}`, assetA, testBitcoinSignetP2WPKH)
	withdrawalRequest := jsonRequest(http.MethodPost, "/api/v1/payouts", withdrawalBody, true)
	withdrawalRequest = withPublicAPIPrincipal(t, withdrawalRequest)
	withdrawalResponse := execute(t, handler.CreateWithdrawal, withdrawalRequest)
	if withdrawalResponse.Code != http.StatusAccepted || len(store.withdrawalParams) != 1 {
		t.Fatalf("withdrawal response=%d body=%s params=%+v", withdrawalResponse.Code, withdrawalResponse.Body.String(), store.withdrawalParams)
	}
	if got := store.withdrawalParams[0].Amount.String(); got != "125.5" {
		t.Fatalf("canonical withdrawal amount = %q, want 125.5", got)
	}
	assertMatchesSpec(t, "createPayout", withdrawalResponse.Code, withdrawalResponse.Body.Bytes())
	body := withdrawalResponse.Body.String()
	replayed := decodeJSONDocument(t, withdrawalResponse)
	if replayed["status"] != "confirmed" || replayed["updated_at"] != now.Add(time.Hour).Format(time.RFC3339) ||
		replayed["fee_policy"] != nil || withdrawalResponse.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("a replay answered %s, want the payout as it is now", body)
	}
}

// fee_policy is the EVM lane's alone: its default is hashed, and slow or fast is refused on every other family.
func TestPublicAPIPayoutFeePolicyIsEVMOnlyAndDefaultsBeforeTheHash(t *testing.T) {
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000001")
	resourceID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	post := func(store *fakePublicAPIStore, address, feePolicy string) *httptest.ResponseRecorder {
		fee := ""
		if feePolicy != "" {
			fee = fmt.Sprintf(`,"fee_policy":%q`, feePolicy)
		}
		body := fmt.Sprintf(`{"asset":%q,"amount":"1","destination":{"address":%q}%s,"external_id":"payout-1"}`,
			assetID, address, fee)
		return execute(t, newTestHandler(store).CreateWithdrawal,
			withPublicAPIPrincipal(t, jsonRequest(http.MethodPost, "/api/v1/payouts", body, false)))
	}
	solana := &fakePublicAPIStore{stored: queuedStoredResponse(resourceID, false),
		withdrawalDescriptor: repositories.WithdrawalDestinationDescriptor{ChainCode: "solana",
			Network: models.BlockchainNetwork(models.SolanaDevnet), AssetStandard: models.AssetStandardSolanaSPL}}
	for _, feePolicy := range []string{"slow", "fast"} {
		assertFieldError(t, "createPayout", post(solana, testSolanaPublicKey, feePolicy), http.StatusBadRequest,
			"invalid_request", "fee_policy")
	}
	for _, feePolicy := range []string{"", "normal"} {
		if response := post(solana, testSolanaPublicKey, feePolicy); response.Code != http.StatusAccepted {
			t.Fatalf("a Solana payout with fee_policy %q = %d %s", feePolicy, response.Code, response.Body.String())
		}
	}
	if len(solana.withdrawalParams) != 2 || solana.withdrawalParams[0].FeePolicy != "normal" ||
		solana.withdrawalClaims[0].RequestHash != solana.withdrawalClaims[1].RequestHash {
		t.Fatalf("an omitted fee_policy is not the normal one by the time it is hashed: %+v", solana.withdrawalParams)
	}

	evm := &fakePublicAPIStore{stored: queuedStoredResponse(resourceID, false),
		withdrawalDescriptor: repositories.WithdrawalDestinationDescriptor{ChainCode: "ethereum",
			Network: models.BlockchainNetwork(models.EthereumTestnetSepolia), AssetStandard: models.AssetStandardNative}}
	for _, feePolicy := range []string{"slow", "fast"} {
		if response := post(evm, testEVMAddress, feePolicy); response.Code != http.StatusAccepted {
			t.Fatalf("an EVM payout with %s = %d %s", feePolicy, response.Code, response.Body.String())
		}
	}
	if len(evm.withdrawalParams) != 2 || evm.withdrawalParams[0].FeePolicy != "slow" ||
		evm.withdrawalParams[1].FeePolicy != "fast" {
		t.Fatalf("EVM fee policies reached the store as %+v", evm.withdrawalParams)
	}
}

func TestPublicAPIWithdrawalCanonicalizesBeforeIdempotencyHash(t *testing.T) {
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
		body := fmt.Sprintf(`{"asset":%q,"amount":"1.000","destination":{"address":%q,"tag":null},"fee_policy":"normal","external_id":"payout-1"}`, assetID, address)
		request := jsonRequest(http.MethodPost, "/api/v1/payouts", body, true)
		request.Header.Set("Idempotency-Key", fmt.Sprintf("canonical-withdrawal-%d", index))
		request = withPublicAPIPrincipal(t, request)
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
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "not found", err: repositories.ErrExternalAPINotFound, wantStatus: 404, wantCode: "resource_not_found"},
		{name: "conflict", err: repositories.ErrExternalAPIConflict, wantStatus: 409, wantCode: "resource_conflict"},
		{name: "idempotency conflict", err: repositories.ErrIdempotencyConflict, wantStatus: 409, wantCode: "idempotency_key_conflict"},
		{name: "halted network", err: &repositories.ConflictError{Code: "network_halted", Message: "halted"}, wantStatus: 409, wantCode: "network_halted"},
		{name: "invalid", err: repositories.ErrExternalAPIInvalid, wantStatus: 400, wantCode: "invalid_request"},
		{name: "asset unavailable", err: repositories.ErrAssetUnavailable, wantStatus: 422, wantCode: "asset_unavailable"},
		{name: "amount precision", err: repositories.ErrAmountPrecision, wantStatus: 422, wantCode: "invalid_amount_precision"},
		{name: "below dust", err: repositories.ErrAmountBelowDust, wantStatus: 422, wantCode: "amount_below_dust_limit"},
		{name: "internal", err: errors.New("database secret must not leak"), wantStatus: 500, wantCode: "internal_error"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakePublicAPIStore{err: fmt.Errorf("wrapped store error: %w", test.err)}
			handler := newTestHandler(store)
			request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/networks", nil))
			response := execute(t, handler.ListNetworks, request)
			assertCodedError(t, response, test.wantStatus, test.wantCode, "public-api-test")
			if strings.Contains(response.Body.String(), "database secret") || strings.Contains(response.Body.String(), "wrapped store") {
				t.Fatalf("internal cause leaked: %s", response.Body.String())
			}
		})
	}
}

func TestPublicAPITransactionFiltersAndBoundReachTheStore(t *testing.T) {
	walletID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	from := time.Date(2026, time.July, 10, 1, 2, 3, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	rows := []repositories.ExternalTransactionRecord{
		{ID: uuid.MustParse("60000000-0000-0000-0000-000000000001"), CreatedAt: to.Add(-time.Hour)},
		{ID: uuid.MustParse("60000000-0000-0000-0000-000000000002"), CreatedAt: to.Add(-2 * time.Hour)},
		{ID: uuid.MustParse("60000000-0000-0000-0000-000000000003"), CreatedAt: to.Add(-3 * time.Hour)},
	}
	store := &fakePublicAPIStore{transactions: rows}
	handler := newTestHandler(store)
	handler.now = func() time.Time { return from }
	values := url.Values{
		"wallet_id":    {walletID.String()},
		"network":      {networkID.String()},
		"asset":        {assetID.String()},
		"external_id":  {"customer-7"},
		"status":       {"pending"},
		"type":         {"payment"},
		"tx_hash":      {"canonical-hash"},
		"created_from": {from.Format(time.RFC3339)},
		"created_to":   {to.Format(time.RFC3339)},
		"limit":        {"2"},
	}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/transactions?"+values.Encode(), nil)
	request = withPublicAPIPrincipal(t, request)
	response := execute(t, handler.ListTransactions, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	query := store.transactionQuery
	if query.Limit != 3 ||
		query.WalletID == nil || *query.WalletID != walletID ||
		query.NetworkID == nil || *query.NetworkID != networkID ||
		query.AssetID == nil || *query.AssetID != assetID ||
		query.ExternalID != "customer-7" || query.Status != "pending" || query.Type != "payment" ||
		query.TxHash != "canonical-hash" ||
		query.CreatedFrom == nil || !query.CreatedFrom.Equal(from) ||
		query.CreatedTo == nil || !query.CreatedTo.Equal(to) {
		t.Fatalf("transaction query was not preserved: %+v", query)
	}
	document := decodeJSONDocument(t, response)
	data := document["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("page data length = %d, want 2", len(data))
	}
	if cursor, _ := document["next_cursor"].(string); cursor == "" {
		t.Fatalf("next_cursor = %#v, want one", document["next_cursor"])
	}
}

func TestPublicAPIAssetAndWalletFiltersReachTheStore(t *testing.T) {
	walletID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")
	now := time.Date(2026, time.July, 12, 10, 0, 0, 0, time.UTC)

	t.Run("asset", func(t *testing.T) {
		store := &fakePublicAPIStore{codes: map[string]uuid.UUID{"xrpl": networkID}, assets: []repositories.ExternalAssetRecord{{
			ID: assetID, Code: "usd", Network: "xrpl", NetworkID: networkID, AssetKey: "xrpl:USD:rIssuer",
			Standard: models.AssetStandardXRPLIssued,
			Identity: json.RawMessage(`{"currency":"USD","issuer":"rIssuer"}`), Name: "USD", Symbol: "USD",
			State: models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
			CreatedAt: now,
		}}}
		request := httptest.NewRequest(http.MethodGet, "/api/v1/assets?network=xrpl&code=USD&limit=5", nil)
		request = withPublicAPIPrincipal(t, request)
		response := execute(t, newTestHandler(store).ListAssets, request)
		if response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		// Only an active asset is listed, whatever the request.
		if store.assetQuery.NetworkID == nil || *store.assetQuery.NetworkID != networkID || store.assetQuery.Code != "USD" ||
			store.assetQuery.State == nil || *store.assetQuery.State != models.ChainAssetStateActive ||
			store.assetQuery.Limit != 6 {
			t.Fatalf("asset query = %+v calls=%+v", store.assetQuery, store.calls)
		}
		assertMatchesSpec(t, "listAssets", response.Code, response.Body.Bytes())
		document := decodeJSONDocument(t, response)
		asset := document["data"].([]any)[0].(map[string]any)
		if asset["code"] != "usd" || asset["network"] != "xrpl" || asset["decimals"] != nil {
			t.Fatalf("asset = %#v", asset)
		}
		if identity, _ := asset["onchain_identity"].(map[string]any); identity["currency"] != "USD" || identity["issuer"] != "rIssuer" {
			t.Fatalf("issued identity = %#v", asset["onchain_identity"])
		}
		// The sweep switch is the operator's: the public object says nothing of it.
		if capabilities := asset["capabilities"].(map[string]any); len(capabilities) != 2 ||
			capabilities["deposit"] != true || capabilities["payout"] != true {
			t.Fatalf("asset capabilities = %#v", capabilities)
		}
		for _, request := range []string{"?state=active", "?network_id=" + networkID.String()} {
			response := execute(t, newTestHandler(store).ListAssets,
				withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/assets"+request, nil)))
			if response.Code != http.StatusBadRequest {
				t.Fatalf("GET /assets%s = %d, want 400 for a parameter the API dropped", request, response.Code)
			}
		}
	})

	t.Run("native asset", func(t *testing.T) {
		store := &fakePublicAPIStore{assets: []repositories.ExternalAssetRecord{{
			ID: assetID, Code: "btc", Network: "bitcoin", NetworkID: networkID, AssetKey: "native",
			Standard: models.AssetStandardNative, Decimals: new(8), Identity: json.RawMessage(`{"kind":"native"}`),
			Name: "Bitcoin", Symbol: "BTC", State: models.ChainAssetStateActive, CreatedAt: now,
		}}}
		response := execute(t, newTestHandler(store).ListAssets,
			withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/assets", nil)))
		assertMatchesSpec(t, "listAssets", response.Code, response.Body.Bytes())
		asset := decodeJSONDocument(t, response)["data"].([]any)[0].(map[string]any)
		if identity, present := asset["onchain_identity"]; !present || identity != nil {
			t.Fatalf("a native asset's identity = %#v (present %v), want null", identity, present)
		}
	})

	t.Run("wallet", func(t *testing.T) {
		address := "bc1ptest"
		store := &fakePublicAPIStore{wallets: []repositories.DepositWalletRecord{{
			ID: walletID, NetworkID: networkID, ExternalID: "order-48291", Address: address, CreatedAt: now,
		}}}
		values := url.Values{
			"network":     {networkID.String()},
			"external_id": {"order-48291"},
			"address":     {address},
			"limit":       {"7"},
		}
		handler := newTestHandler(store)
		handler.now = func() time.Time { return now }
		request := httptest.NewRequest(http.MethodGet, "/api/v1/wallets?"+values.Encode(), nil)
		request = withPublicAPIPrincipal(t, request)
		response := execute(t, handler.ListWallets, request)
		if response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		query := store.walletQuery
		if query.NetworkID == nil || *query.NetworkID != networkID || query.ExternalID != "order-48291" ||
			query.Address != address || query.Limit != 8 {
			t.Fatalf("wallet query = %+v calls=%+v", query, store.calls)
		}
		document := decodeJSONDocument(t, response)
		wallet := document["data"].([]any)[0].(map[string]any)
		if wallet["external_id"] != "order-48291" || wallet["address"] != address || len(wallet) != 7 {
			t.Fatalf("wallet response = %#v, want its seven members", wallet)
		}
	})
}

func TestPublicAPIRejectsMalformedRequestsWithoutStoreCalls(t *testing.T) {
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	assetID := uuid.MustParse("40000000-0000-0000-0000-000000000004")

	tests := []struct {
		name    string
		handler func(*Handler) apiHandler
		request func() *http.Request
	}{
		{name: "unknown wallet field", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network":%q,"external_id":"order","unknown":true}`, networkID), true)
		}},
		{name: "trailing JSON", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network":%q,"external_id":"order"} {}`, networkID), true)
		}},
		{name: "missing content type", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			r := jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network":%q,"external_id":"order"}`, networkID), true)
			r.Header.Del("Content-Type")
			return r
		}},
		{name: "nil network", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/wallets", `{"network":"00000000-0000-0000-0000-000000000000","external_id":"order"}`, true)
		}},
		{name: "unknown address type", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network":%q,"external_id":"order","address_type":"custom_address"}`, networkID), true)
		}},
		// A legacy signature commits to no amount, so no deposit address is a p2pkh one; the rest of the body is valid.
		{name: "legacy address type", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network":%q,"external_id":"order","address_type":"p2pkh","assets":[%q]}`, networkID, assetID), true)
		}},
		{name: "amount as JSON number", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/payouts", fmt.Sprintf(`{"asset":%q,"amount":1.25,"destination":{"address":"destination","tag":null},"fee_policy":"normal","external_id":"payout-1"}`, assetID), true)
		}},
		{name: "negative amount", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/payouts", fmt.Sprintf(`{"asset":%q,"amount":"-1","destination":{"address":"destination","tag":null},"fee_policy":"normal","external_id":"payout-1"}`, assetID), true)
		}},
		{name: "exponent amount", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/payouts", fmt.Sprintf(`{"asset":%q,"amount":"1e3","destination":{"address":"destination","tag":null},"fee_policy":"normal","external_id":"payout-1"}`, assetID), true)
		}},
		{name: "leading plus amount", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/payouts", fmt.Sprintf(`{"asset":%q,"amount":"+1","destination":{"address":"destination","tag":null},"fee_policy":"normal","external_id":"payout-1"}`, assetID), true)
		}},
		{name: "leading zero amount", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/payouts", fmt.Sprintf(`{"asset":%q,"amount":"01.25","destination":{"address":"destination","tag":null},"fee_policy":"normal","external_id":"payout-1"}`, assetID), true)
		}},
		{name: "unsupported destination type", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/payouts", fmt.Sprintf(`{"asset":%q,"amount":"1","destination":{"address":"destination","type":"contract","tag":null},"fee_policy":"normal","external_id":"payout-1"}`, assetID), true)
		}},
		{name: "unsupported fee policy", handler: func(h *Handler) apiHandler { return h.CreateWithdrawal }, request: func() *http.Request {
			return jsonRequest(http.MethodPost, "/api/v1/payouts", fmt.Sprintf(`{"asset":%q,"amount":"1","destination":{"address":"destination","tag":null},"fee_policy":"priority"}`, assetID), true)
		}},
		{name: "unicode idempotency key", handler: func(h *Handler) apiHandler { return h.CreateWallet }, request: func() *http.Request {
			r := jsonRequest(http.MethodPost, "/api/v1/wallets", fmt.Sprintf(`{"network":%q,"external_id":"order","assets":[%q]}`, networkID, assetID), true)
			r.Header.Set("Idempotency-Key", "wallet-☃")
			return r
		}},
		{name: "unknown query", handler: func(h *Handler) apiHandler { return h.ListNetworks }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/networks?unknown=1", nil)
		}},
		{name: "duplicate limit", handler: func(h *Handler) apiHandler { return h.ListNetworks }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/networks?limit=1&limit=2", nil)
		}},
		{name: "invalid cursor", handler: func(h *Handler) apiHandler { return h.ListTransactions }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/transactions?cursor=not-base64", nil)
		}},
		{name: "the type nothing writes", handler: func(h *Handler) apiHandler { return h.ListTransactions }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/transactions?type=manual", nil)
		}},
		{name: "a chain state for a status", handler: func(h *Handler) apiHandler { return h.ListTransactions }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/transactions?status=confirming", nil)
		}},
		{name: "reversed time range", handler: func(h *Handler) apiHandler { return h.ListTransactions }, request: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/v1/transactions?created_from=2026-07-12T00%3A00%3A00Z&created_to=2026-07-11T00%3A00%3A00Z", nil)
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &fakePublicAPIStore{}
			handler := newTestHandler(store)
			request := withPublicAPIPrincipal(t, test.request())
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
	networkID := uuid.MustParse("30000000-0000-0000-0000-000000000003")
	store := &fakePublicAPIStore{}
	request := jsonRequest(
		http.MethodPost,
		"/api/v1/wallets",
		fmt.Sprintf(`{"network":%q,"external_id":"order","assets":[]}`, networkID),
		true,
	)
	response := execute(
		t,
		newTestHandler(store).CreateWallet,
		withPublicAPIPrincipal(t, request),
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
	request := httptest.NewRequest(method, target, nil)
	request.SetPathValue("id", id.String())
	return request
}

func withPublicAPIPrincipal(t *testing.T, request *http.Request) *http.Request {
	t.Helper()
	digest := sha256.Sum256([]byte("public-api-test-secret"))
	config := fmt.Sprintf(
		`[{"id":"public-api-test-key","sha256":%q,"scopes":["ledger:read"]}]`,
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

func newTestHandler(store Store) *Handler {
	return NewHandler(store, testWebhookConfig)
}

// The spec's BadRequest promises 400 for an unknown query parameter: a single read takes none, cursor and limit
// included, and refuses one before the store.
func TestASingleReadRefusesAnyQuery(t *testing.T) {
	id := uuid.MustParse("50000000-0000-0000-0000-000000000005")
	for operation, read := range map[string]struct {
		path    string
		handler func(*Handler) apiHandler
	}{
		"getWallet":          {"/api/v1/wallets/", func(h *Handler) apiHandler { return h.GetWallet }},
		"getTransaction":     {"/api/v1/transactions/", func(h *Handler) apiHandler { return h.GetTransaction }},
		"getPayout":          {"/api/v1/payouts/", func(h *Handler) apiHandler { return h.GetWithdrawal }},
		"getWebhookDelivery": {"/api/v1/webhook-deliveries/", func(h *Handler) apiHandler { return h.GetWebhookDelivery }},
	} {
		for _, query := range []string{"x=1", "limit=1", "cursor=x"} {
			store := &fakePublicAPIStore{}
			response := execute(t, read.handler(newTestHandler(store)),
				withPublicAPIPrincipal(t, pathRequest(http.MethodGet, read.path+id.String()+"?"+query, id)))
			body := response.Body.String()
			assertCodedError(t, response, http.StatusBadRequest, "invalid_request", "public-api-test")
			if !strings.Contains(body, `"message":"this call takes no query parameters"`) || len(store.calls) != 0 {
				t.Fatalf("%s?%s = %s with store calls %v, want the no-query refusal before any read", operation, query,
					body, store.calls)
			}
			assertMatchesSpec(t, operation, http.StatusBadRequest, []byte(body))
		}
	}
}

// The key is the caller's text: at most 100 characters of it come back, in the message and in the field, a bidi override
// as its escape.
func TestAnUnknownQueryParameterIsQuotedCut(t *testing.T) {
	for key, want := range map[string]string{
		"colour":                      "colour",
		strings.Repeat("k", 60_000):   strings.Repeat("k", 100),
		"a%E2%80%AEb":                 `a\\u202eb`,
		strings.Repeat("%D1%97", 101): strings.Repeat("ї", 100),
	} {
		store := &fakePublicAPIStore{}
		response := execute(t, newTestHandler(store).ListWallets,
			withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/wallets?"+key+"=1", nil)))
		body := assertFieldError(t, "listWallets", response, http.StatusBadRequest, "invalid_request", want)
		if !strings.Contains(body, `"message":"unsupported query parameter: \"`+want+`\""`) || len(store.calls) != 0 {
			t.Errorf("%.20s... = %.300s with store calls %v, want the key quoted as %.120s", key, body, store.calls, want)
		}
	}
}

// The two answers that carry a signing secret are never stored by a cache on the way.
func TestAnAnswerWithTheSigningSecretIsNotStored(t *testing.T) {
	endpointID := uuid.MustParse("50000000-0000-0000-0000-000000000005")
	store := &fakePublicAPIStore{webhookCreated: true, webhookEndpoint: repositories.WebhookEndpointRecord{
		ID: endpointID, URL: "https://example.com/hooks", Status: "active", SecretVersion: 1,
	}}
	handler := newTestHandler(store)
	for operation, response := range map[string]*httptest.ResponseRecorder{
		"registerWebhookEndpoint": execute(t, handler.RegisterWebhookEndpoint, withPublicAPIPrincipal(t,
			jsonRequest(http.MethodPost, "/api/v1/webhook-endpoints", `{"url":"https://example.com/hooks"}`, false))),
		"rotateWebhookEndpointSecret": execute(t, handler.RotateWebhookEndpointSecret, withPublicAPIPrincipal(t,
			pathRequest(http.MethodPost, "/api/v1/webhook-endpoints/"+endpointID.String()+"/rotate-secret", endpointID))),
	} {
		var answer struct{ Secret string }
		if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil || answer.Secret == "" ||
			response.Code/100 != 2 {
			t.Fatalf("%s = %d %s, want an answer with the secret", operation, response.Code, response.Body)
		}
		if got := response.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s answered its secret with Cache-Control %q, want no-store", operation, got)
		}
	}
}

// A description is shown as written: a character that reorders, hides or breaks it is refused before the store, as
// external_id's are; padding is trimmed and "" still clears.
func TestAWebhookDescriptionIsPlainText(t *testing.T) {
	endpointID := uuid.MustParse("50000000-0000-0000-0000-000000000005")
	send := func(t *testing.T, operation, body string) (*fakePublicAPIStore, *httptest.ResponseRecorder) {
		t.Helper()
		store := &fakePublicAPIStore{webhookEndpoint: repositories.WebhookEndpointRecord{
			ID: endpointID, URL: "https://example.com/hooks", Status: "active", SecretVersion: 1,
		}}
		handler := newTestHandler(store)
		if operation == "registerWebhookEndpoint" {
			request := jsonRequest(http.MethodPost, "/api/v1/webhook-endpoints",
				`{"url":"https://example.com/hooks",`+body[1:], false)
			return store, execute(t, handler.RegisterWebhookEndpoint, withPublicAPIPrincipal(t, request))
		}
		request := jsonRequest(http.MethodPost, "/api/v1/webhook-endpoints/"+endpointID.String(), body, false)
		request.SetPathValue("id", endpointID.String())
		return store, execute(t, handler.UpdateWebhookEndpoint, withPublicAPIPrincipal(t, request))
	}
	described := func(description string) string {
		body, err := json.Marshal(map[string]string{"description": description})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	for _, operation := range []string{"registerWebhookEndpoint", "updateWebhookEndpoint"} {
		for _, description := range []string{"a\u202eb", "a\nb", "a\u200bb", "a\u2028b", "a\ufffdb", strings.Repeat("é", 256)} {
			store, response := send(t, operation, described(description))
			assertFieldError(t, operation, response, http.StatusBadRequest, "invalid_request", "description")
			if len(store.calls) != 0 {
				t.Fatalf("%s with description %q reached the store: %v", operation, description, store.calls)
			}
		}
		// Events are read first, as before: a body with both wrong names events.
		store, response := send(t, operation, `{"events":"payout.failed","description":"a\nb"}`)
		assertFieldError(t, operation, response, http.StatusBadRequest, "invalid_request", "events")
		if len(store.calls) != 0 {
			t.Fatalf("%s with both fields wrong reached the store: %v", operation, store.calls)
		}
		for sent, stored := range map[string]string{
			" Order service ": "Order service", "": "", strings.Repeat("é", 255): strings.Repeat("é", 255),
		} {
			store, response := send(t, operation, described(sent))
			if response.Code != http.StatusOK {
				t.Fatalf("%s with description %q = %d %s, want 200", operation, sent, response.Code, response.Body)
			}
			got := store.webhookSettings
			if operation == "registerWebhookEndpoint" {
				got = []repositories.WebhookEndpointSettings{store.webhookParams[0].WebhookEndpointSettings}
			}
			if len(got) != 1 || got[0].Description == nil || *got[0].Description != stored {
				t.Fatalf("%s with description %q handed the store %+v, want %q", operation, sent, got, stored)
			}
		}
	}
}

var testWebhookConfig = config.WebhookConfig{
	SigningKey: "d2Vlay13ZWJob29rLXNpZ25pbmcta2V5LWZvci10ZXN0cw",
}
