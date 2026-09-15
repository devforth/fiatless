package publicapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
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

const (
	createWalletOperation     = "POST /api/v1/wallets"
	createWithdrawalOperation = "POST /api/v1/withdrawals"
	listNetworksOperation     = "GET /api/v1/networks"
	listAssetsOperation       = "GET /api/v1/assets"
	listWalletsOperation      = "GET /api/v1/wallets"
	listTransactionsOperation = "GET /api/v1/transactions"
)

var httpAmountPattern = regexp.MustCompile(`^(?:0|[1-9][0-9]*)(?:\.[0-9]+)?$`)

// Store is the complete persistence boundary used by the chain-neutral HTTP
// module. Every operation receives the authenticated project ID explicitly.
type Store interface {
	ListNetworks(context.Context, uuid.UUID, repositories.NetworkListQuery) ([]repositories.ExternalNetworkRecord, error)
	ListAssets(context.Context, uuid.UUID, repositories.AssetListQuery) ([]repositories.ExternalAssetRecord, error)
	CreateQueuedDepositWallet(context.Context, uuid.UUID, repositories.IdempotencyClaim, repositories.CreateDepositWalletParams) (repositories.StoredCommandResponse, error)
	GetDepositWallet(context.Context, uuid.UUID, uuid.UUID) (*repositories.DepositWalletRecord, error)
	GetProjectBalances(context.Context, uuid.UUID, uuid.UUID) ([]repositories.ExternalProjectBalanceRecord, error)
	ListDepositWallets(context.Context, uuid.UUID, repositories.DepositWalletListQuery) ([]repositories.DepositWalletRecord, error)
	ListTransactions(context.Context, uuid.UUID, repositories.TransactionListQuery) ([]repositories.ExternalTransactionRecord, error)
	GetTransaction(context.Context, uuid.UUID, uuid.UUID) (*repositories.ExternalTransactionRecord, error)
	CreateQueuedWithdrawal(context.Context, uuid.UUID, repositories.IdempotencyClaim, repositories.CreateWithdrawalParams) (repositories.StoredCommandResponse, error)
	GetWithdrawalDestinationDescriptor(context.Context, uuid.UUID, uuid.UUID) (repositories.WithdrawalDestinationDescriptor, error)
	GetWithdrawal(context.Context, uuid.UUID, uuid.UUID) (*repositories.WithdrawalRecord, error)
	RegisterWebhookEndpoint(context.Context, uuid.UUID, repositories.RegisterWebhookEndpointParams) (repositories.WebhookEndpointRecord, bool, error)
	ListWebhookEndpoints(context.Context, uuid.UUID, repositories.WebhookEndpointListQuery) ([]repositories.WebhookEndpointRecord, error)
	DisableWebhookEndpoint(context.Context, uuid.UUID, uuid.UUID, string) (repositories.WebhookEndpointRecord, error)
	RotateWebhookEndpointSecret(context.Context, uuid.UUID, uuid.UUID) (repositories.WebhookEndpointRecord, error)
	ListWebhookDeliveries(context.Context, uuid.UUID, repositories.WebhookDeliveryListQuery) ([]repositories.WebhookDeliveryRecord, error)
	ReplayWebhookDelivery(context.Context, uuid.UUID, uuid.UUID, string) (repositories.WebhookDeliveryRecord, bool, error)
}

var _ Store = (*repositories.SQLExternalAPIStore)(nil)

type Handler struct {
	store   Store
	cursors cursorCodec
	now     func() time.Time
	// webhookSigner is nil when the deployment configures no signing key. The
	// webhook routes then refuse rather than registering destinations that
	// could never receive an authenticated callback.
	webhookSigner *webhooks.Signer
}

func (Handler) String() string   { return "publicapi.Handler{redacted}" }
func (Handler) GoString() string { return "publicapi.Handler{redacted}" }

