package publicapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"fiatless/internal/config"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/internal/webhooks"
	"fiatless/internal/withdrawaldestination"

	"github.com/google/uuid"
)

// The operations idempotency keys are stored under; a payout's keeps its first path, so a stored key still replays.
const (
	createWalletOperation     = "POST /api/v1/wallets"
	createWithdrawalOperation = "POST /api/v1/withdrawals"
)

var httpAmountPattern = regexp.MustCompile(`^(?:0|[1-9][0-9]*)(?:\.[0-9]+)?$`)

// Every operation takes the authenticated project ID explicitly.
type Store interface {
	// A network or an asset a request names by its code or its id; a code resolves only to one this install runs.
	ResolveNetwork(ctx context.Context, field, reference string) (uuid.UUID, error)
	ResolveAsset(ctx context.Context, field, reference string, networkID *uuid.UUID) (uuid.UUID, error)
	ListNetworks(context.Context, repositories.NetworkListQuery) ([]repositories.ExternalNetworkRecord, error)
	ListAssets(context.Context, repositories.AssetListQuery) ([]repositories.ExternalAssetRecord, error)
	CreateDepositWallet(context.Context, repositories.IdempotencyClaim, repositories.CreateDepositWalletParams) (repositories.StoredCommandResponse, error)
	GetDepositWallet(context.Context, uuid.UUID) (*repositories.DepositWalletRecord, error)
	GetProjectBalances(context.Context, uuid.UUID) ([]repositories.ExternalProjectBalanceRecord, error)
	GetAllProjectBalances(context.Context) ([]repositories.ExternalProjectBalanceRecord, error)
	ListDepositWallets(context.Context, repositories.DepositWalletListQuery) ([]repositories.DepositWalletRecord, error)
	ListTransactions(context.Context, repositories.TransactionListQuery) ([]repositories.ExternalTransactionRecord, error)
	GetTransaction(context.Context, uuid.UUID) (*repositories.ExternalTransactionRecord, error)
	CreateQueuedWithdrawal(context.Context, repositories.IdempotencyClaim, repositories.CreateWithdrawalParams) (repositories.StoredCommandResponse, error)
	GetWithdrawalDestinationDescriptor(context.Context, uuid.UUID) (repositories.WithdrawalDestinationDescriptor, error)
	GetWithdrawal(context.Context, uuid.UUID) (*repositories.WithdrawalRecord, error)
	ListWithdrawals(context.Context, repositories.WithdrawalListQuery) ([]repositories.WithdrawalRecord, error)
	RegisterWebhookEndpoint(context.Context, repositories.RegisterWebhookEndpointParams) (repositories.WebhookEndpointRecord, bool, error)
	ListWebhookEndpoints(context.Context, repositories.WebhookEndpointListQuery) ([]repositories.WebhookEndpointRecord, error)
	UpdateWebhookEndpoint(context.Context, uuid.UUID, repositories.WebhookEndpointSettings, string) (repositories.WebhookEndpointRecord, error)
	DisableWebhookEndpoint(context.Context, uuid.UUID, string) (repositories.WebhookEndpointRecord, error)
	RotateWebhookEndpointSecret(context.Context, uuid.UUID, string) (repositories.WebhookEndpointRecord, error)
	SendWebhookTestEvent(context.Context, uuid.UUID, string) (repositories.WebhookDeliveryRecord, error)
	ListWebhookDeliveries(context.Context, repositories.WebhookDeliveryListQuery) ([]repositories.WebhookDeliveryRecord, error)
	GetWebhookDelivery(context.Context, uuid.UUID) (repositories.WebhookDeliveryDetail, error)
	ReplayWebhookDelivery(context.Context, uuid.UUID, string) (repositories.WebhookDeliveryRecord, bool, error)
}

var _ Store = (*repositories.SQLExternalAPIStore)(nil)

type Handler struct {
	store         Store
	now           func() time.Time
	webhookSigner *webhooks.Signer
}

func (Handler) String() string   { return "publicapi.Handler{redacted}" }
func (Handler) GoString() string { return "publicapi.Handler{redacted}" }

// Without a valid signing key no handler is built: an endpoint registered then would never get its secret.
func NewHandler(
	store Store,
	webhookConfiguration config.WebhookConfig,
) *Handler {
	key, err := webhookConfiguration.DecodedSigningKey()
	if err != nil {
		panic(fmt.Errorf("decode webhook signing key: %w", err))
	}
	signer, err := webhooks.NewSigner(key)
	if err != nil {
		panic(fmt.Errorf("initialize webhook signer: %w", err))
	}
	return &Handler{store: store, now: time.Now, webhookSigner: signer}
}

// Authorization and scopes are the server middleware's job, not this router's.
func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/networks", adaptError(h.ListNetworks))
	router.Handle("GET /api/v1/assets", adaptError(h.ListAssets))
	router.Handle("POST /api/v1/wallets", adaptError(h.CreateWallet))
	router.Handle("GET /api/v1/wallets", adaptError(h.ListWallets))
	router.Handle("GET /api/v1/wallets/{id}", adaptError(h.GetWallet))
	router.Handle("GET /api/v1/balances", adaptError(h.ListBalances))
	router.Handle("GET /api/v1/transactions", adaptError(h.ListTransactions))
	router.Handle("GET /api/v1/transactions/{id}", adaptError(h.GetTransaction))
	router.Handle("POST /api/v1/payouts", adaptError(h.CreateWithdrawal))
	router.Handle("GET /api/v1/payouts", adaptError(h.ListWithdrawals))
	router.Handle("GET /api/v1/payouts/{id}", adaptError(h.GetWithdrawal))
	router.Handle("POST /api/v1/webhook-endpoints", adaptError(h.RegisterWebhookEndpoint))
	router.Handle("GET /api/v1/webhook-endpoints", adaptError(h.ListWebhookEndpoints))
	router.Handle("POST /api/v1/webhook-endpoints/{id}", adaptError(h.UpdateWebhookEndpoint))
	router.Handle("POST /api/v1/webhook-endpoints/{id}/disable", adaptError(h.DisableWebhookEndpoint))
	router.Handle("POST /api/v1/webhook-endpoints/{id}/rotate-secret", adaptError(h.RotateWebhookEndpointSecret))
	router.Handle("POST /api/v1/webhook-endpoints/{id}/test", adaptError(h.SendWebhookTestEvent))
	router.Handle("GET /api/v1/webhook-deliveries", adaptError(h.ListWebhookDeliveries))
	router.Handle("GET /api/v1/webhook-deliveries/{id}", adaptError(h.GetWebhookDelivery))
	router.Handle("POST /api/v1/webhook-deliveries/{id}/replay", adaptError(h.ReplayWebhookDelivery))
}

func (h *Handler) ListNetworks(w http.ResponseWriter, r *http.Request) error {
	return listPage(h, w, r,
		func(ctx context.Context, cursor *repositories.PageCursor, limit int) ([]repositories.ExternalNetworkRecord, error) {
			return h.store.ListNetworks(ctx, repositories.NetworkListQuery{Cursor: cursor, Limit: limit})
		},
		func(record repositories.ExternalNetworkRecord) (time.Time, uuid.UUID) {
			return record.CreatedAt, record.ID
		},
		toNetworkResponse,
	)
}