// NewHandler requires the deployment-owned cursor configuration so no
// composition root can issue unsigned cursors. An unconfigured webhook key is
// valid: the webhook routes then answer 503.
func NewHandler(
	store Store,
	cursorConfiguration config.APICursorConfig,
	webhookConfiguration config.WebhookConfig,
) *Handler {
	cursors, err := newCursorCodec(cursorConfiguration)
	if err != nil {
		panic(fmt.Errorf("initialize public API cursor codec: %w", err))
	}
	handler := &Handler{store: store, cursors: cursors, now: time.Now}
	if webhookConfiguration.Enabled() {
		key, err := webhookConfiguration.DecodedSigningKey()
		if err != nil {
			panic(fmt.Errorf("decode webhook signing key: %w", err))
		}
		signer, err := webhooks.NewSigner(key)
		if err != nil {
			panic(fmt.Errorf("initialize webhook signer: %w", err))
		}
		handler.webhookSigner = signer
	}
	return handler
}

// Register mounts only the chain-neutral public contract. Authorization and
// scopes remain the outer server middleware's responsibility.
func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/networks", adaptError(h.ListNetworks))
	router.Handle("GET /api/v1/assets", adaptError(h.ListAssets))
	router.Handle("POST /api/v1/wallets", adaptError(h.CreateWallet))
	router.Handle("GET /api/v1/wallets", adaptError(h.ListWallets))
	router.Handle("GET /api/v1/wallets/{id}", adaptError(h.GetWallet))
	// Balances are project scoped, and the resource says so; there is no
	// per-wallet balance the ledger can produce.
	router.Handle("GET /api/v1/balances", adaptError(h.ListBalances))
	router.Handle("GET /api/v1/transactions", adaptError(h.ListTransactions))
	router.Handle("GET /api/v1/transactions/{id}", adaptError(h.GetTransaction))
	router.Handle("POST /api/v1/withdrawals", adaptError(h.CreateWithdrawal))
	router.Handle("GET /api/v1/withdrawals/{id}", adaptError(h.GetWithdrawal))
	router.Handle("POST /api/v1/webhook-endpoints", adaptError(h.RegisterWebhookEndpoint))
	router.Handle("GET /api/v1/webhook-endpoints", adaptError(h.ListWebhookEndpoints))
	router.Handle("POST /api/v1/webhook-endpoints/{id}/disable", adaptError(h.DisableWebhookEndpoint))
	router.Handle("POST /api/v1/webhook-endpoints/{id}/rotate-secret", adaptError(h.RotateWebhookEndpointSecret))
	router.Handle("GET /api/v1/webhook-deliveries", adaptError(h.ListWebhookDeliveries))
	router.Handle("POST /api/v1/webhook-deliveries/{id}/replay", adaptError(h.ReplayWebhookDelivery))
}

func (h *Handler) ListNetworks(w http.ResponseWriter, r *http.Request) error {
	return listPage(h, w, r, listNetworksOperation,
		func(ctx context.Context, projectID uuid.UUID, cursor *repositories.PageCursor, limit int) ([]repositories.ExternalNetworkRecord, error) {
			return h.store.ListNetworks(ctx, projectID, repositories.NetworkListQuery{Cursor: cursor, Limit: limit})
		},
		func(record repositories.ExternalNetworkRecord) (time.Time, uuid.UUID) {
			return record.CreatedAt, record.ID
		},
		toNetworkResponse,
	)
}