func (h *Handler) ListAssets(w http.ResponseWriter, r *http.Request) error {
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	values, err := queryValues(r)
	if err != nil {
		return err
	}
	if err := validateQuery(values, "network", "code"); err != nil {
		return err
	}
	page, err := parsePage(values)
	if err != nil {
		return err
	}
	// Only an active asset can be used; the other states are the operator's.
	active := models.ChainAssetStateActive
	query := repositories.AssetListQuery{State: &active, Cursor: page.Cursor, Limit: page.Limit + 1}
	if query.NetworkID, err = h.networkFilter(r.Context(), values); err != nil {
		return err
	}
	if raw, ok := singleQueryValue(values, "code"); ok {
		if err := validatePlainValue(raw, maximumCodeLength); err != nil {
			return invalidField("code", err)
		}
		query.Code = raw
	}
	records, err := h.store.ListAssets(r.Context(), query)
	if err != nil {
		return err
	}
	records, next := paginate(records, page.Limit, func(record repositories.ExternalAssetRecord) (time.Time, uuid.UUID) {
		return record.CreatedAt, record.ID
	})
	responses := make([]assetResponse, 0, len(records))
	for _, record := range records {
		responses = append(responses, toAssetResponse(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, next))
}

func (h *Handler) CreateWallet(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	var request createWalletRequest
	if err := decodeStrictJSON(w, r, &request); err != nil {
		return err
	}
	if err := normalizeAndValidateWalletRequest(&request); err != nil {
		return err
	}
	// Optional: the network and external_id replay a retry at any age, the key for 24 hours only.
	key, err := optionalIdempotencyKey(r)
	if err != nil {
		return err
	}
	networkID, err := h.resolveNetwork(r.Context(), "network", request.Network)
	if err != nil {
		return err
	}
	assetIDs, err := h.walletAssets(r.Context(), networkID, request.Assets)
	if err != nil {
		return err
	}
	// Hashed by the ids: a replay naming the network or its assets by code or by id is the same request.
	request.Network = networkID.String()
	request.Assets = nil
	for _, assetID := range assetIDs {
		request.Assets = append(request.Assets, assetID.String())
	}
	hash, err := canonicalRequestHash(request)
	if err != nil {
		return err
	}
	stored, err := h.store.CreateDepositWallet(r.Context(), newIdempotencyClaim(key, createWalletOperation, hash),
		repositories.CreateDepositWalletParams{
			NetworkID:   networkID,
			ExternalID:  request.ExternalID,
			AssetIDs:    assetIDs,
			AllAssets:   len(assetIDs) == 0,
			RequestedBy: principal.KeyID(),
		})
	if err != nil {
		return err
	}
	return writeStoredCommand(w, stored)
}

// The ids of the assets a wallet request names on its network, sorted and each once; none for every asset.
func (h *Handler) walletAssets(ctx context.Context, networkID uuid.UUID, references []string) ([]uuid.UUID, error) {
	ids := make([]uuid.UUID, 0, len(references))
	for _, reference := range references {
		id, err := h.store.ResolveAsset(ctx, "assets", reference, &networkID)
		if errors.Is(err, repositories.ErrUnknownCode) {
			return nil, h.unknownWalletAsset(ctx, networkID, reference)
		}
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(ids), nil
}

// A code naming no asset of the network: the refusal names the codes it takes deposits in.
func (h *Handler) unknownWalletAsset(ctx context.Context, networkID uuid.UUID, reference string) error {
	active := models.ChainAssetStateActive
	assets, err := h.store.ListAssets(ctx, repositories.AssetListQuery{
		NetworkID: &networkID, State: &active, Limit: maximumWalletAssets})
	if err != nil {
		return err
	}
	var codes []string
	for _, asset := range assets {
		if asset.DepositEnabled {
			codes = append(codes, asset.Code)
		}
	}
	slices.Sort(codes)
	message := "assets names " + strconv.Quote(reference) + ", no asset this network takes deposits in"
	if len(codes) > 0 {
		message += "; it takes " + strings.Join(slices.Compact(codes), ", ")
	}
	return fieldError("assets", message, nil)
}

func (h *Handler) ListWallets(w http.ResponseWriter, r *http.Request) error {
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	values, err := queryValues(r)
	if err != nil {
		return err
	}
	if err := validateQuery(values, "network", "external_id", "address"); err != nil {
		return err
	}
	page, err := parsePage(values)
	if err != nil {
		return err
	}
	query := repositories.DepositWalletListQuery{Cursor: page.Cursor, Limit: page.Limit + 1}
	if query.NetworkID, err = h.networkFilter(r.Context(), values); err != nil {
		return err
	}
	if raw, ok := singleQueryValue(values, "external_id"); ok {
		if err := validatePlainValue(raw, 255); err != nil {
			return invalidField("external_id", err)
		}
		query.ExternalID = raw
	}
	if raw, ok := singleQueryValue(values, "address"); ok {
		if err := validatePlainValue(raw, 512); err != nil {
			return invalidField("address", err)
		}
		query.Address = raw
	}
	records, err := h.store.ListDepositWallets(r.Context(), query)
	if err != nil {
		return err
	}
	records, next := paginate(records, page.Limit, func(record repositories.DepositWalletRecord) (time.Time, uuid.UUID) {
		return record.CreatedAt, record.ID
	})
	responses := make([]walletResponse, 0, len(records))
	for _, record := range records {
		responses = append(responses, toWalletResponse(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, next))
}

func (h *Handler) GetWallet(w http.ResponseWriter, r *http.Request) error {
	return getByID(w, r, h.store.GetDepositWallet, toWalletResponse)
}

// Unpaginated: the allowlist bounds the row count.
func (h *Handler) ListBalances(w http.ResponseWriter, r *http.Request) error {
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	values, err := queryValues(r)
	if err != nil {
		return err
	}
	if err := validateQuery(values, "network"); err != nil {
		return err
	}
	networkID, err := h.networkFilter(r.Context(), values)
	if err != nil {
		return err
	}
	var records []repositories.ExternalProjectBalanceRecord
	if networkID == nil {
		records, err = h.store.GetAllProjectBalances(r.Context())
	} else {
		records, err = h.store.GetProjectBalances(r.Context(), *networkID)
	}
	if err != nil {
		return err
	}
	balances := make([]projectBalanceResponse, 0, len(records))
	for _, record := range records {
		balances = append(balances, toProjectBalanceResponse(record))
	}
	return writeJSON(w, http.StatusOK, balancesResponse{Data: balances})
}

func (h *Handler) ListTransactions(w http.ResponseWriter, r *http.Request) error {
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	values, err := queryValues(r)
	if err != nil {
		return err
	}
	if err := validateQuery(
		values,
		"wallet_id",
		"network",
		"asset",
		"status",
		"source",
		"scanner_stale",
		"tx_hash",
		"created_from",
		"created_to",
	); err != nil {
		return err
	}
	page, err := parsePage(values)
	if err != nil {
		return err
	}
	query := repositories.TransactionListQuery{Cursor: page.Cursor, Limit: page.Limit + 1}
	if raw, ok := singleQueryValue(values, "wallet_id"); ok {
		walletID, err := parseNonzeroUUID(raw)
		if err != nil {
			return invalidField("wallet_id", err)
		}
		query.WalletID = &walletID
	}
	if query.NetworkID, err = h.networkFilter(r.Context(), values); err != nil {
		return err
	}
	if raw, ok := singleQueryValue(values, "asset"); ok {
		if err := validatePlainValue(raw, maximumCodeLength); err != nil {
			return invalidField("asset", err)
		}
		assetID, err := h.store.ResolveAsset(r.Context(), "asset", raw, query.NetworkID)
		if err != nil {
			return err
		}
		query.AssetID = &assetID
	}
	if raw, ok := singleQueryValue(values, "status"); ok {
		if !validTransactionState(raw) {
			return invalidField("status", nil)
		}
		state := models.ChainTransactionState(raw)
		query.State = &state
	}
	if raw, ok := singleQueryValue(values, "source"); ok {
		switch raw {
		case "deposit", "withdrawal", "sweep", "manual":
		default:
			return invalidField("source", nil)
		}
		query.Source = raw
	}
	if raw, ok := singleQueryValue(values, "scanner_stale"); ok {
		if raw != "true" && raw != "false" {
			return invalidField("scanner_stale", nil)
		}
		stale, _ := strconv.ParseBool(raw)
		query.ScannerStale = &stale
	}
	if raw, ok := singleQueryValue(values, "tx_hash"); ok {
		if err := validatePlainValue(raw, 512); err != nil {
			return invalidField("tx_hash", err)
		}
		query.TxHash = raw
	}
	if query.CreatedFrom, query.CreatedTo, err = createdWindow(values); err != nil {
		return err
	}
	records, err := h.store.ListTransactions(r.Context(), query)
	if err != nil {
		return err
	}
	records, next := paginate(records, page.Limit, func(record repositories.ExternalTransactionRecord) (time.Time, uuid.UUID) {
		return record.CreatedAt, record.ID
	})
	responses := make([]transactionResponse, 0, len(records))
	for _, record := range records {
		responses = append(responses, toTransactionResponse(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, next))
}

func (h *Handler) GetTransaction(w http.ResponseWriter, r *http.Request) error {
	return getByID(w, r, h.store.GetTransaction, toTransactionResponse)
}

func (h *Handler) CreateWithdrawal(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	var request createWithdrawalRequest
	if err := decodeStrictJSON(w, r, &request); err != nil {
		return err
	}
	amount, err := normalizeAndValidateWithdrawalRequest(&request)
	if err != nil {
		return err
	}
	// Optional: the required external_id replays a retry at any age, the key for 24 hours only.
	key, err := optionalIdempotencyKey(r)
	if err != nil {
		return err
	}
	var networkID *uuid.UUID
	if request.Network != "" {
		resolved, err := h.resolveNetwork(r.Context(), "network", request.Network)
		if err != nil {
			return err
		}
		networkID = &resolved
	}
	assetID, err := h.store.ResolveAsset(r.Context(), "asset", request.Asset, networkID)
	if err != nil {
		return err
	}
	descriptor, err := h.store.GetWithdrawalDestinationDescriptor(r.Context(), assetID)
	if err != nil {
		return err
	}
	// An asset named by its id still pays on the network the request names, or on none.
	if networkID != nil && *networkID != descriptor.NetworkID {
		return invalidField("asset", errors.New("names no asset on the network the request names"))
	}
	if request.FeePolicy != string(models.WithdrawalFeePolicyNormal) && !withdrawaldestination.TakesFeePolicy(descriptor.ChainCode) {
		return invalidField("fee_policy", errors.New("only an EVM network's payout takes slow or fast"))
	}
	validatedDestination, err := withdrawaldestination.Validate(withdrawaldestination.Config{
		ChainCode:       descriptor.ChainCode,
		Network:         descriptor.Network,
		AssetStandard:   descriptor.AssetStandard,
		DestinationType: withdrawaldestination.DestinationTypeFor(descriptor.AssetStandard),
		Address:         request.Destination.Address,
		Tag:             request.Destination.Tag,
	})
	if err != nil {
		return invalidField(destinationField(err), err)
	}
	request.Destination.Address = validatedDestination.CanonicalAddress
	request.Destination.Tag = validatedDestination.Tag
	// Hashed by the ids: naming the network and the asset by code, by id, or the network not at all is one request.
	request.Network, request.Asset = descriptor.NetworkID.String(), assetID.String()
	hash, err := canonicalRequestHash(request)
	if err != nil {
		return err
	}
	claim := newIdempotencyClaim(key, createWithdrawalOperation, hash)
	stored, err := h.store.CreateQueuedWithdrawal(r.Context(), claim, repositories.CreateWithdrawalParams{
		AssetID:            assetID,
		Amount:             amount,
		DestinationAddress: request.Destination.Address,
		DestinationTag:     request.Destination.Tag,
		FeePolicy:          request.FeePolicy,
		RequestedBy:        principal.KeyID(),
		ExternalID:         &request.ExternalID,
	})
	if err != nil {
		return err
	}
	// A repeat, by its key or its external_id, answers with the payout as it is now, as getPayout does.
	if stored.Replayed {
		record, err := h.store.GetWithdrawal(r.Context(), stored.ResourceID)
		if err != nil {
			return err
		}
		if stored.Body, err = json.Marshal(toWithdrawalResponse(*record)); err != nil {
			return err
		}
	}
	return writeStoredCommand(w, stored)
}

func (h *Handler) GetWithdrawal(w http.ResponseWriter, r *http.Request) error {
	return getByID(w, r, h.store.GetWithdrawal, toWithdrawalResponse)
}

func (h *Handler) ListWithdrawals(w http.ResponseWriter, r *http.Request) error {
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	values, err := queryValues(r)
	if err != nil {
		return err
	}
	if err := validateQuery(values, "external_id", "status", "network", "asset", "created_from", "created_to"); err != nil {
		return err
	}
	page, err := parsePage(values)
	if err != nil {
		return err
	}
	query := repositories.WithdrawalListQuery{Cursor: page.Cursor, Limit: page.Limit + 1}
	if raw, ok := singleQueryValue(values, "external_id"); ok {
		if err := validatePlainValue(raw, 255); err != nil {
			return invalidField("external_id", err)
		}
		query.ExternalID = raw
	}
	if raw, ok := singleQueryValue(values, "status"); ok {
		switch raw {
		case "queued", "signing", "broadcast", "confirming", "confirmed", "failed", "reorged":
		default:
			return invalidField("status", nil)
		}
		query.Status = raw
	}
	if query.NetworkID, err = h.networkFilter(r.Context(), values); err != nil {
		return err
	}
	if raw, ok := singleQueryValue(values, "asset"); ok {
		if err := validatePlainValue(raw, maximumCodeLength); err != nil {
			return invalidField("asset", err)
		}
		assetID, err := h.store.ResolveAsset(r.Context(), "asset", raw, query.NetworkID)
		if err != nil {
			return err
		}
		query.AssetID = &assetID
	}
	if query.CreatedFrom, query.CreatedTo, err = createdWindow(values); err != nil {
		return err
	}
	records, err := h.store.ListWithdrawals(r.Context(), query)
	if err != nil {
		return err
	}
	records, next := paginate(records, page.Limit, func(record repositories.WithdrawalRecord) (time.Time, uuid.UUID) {
		return record.CreatedAt, record.ID
	})
	responses := make([]withdrawalResponse, 0, len(records))
	for _, record := range records {
		responses = append(responses, toWithdrawalResponse(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, next))
}

// A list's created_from (inclusive) and created_to (exclusive), in UTC; the first must come before the second.
func createdWindow(values url.Values) (from, to *time.Time, err error) {
	for _, bound := range []struct {
		field string
		into  **time.Time
	}{{"created_from", &from}, {"created_to", &to}} {
		if raw, ok := singleQueryValue(values, bound.field); ok {
			parsed, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return nil, nil, invalidField(bound.field, err)
			}
			parsed = parsed.UTC()
			*bound.into = &parsed
		}
	}
	if from != nil && to != nil && !from.Before(*to) {
		return nil, nil, invalidField("created_from", errors.New("must be before created_to"))
	}
	return from, to, nil
}

func normalizeAndValidateWalletRequest(request *createWalletRequest) error {
	if err := validatePlainValue(request.Network, maximumCodeLength); err != nil {
		return invalidField("network", err)
	}
	if err := validatePlainValue(request.ExternalID, 255); err != nil {
		return invalidField("external_id", err)
	}
	if request.Assets != nil && len(request.Assets) == 0 {
		return invalidField("assets", errors.New("name at least one asset, or leave assets out for every asset"))
	}
	if len(request.Assets) > maximumWalletAssets {
		return invalidField("assets", errors.New("too many assets"))
	}
	for _, asset := range request.Assets {
		if err := validatePlainValue(asset, maximumCodeLength); err != nil {
			return invalidField("assets", err)
		}
	}
	return nil
}

const maximumWalletAssets = 100

// The default fee_policy is applied here, before the request hash and the external_id comparison read it.
func normalizeAndValidateWithdrawalRequest(request *createWithdrawalRequest) (ledger.ExactAmount, error) {
	if request.Network != "" {
		if err := validatePlainValue(request.Network, maximumCodeLength); err != nil {
			return ledger.ExactAmount{}, invalidField("network", err)
		}
	}
	if err := validatePlainValue(request.Asset, maximumCodeLength); err != nil {
		return ledger.ExactAmount{}, invalidField("asset", err)
	}
	if !httpAmountPattern.MatchString(request.Amount) {
		return ledger.ExactAmount{}, invalidField("amount", errors.New("must be a plain unsigned decimal string"))
	}
	amount, err := ledger.ParseExactAmount(request.Amount)
	if err != nil || amount.Cmp(ledger.ExactAmount{}) <= 0 {
		return ledger.ExactAmount{}, invalidField("amount", err)
	}
	request.Amount = amount.String()
	if err := validatePlainValue(request.Destination.Address, 512); err != nil {
		return ledger.ExactAmount{}, invalidField("destination.address", err)
	}
	if request.Destination.Tag != nil && (*request.Destination.Tag < 0 || *request.Destination.Tag > 4_294_967_295) {
		return ledger.ExactAmount{}, invalidField("destination.tag", nil)
	}
	if request.FeePolicy == "" {
		request.FeePolicy = string(models.WithdrawalFeePolicyNormal)
	}
	if !models.WithdrawalFeePolicy(request.FeePolicy).Valid() {
		return ledger.ExactAmount{}, invalidField("fee_policy", nil)
	}
	if err := validatePlainValue(request.ExternalID, 255); err != nil {
		return ledger.ExactAmount{}, invalidField("external_id", err)
	}
	return amount, nil
}

func paginate[T any](records []T, limit int, position func(T) (time.Time, uuid.UUID)) ([]T, *string) {
	if len(records) <= limit {
		if records == nil {
			records = make([]T, 0)
		}
		return records, nil
	}
	records = records[:limit]
	createdAt, id := position(records[len(records)-1])
	next := encodePageCursor(repositories.PageCursor{CreatedAt: createdAt, ID: id})
	return records, &next
}

func newPageEnvelope[T any](data []T, next *string) pageEnvelope[T] {
	return pageEnvelope[T]{Data: data, NextCursor: next}
}

func getByID[R, P any](
	w http.ResponseWriter,
	r *http.Request,
	load func(ctx context.Context, id uuid.UUID) (*R, error),
	respond func(R) P,
) error {
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	record, err := load(r.Context(), id)
	if err != nil {
		return err
	}
	if record == nil {
		return repositories.ErrExternalAPINotFound
	}
	return writeJSON(w, http.StatusOK, respond(*record))
}

func listPage[R, P any](
	h *Handler,
	w http.ResponseWriter,
	r *http.Request,
	load func(ctx context.Context, cursor *repositories.PageCursor, limit int) ([]R, error),
	position func(R) (time.Time, uuid.UUID),
	respond func(R) P,
) error {
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	values, err := queryValues(r)
	if err != nil {
		return err
	}
	if err := validateQuery(values); err != nil {
		return err
	}
	page, err := parsePage(values)
	if err != nil {
		return err
	}
	records, err := load(r.Context(), page.Cursor, page.Limit+1)
	if err != nil {
		return err
	}
	records, next := paginate(records, page.Limit, position)
	responses := make([]P, 0, len(records))
	for _, record := range records {
		responses = append(responses, respond(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, next))
}

func pathID(r *http.Request) (uuid.UUID, error) {
	id, err := parseNonzeroUUID(r.PathValue("id"))
	if err != nil {
		return uuid.Nil, invalidField("id", err)
	}
	return id, nil
}

// A chain code or a coin code fits it, as chains.code and coins.code do; a UUID's 36 characters do too.
const maximumCodeLength = 100

// The network a list is filtered by, named by its code or its id; nil when the request names none.
func (h *Handler) networkFilter(ctx context.Context, values url.Values) (*uuid.UUID, error) {
	raw, ok := singleQueryValue(values, "network")
	if !ok {
		return nil, nil
	}
	networkID, err := h.resolveNetwork(ctx, "network", raw)
	if err != nil {
		return nil, err
	}
	return &networkID, nil
}

func (h *Handler) resolveNetwork(ctx context.Context, field, reference string) (uuid.UUID, error) {
	if err := validatePlainValue(reference, maximumCodeLength); err != nil {
		return uuid.Nil, invalidField(field, err)
	}
	return h.store.ResolveNetwork(ctx, field, reference)
}

func parseNonzeroUUID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, errors.New("must be a non-zero UUID")
	}
	return id, nil
}

func invalidField(field string, cause error) error {
	return fieldError(field, "invalid request field: "+field, cause)
}

// The member of the request's destination a refusal is about.
func destinationField(err error) string {
	switch {
	case errors.Is(err, withdrawaldestination.ErrTagNotAllowed), errors.Is(err, withdrawaldestination.ErrInvalidTag):
		return "destination.tag"
	case errors.Is(err, withdrawaldestination.ErrInvalidAddress), errors.Is(err, withdrawaldestination.ErrWrongNetwork),
		errors.Is(err, withdrawaldestination.ErrUnsupportedType), errors.Is(err, withdrawaldestination.ErrInvalidChecksum),
		errors.Is(err, withdrawaldestination.ErrUnsafeDestination):
		return "destination.address"
	default:
		return "destination"
	}
}

// maxLength counts characters, as the spec's maxLength and a varchar column do.
func validatePlainValue(value string, maxLength int) error {
	if value == "" || value != strings.TrimSpace(value) || utf8.RuneCountInString(value) > maxLength {
		return errors.New("value is missing, padded, or too long")
	}
	if !utf8.ValidString(value) {
		return errors.New("value is not UTF-8")
	}
	for _, character := range value {
		// Cf holds the bidi controls and the zero-width characters, which reorder or hide what a reader sees.
		if unicode.In(character, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return errors.New("value contains a control, format or separator character")
		}
	}
	return nil
}

func validTransactionState(value string) bool {
	switch models.ChainTransactionState(value) {
	case models.ChainTransactionStateDetected,
		models.ChainTransactionStateConfirming,
		models.ChainTransactionStateConfirmed,
		models.ChainTransactionStateReverted:
		return true
	default:
		return false
	}
}