func (h *Handler) ListAssets(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	values := r.URL.Query()
	if err := validateQuery(values, "network_id", "state"); err != nil {
		return err
	}
	scope := cursorRequestScope(principal.ProjectID(), listAssetsOperation, values)
	page, err := parsePage(values, h.cursors, scope, h.now())
	if err != nil {
		return err
	}
	query := repositories.AssetListQuery{Cursor: page.Cursor, Limit: page.Limit + 1}
	if raw, ok := singleQueryValue(values, "network_id"); ok {
		networkID, err := parseNonzeroUUID(raw)
		if err != nil {
			return invalidField("network_id", err)
		}
		query.NetworkID = &networkID
	}
	if raw, ok := singleQueryValue(values, "state"); ok {
		if !validAssetState(raw) {
			return invalidField("state", nil)
		}
		state := models.ChainAssetLifecycleState(raw)
		query.State = &state
	}
	records, err := h.store.ListAssets(r.Context(), principal.ProjectID(), query)
	if err != nil {
		return err
	}
	records, nextCursor, err := paginate(records, page.Limit, h.cursors, scope, h.now(), func(record repositories.ExternalAssetRecord) (time.Time, uuid.UUID) {
		return record.CreatedAt, record.ID
	})
	if err != nil {
		return err
	}
	responses := make([]assetResponse, 0, len(records))
	for _, record := range records {
		responses = append(responses, toAssetResponse(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, nextCursor))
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
	hash, err := canonicalRequestHash(request)
	if err != nil {
		return err
	}
	claim, err := idempotencyClaim(r, createWalletOperation, hash)
	if err != nil {
		return err
	}
	stored, err := h.store.CreateQueuedDepositWallet(r.Context(), principal.ProjectID(), claim, repositories.CreateDepositWalletParams{
		NetworkID:   request.NetworkID,
		ExternalID:  request.ExternalID,
		AddressType: request.AddressType,
		AssetIDs:    append([]uuid.UUID(nil), request.AssetIDs...),
		RequestedBy: principal.KeyID(),
	})
	if err != nil {
		return err
	}
	return writeStoredCommand(w, stored)
}

func (h *Handler) ListWallets(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	values := r.URL.Query()
	if err := validateQuery(values, "network_id", "external_id", "status"); err != nil {
		return err
	}
	scope := cursorRequestScope(principal.ProjectID(), listWalletsOperation, values)
	page, err := parsePage(values, h.cursors, scope, h.now())
	if err != nil {
		return err
	}
	query := repositories.DepositWalletListQuery{Cursor: page.Cursor, Limit: page.Limit + 1}
	if raw, ok := singleQueryValue(values, "network_id"); ok {
		networkID, err := parseNonzeroUUID(raw)
		if err != nil {
			return invalidField("network_id", err)
		}
		query.NetworkID = &networkID
	}
	if raw, ok := singleQueryValue(values, "external_id"); ok {
		if err := validatePlainValue(raw, 255); err != nil {
			return invalidField("external_id", err)
		}
		query.ExternalID = raw
	}
	if raw, ok := singleQueryValue(values, "status"); ok {
		if !validWalletStatus(raw) {
			return invalidField("status", nil)
		}
		status := models.DepositWalletStatus(raw)
		query.Status = &status
	}
	records, err := h.store.ListDepositWallets(r.Context(), principal.ProjectID(), query)
	if err != nil {
		return err
	}
	records, nextCursor, err := paginate(records, page.Limit, h.cursors, scope, h.now(), func(record repositories.DepositWalletRecord) (time.Time, uuid.UUID) {
		return record.CreatedAt, record.ID
	})
	if err != nil {
		return err
	}
	responses := make([]walletResponse, 0, len(records))
	for _, record := range records {
		responses = append(responses, toWalletResponse(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, nextCursor))
}

func (h *Handler) GetWallet(w http.ResponseWriter, r *http.Request) error {
	return getByID(w, r, h.store.GetDepositWallet, toWalletResponse)
}

// ListBalances answers the project's custody on one network, unpaginated: the
// row count is bounded by the operator's allowlist.
func (h *Handler) ListBalances(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	values := r.URL.Query()
	if err := validateQuery(values, "network_id"); err != nil {
		return err
	}
	raw, ok := singleQueryValue(values, "network_id")
	if !ok {
		return invalidField("network_id", errors.New("is required"))
	}
	networkID, err := parseNonzeroUUID(raw)
	if err != nil {
		return invalidField("network_id", err)
	}
	records, err := h.store.GetProjectBalances(r.Context(), principal.ProjectID(), networkID)
	if err != nil {
		return err
	}
	balances := make([]projectBalanceResponse, 0, len(records))
	for _, record := range records {
		balances = append(balances, toProjectBalanceResponse(record))
	}
	return writeJSON(w, http.StatusOK, projectBalancesResponse{
		NetworkID: networkID,
		Balances:  balances,
	})
}

func (h *Handler) ListTransactions(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	values := r.URL.Query()
	if err := validateQuery(
		values,
		"wallet_id",
		"network_id",
		"asset_id",
		"status",
		"source",
		"confirmation_mode",
		"scanner_stale",
		"tx_hash",
		"created_from",
		"created_to",
	); err != nil {
		return err
	}
	scope := cursorRequestScope(principal.ProjectID(), listTransactionsOperation, values)
	page, err := parsePage(values, h.cursors, scope, h.now())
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
	if raw, ok := singleQueryValue(values, "network_id"); ok {
		networkID, err := parseNonzeroUUID(raw)
		if err != nil {
			return invalidField("network_id", err)
		}
		query.NetworkID = &networkID
	}
	if raw, ok := singleQueryValue(values, "asset_id"); ok {
		assetID, err := parseNonzeroUUID(raw)
		if err != nil {
			return invalidField("asset_id", err)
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
	if raw, ok := singleQueryValue(values, "confirmation_mode"); ok {
		mode := models.ConfirmationPolicyMode(raw)
		if !mode.Valid() {
			return invalidField("confirmation_mode", nil)
		}
		query.ConfirmationMode = &mode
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
	if raw, ok := singleQueryValue(values, "created_from"); ok {
		createdFrom, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return invalidField("created_from", err)
		}
		createdFrom = createdFrom.UTC()
		query.CreatedFrom = &createdFrom
	}
	if raw, ok := singleQueryValue(values, "created_to"); ok {
		createdTo, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return invalidField("created_to", err)
		}
		createdTo = createdTo.UTC()
		query.CreatedTo = &createdTo
	}
	if query.CreatedFrom != nil && query.CreatedTo != nil && !query.CreatedFrom.Before(*query.CreatedTo) {
		return invalidField("created_from", errors.New("must be before created_to"))
	}
	records, err := h.store.ListTransactions(r.Context(), principal.ProjectID(), query)
	if err != nil {
		return err
	}
	records, nextCursor, err := paginate(records, page.Limit, h.cursors, scope, h.now(), func(record repositories.ExternalTransactionRecord) (time.Time, uuid.UUID) {
		return record.CreatedAt, record.ID
	})
	if err != nil {
		return err
	}
	responses := make([]transactionResponse, 0, len(records))
	for _, record := range records {
		responses = append(responses, toTransactionResponse(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, nextCursor))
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
	key, err := idempotencyKey(r)
	if err != nil {
		return err
	}
	descriptor, err := h.store.GetWithdrawalDestinationDescriptor(r.Context(), principal.ProjectID(), request.AssetID)
	if err != nil {
		return err
	}
	validatedDestination, err := withdrawaldestination.Validate(withdrawaldestination.Config{
		ChainCode:       descriptor.ChainCode,
		Network:         descriptor.Network,
		AssetStandard:   descriptor.AssetStandard,
		DestinationType: models.WithdrawalDestinationType(request.Destination.Type),
		Address:         request.Destination.Address,
		Tag:             request.Destination.Tag,
		Memo:            request.Destination.Memo,
	})
	if err != nil {
		return invalidField("destination", err)
	}
	request.Destination.Address = validatedDestination.CanonicalAddress
	request.Destination.Tag = validatedDestination.Tag
	request.Destination.Memo = validatedDestination.Memo
	hash, err := canonicalRequestHash(request)
	if err != nil {
		return err
	}
	claim := newIdempotencyClaim(key, createWithdrawalOperation, hash)
	stored, err := h.store.CreateQueuedWithdrawal(r.Context(), principal.ProjectID(), claim, repositories.CreateWithdrawalParams{
		AssetID:            request.AssetID,
		Amount:             amount,
		DestinationAddress: request.Destination.Address,
		DestinationType:    request.Destination.Type,
		DestinationTag:     request.Destination.Tag,
		DestinationMemo:    request.Destination.Memo,
		FeePolicy:          request.FeePolicy,
		RequestedBy:        principal.KeyID(),
	})
	if err != nil {
		return err
	}
	return writeStoredCommand(w, stored)
}

func (h *Handler) GetWithdrawal(w http.ResponseWriter, r *http.Request) error {
	return getByID(w, r, h.store.GetWithdrawal, toWithdrawalResponse)
}

func normalizeAndValidateWalletRequest(request *createWalletRequest) error {
	if request.NetworkID == uuid.Nil {
		return invalidField("network_id", nil)
	}
	if err := validatePlainValue(request.ExternalID, 255); err != nil {
		return invalidField("external_id", err)
	}
	if request.AddressType != "" && !validAddressType(request.AddressType) {
		return invalidField("address_type", nil)
	}
	if len(request.AssetIDs) == 0 {
		return invalidField("asset_ids", errors.New("at least one asset is required"))
	}
	if len(request.AssetIDs) > 100 {
		return invalidField("asset_ids", errors.New("too many assets"))
	}
	for _, assetID := range request.AssetIDs {
		if assetID == uuid.Nil {
			return invalidField("asset_ids", nil)
		}
	}
	sort.Slice(request.AssetIDs, func(i, j int) bool {
		return strings.Compare(request.AssetIDs[i].String(), request.AssetIDs[j].String()) < 0
	})
	unique := request.AssetIDs[:0]
	for _, assetID := range request.AssetIDs {
		if len(unique) == 0 || unique[len(unique)-1] != assetID {
			unique = append(unique, assetID)
		}
	}
	request.AssetIDs = unique
	return nil
}

func normalizeAndValidateWithdrawalRequest(request *createWithdrawalRequest) (ledger.ExactAmount, error) {
	if request.AssetID == uuid.Nil {
		return ledger.ExactAmount{}, invalidField("asset_id", nil)
	}
	if request.Source != "treasury" {
		return ledger.ExactAmount{}, invalidField("source", nil)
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
	if request.Destination.Type == "" {
		request.Destination.Type = "address"
	}
	switch request.Destination.Type {
	// No `token_account`: destinations are owner addresses, and outbound derives
	// the associated token account itself, so a token account given here would
	// be taken as an owner seed and the transfer would leave for an account
	// nobody named. Refused here, in withdrawaldestination, and by the database.
	case "address", "wallet_owner":
	default:
		return ledger.ExactAmount{}, invalidField("destination.type", nil)
	}
	if request.Destination.Tag != nil && (*request.Destination.Tag < 0 || *request.Destination.Tag > 4_294_967_295) {
		return ledger.ExactAmount{}, invalidField("destination.tag", nil)
	}
	if request.Destination.Memo != nil {
		if *request.Destination.Memo == "" || len(*request.Destination.Memo) > 1024 || !utf8.ValidString(*request.Destination.Memo) {
			return ledger.ExactAmount{}, invalidField("destination.memo", nil)
		}
		if strings.TrimSpace(*request.Destination.Memo) != *request.Destination.Memo {
			return ledger.ExactAmount{}, invalidField("destination.memo", nil)
		}
	}
	switch request.FeePolicy {
	case "slow", "normal", "fast":
	default:
		return ledger.ExactAmount{}, invalidField("fee_policy", nil)
	}
	return amount, nil
}

func paginate[T any](
	records []T,
	limit int,
	codec cursorCodec,
	scope [sha256.Size]byte,
	now time.Time,
	position func(T) (time.Time, uuid.UUID),
) ([]T, *string, error) {
	if len(records) <= limit {
		if records == nil {
			records = make([]T, 0)
		}
		return records, nil, nil
	}
	records = records[:limit]
	createdAt, id := position(records[len(records)-1])
	cursor, err := nextPageCursor(codec, createdAt, id, scope, now)
	if err != nil {
		return nil, nil, err
	}
	return records, cursor, nil
}

func newPageEnvelope[T any](data []T, nextCursor *string) pageEnvelope[T] {
	return pageEnvelope[T]{
		Data: data,
		Page: cursorPageResponse{
			NextCursor: nextCursor,
			HasMore:    nextCursor != nil,
		},
	}
}

// getByID answers one GET /{id}: the principal, the path id, the store read
// scoped to the principal's project, and 404 on a nil record.
func getByID[R, P any](
	w http.ResponseWriter,
	r *http.Request,
	load func(ctx context.Context, projectID, id uuid.UUID) (*R, error),
	respond func(R) P,
) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	record, err := load(r.Context(), principal.ProjectID(), id)
	if err != nil {
		return err
	}
	if record == nil {
		return repositories.ErrExternalAPINotFound
	}
	return writeJSON(w, http.StatusOK, respond(*record))
}

// listPage answers one unfiltered, cursor-paginated GET: only cursor and limit
// are accepted, the store reads one row past the limit so has_more is exact,
// and the envelope carries the next cursor signed for this operation's scope.
func listPage[R, P any](
	h *Handler,
	w http.ResponseWriter,
	r *http.Request,
	operation string,
	load func(ctx context.Context, projectID uuid.UUID, cursor *repositories.PageCursor, limit int) ([]R, error),
	position func(R) (time.Time, uuid.UUID),
	respond func(R) P,
) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	values := r.URL.Query()
	if err := validateQuery(values); err != nil {
		return err
	}
	scope := cursorRequestScope(principal.ProjectID(), operation, values)
	page, err := parsePage(values, h.cursors, scope, h.now())
	if err != nil {
		return err
	}
	records, err := load(r.Context(), principal.ProjectID(), page.Cursor, page.Limit+1)
	if err != nil {
		return err
	}
	records, nextCursor, err := paginate(records, page.Limit, h.cursors, scope, h.now(), position)
	if err != nil {
		return err
	}
	responses := make([]P, 0, len(records))
	for _, record := range records {
		responses = append(responses, respond(record))
	}
	return writeJSON(w, http.StatusOK, newPageEnvelope(responses, nextCursor))
}

func pathID(r *http.Request) (uuid.UUID, error) {
	id, err := parseNonzeroUUID(r.PathValue("id"))
	if err != nil {
		return uuid.Nil, invalidField("id", err)
	}
	return id, nil
}

func parseNonzeroUUID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, errors.New("must be a non-zero UUID")
	}
	return id, nil
}

func invalidField(field string, cause error) error {
	return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid request field: "+field, cause)
}

func validatePlainValue(value string, maxLength int) error {
	if value == "" || value != strings.TrimSpace(value) || len(value) > maxLength {
		return errors.New("value is missing, padded, or too long")
	}
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			return errors.New("value contains a control character")
		}
	}
	return nil
}

func validAssetState(value string) bool {
	switch value {
	case "pending_validation", "pending_backfill", "active", "quarantined", "rejected":
		return true
	default:
		return false
	}
}

func validWalletStatus(value string) bool {
	switch value {
	case "queued", "allocating", "active", "failed":
		return true
	default:
		return false
	}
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

func validAddressType(value string) bool {
	switch value {
	case "p2pkh", "p2sh", "bech32", "p2tr", "evm_hex", "tron_base58check", "solana_base58", "xrpl_classic":
		return true
	default:
		return false
	}
}
