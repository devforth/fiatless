package repositories

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"fiatless/internal/dbclock"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/outbound"
	"fiatless/internal/quarantine"
	"fiatless/internal/sqlfrag"
	"fiatless/internal/withdrawaldestination"
	"fiatless/pkg/blockchains/bitcoin/txsize"
	"fiatless/pkg/chainhash"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrExternalAPINotFound   = errors.New("external API resource not found")
	ErrExternalAPIConflict   = errors.New("external API resource conflict")
	ErrExternalAPIInvalid    = errors.New("invalid external API request")
	ErrIdempotencyConflict   = errors.New("idempotency key was used for a different request")
	ErrIdempotencyInProgress = errors.New("idempotency request is still processing")
	ErrAssetUnavailable      = errors.New("asset capability is unavailable")
	ErrAmountPrecision       = errors.New("amount precision is unsupported by asset")
	// A Bitcoin payout below its destination script's dust limit: no node relays such an output.
	ErrAmountBelowDust = errors.New("amount is below the destination's dust limit")
	// An active asset whose withdraw capability is off, by its row or its network's payout lane.
	ErrWithdrawalsOff = fmt.Errorf("%w: withdrawals of this asset are off", ErrAssetUnavailable)
	// A payout already holds this external_id with another asset, amount, destination or fee policy.
	ErrWithdrawalExternalIDConflict = fmt.Errorf("%w: external_id was already used for another payout",
		ErrExternalAPIConflict)
)

// A request field naming something the call cannot use: the public API answers Message with the field named.
type FieldError struct {
	Field, Message string
	// ErrExternalAPINotFound, ErrExternalAPIInvalid or ErrAssetUnavailable: what the answer's status is.
	Err error
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Message + ": " + e.Err.Error() }
func (e *FieldError) Unwrap() error { return e.Err }

// A list's id filter: its request field, the table its id names a row of, and what that row is called.
type idFilter struct {
	field, table, names string
	id                  *uuid.UUID
}

// A filter naming nothing on the install is refused, never read as an empty page.
func refuseUnknownFilters(ctx context.Context, db *gorm.DB, filters ...idFilter) error {
	for _, filter := range filters {
		if filter.id == nil {
			continue
		}
		var known int64
		if err := db.WithContext(ctx).Table(filter.table).Where("id = ?", *filter.id).Count(&known).Error; err != nil {
			return fmt.Errorf("validate the %s filter: %w", filter.field, err)
		}
		if known == 0 {
			return &FieldError{Field: filter.field, Message: filter.field + " names no " + filter.names + " on this install",
				Err: ErrExternalAPIInvalid}
		}
	}
	return nil
}

const maxExternalAPIPageSize = 1000

// Stamped and reaped with the database clock (clock_timestamp()), never the app clock.
const idempotencyTTL = 24 * time.Hour

type SQLExternalAPIStore struct {
	db                        *gorm.DB
	enabledNetworkIDs         []uuid.UUID
	depositWalletAddressTypes map[uuid.UUID]string
	runtimeAssetCapabilities  map[runtimeAssetCapabilityKey]RuntimeAssetCapability
	// The networks of a capability that ClaimsAtNewestRevision, as a text[] literal.
	newestRevisionClaims string
}

// Process-local: persisted chain_asset_states cannot advertise a workflow this process did not compose.
type RuntimeAssetCapability struct {
	NetworkID uuid.UUID
	Standard  models.AssetStandard
	// The revision pinned at startup; stands only while LiveRevision is unset or reports none.
	AllowlistRevision int64
	// The revision the network's scanner decodes with now; listing and every command read it.
	LiveRevision      func() int64
	DepositEnabled    bool
	WithdrawalEnabled bool
	SweepEnabled      bool
	// Asked at each listing: the lane's policies and its network's auto sweep change while it runs.
	SweepAssetKeys func() []string
	// The network's payout claim waits for its scanner at the newest activated allowlist revision (EVM's); the shared
	// claim waits only for the payout's own.
	ClaimsAtNewestRevision bool
}

func (c RuntimeAssetCapability) currentRevision() int64 {
	if c.LiveRevision != nil {
		if live := c.LiveRevision(); live > 0 {
			return live
		}
	}
	return c.AllowlistRevision
}

// An empty set means no asset, never all of them.
func (c RuntimeAssetCapability) sweepsAsset(assetKey string) bool {
	return c.SweepAssetKeys != nil && slices.Contains(c.SweepAssetKeys(), assetKey)
}

type runtimeAssetCapabilityKey struct {
	networkID uuid.UUID
	standard  models.AssetStandard
}

func NewExternalAPIStore(blockchains *SQLBlockchainRepository, enabledNetworkIDs []uuid.UUID, depositWalletAddressTypes map[uuid.UUID]string, runtimeAssetCapabilities []RuntimeAssetCapability) (*SQLExternalAPIStore, error) {
	if blockchains == nil || blockchains.db == nil {
		return nil, errors.New("external API store requires SQL blockchain repository")
	}
	return NewSQLExternalAPIStore(blockchains.db, enabledNetworkIDs, depositWalletAddressTypes, runtimeAssetCapabilities)
}

func NewSQLExternalAPIStore(db *gorm.DB, enabledNetworkIDs []uuid.UUID, depositWalletAddressTypes map[uuid.UUID]string, runtimeAssetCapabilities []RuntimeAssetCapability) (*SQLExternalAPIStore, error) {
	if db == nil {
		return nil, errors.New("external API store requires database")
	}
	enabled, err := uniqueUUIDs(enabledNetworkIDs)
	if err != nil {
		return nil, fmt.Errorf("enabled network set: %w", err)
	}
	enabledSet := make(map[uuid.UUID]struct{}, len(enabled))
	for _, networkID := range enabled {
		enabledSet[networkID] = struct{}{}
	}
	capabilities := make(map[uuid.UUID]string, len(depositWalletAddressTypes))
	for networkID, addressType := range depositWalletAddressTypes {
		addressType = strings.TrimSpace(addressType)
		if networkID == uuid.Nil || addressType == "" {
			return nil, errors.New("deposit wallet address capability is invalid")
		}
		if _, ok := enabledSet[networkID]; !ok {
			return nil, fmt.Errorf("deposit wallet capability references disabled network %s", networkID)
		}
		capabilities[networkID] = addressType
	}
	assetCapabilities := make(map[runtimeAssetCapabilityKey]RuntimeAssetCapability, len(runtimeAssetCapabilities))
	var newestRevisionClaims []string
	for _, capability := range runtimeAssetCapabilities {
		if capability.ClaimsAtNewestRevision && !slices.Contains(newestRevisionClaims, capability.NetworkID.String()) {
			newestRevisionClaims = append(newestRevisionClaims, capability.NetworkID.String())
		}
		if capability.NetworkID == uuid.Nil || !capability.Standard.Valid() {
			return nil, errors.New("runtime asset capability is invalid")
		}
		if _, ok := enabledSet[capability.NetworkID]; !ok {
			return nil, fmt.Errorf("runtime asset capability references disabled network %s", capability.NetworkID)
		}
		// A zero revision matches no asset and would silently close the network.
		if capability.currentRevision() <= 0 {
			return nil, fmt.Errorf(
				"runtime asset capability for network %s standard %s names no pinned "+
					"allowlist revision", capability.NetworkID, capability.Standard)
		}
		key := runtimeAssetCapabilityKey{networkID: capability.NetworkID, standard: capability.Standard}
		if _, duplicate := assetCapabilities[key]; duplicate {
			return nil, fmt.Errorf("duplicate runtime asset capability for network %s standard %s", capability.NetworkID, capability.Standard)
		}
		assetCapabilities[key] = capability
	}
	return &SQLExternalAPIStore{
		db: db, enabledNetworkIDs: enabled, depositWalletAddressTypes: capabilities,
		runtimeAssetCapabilities: assetCapabilities, newestRevisionClaims: sqlfrag.TextArray(newestRevisionClaims),
	}, nil
}

type PageCursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

type NetworkListQuery struct {
	Cursor *PageCursor
	Limit  int
}

type AssetListQuery struct {
	NetworkID *uuid.UUID
	// A coin code, compared without regard to case.
	Code   string
	State  *models.ChainAssetLifecycleState
	Cursor *PageCursor
	Limit  int
}

type DepositWalletListQuery struct {
	NetworkID  *uuid.UUID
	ExternalID string
	Status     *models.DepositWalletStatus
	Cursor     *PageCursor
	Limit      int
}

type TransactionListQuery struct {
	WalletID     *uuid.UUID
	NetworkID    *uuid.UUID
	AssetID      *uuid.UUID
	State        *models.ChainTransactionState
	Source       string
	ScannerStale *bool
	TxHash       string
	CreatedFrom  *time.Time
	CreatedTo    *time.Time
	Cursor       *PageCursor
	Limit        int
}

type ExternalNetworkRecord struct {
	ID   uuid.UUID
	Code string
	// evm, tron, bitcoin, solana or xrpl.
	Family string `gorm:"-"`
	// The chain's name, with a test network's own name after it.
	Name         string
	NativeSymbol string
	Testnet      bool
	ExplorerURL  *string
	// The policy head's count; only count policies are written.
	RequiredConfirmations int64
	CreatedAt             time.Time
}

type ExternalAssetRecord struct {
	ID uuid.UUID
	// The coin's code; the network's code beside it.
	Code              string
	Network           string
	NetworkID         uuid.UUID
	AssetKey          string
	Standard          models.AssetStandard
	Decimals          *int
	Identity          json.RawMessage
	Name              string
	Symbol            string
	LogoURL           *string
	State             models.ChainAssetLifecycleState
	DepositEnabled    bool
	WithdrawEnabled   bool
	SweepEnabled      bool
	AllowlistRevision int64
	CreatedAt         time.Time
}

type DepositWalletRecord struct {
	ID                          uuid.UUID
	NetworkID                   uuid.UUID
	WalletID                    *uuid.UUID
	ExternalID                  string
	RequestedAddressType        string
	Address                     *string
	ActualAddressType           *string
	RoutingTag                  *string
	Status                      models.DepositWalletStatus
	HistorySyncStatus           models.DepositHistorySyncStatus
	HistorySyncFailureCode      *string `json:"-"`
	HistorySyncFailureMessage   *string `json:"-"`
	HistorySyncFailureRetryable *bool   `json:"-"`
	HistorySyncCompletedAt      *time.Time
	AssetIDs                    []uuid.UUID      `gorm:"-"`
	FailureCode                 *string          `json:"-"`
	FailureMessage              *string          `json:"-"`
	FailureRetryable            *bool            `json:"-"`
	Failure                     *ExternalFailure `gorm:"-"`
	HistorySyncFailure          *ExternalFailure `gorm:"-"`
	CreatedAt                   time.Time
	UpdatedAt                   time.Time
}

// Project-scoped on purpose: no hold names a deposit wallet, so a per-wallet split would be wrong.
type ExternalProjectBalanceRecord struct {
	NetworkID    uuid.UUID
	ChainAssetID uuid.UUID
	Confirmed    ledger.ExactAmount
	Held         ledger.ExactAmount
	Available    ledger.ExactAmount
	Spendable    bool
}

type ExternalFailure struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// Net across the project's custody: positive credits, negative debits; an internal sweep nets to zero.
type ExternalTransactionAmountRecord struct {
	ChainTransactionID uuid.UUID          `gorm:"column:chain_transaction_id"`
	ChainAssetID       uuid.UUID          `gorm:"column:chain_asset_id"`
	Amount             ledger.ExactAmount `gorm:"column:amount"`
}

// A customer address's part of Amounts: its own signed change per asset.
type ExternalTransactionWalletRecord struct {
	WalletID   uuid.UUID
	ExternalID string
	Amounts    []ExternalTransactionAmountRecord
}

type ExternalTransactionRecord struct {
	ID                         uuid.UUID
	NetworkID                  uuid.UUID
	TxHash                     string
	Amounts                    []ExternalTransactionAmountRecord `gorm:"-"`
	Wallets                    []ExternalTransactionWalletRecord `gorm:"-"`
	Sources                    []models.ProjectTransactionSource `gorm:"-"`
	SourcesCSV                 string                            `gorm:"column:sources_csv" json:"-"`
	InclusionPosition          *int64
	InclusionBlockHash         *string
	State                      models.ChainTransactionState
	ConfirmationMode           models.ConfirmationPolicyMode
	EffectivePolicyID          uuid.UUID
	EffectivePolicyVersion     int64
	RequiredConfirmationCount  *int64
	TargetPhase                *models.ConfirmationPhase
	CurrentConfirmationCount   *int64
	RemainingConfirmationCount *int64
	ProgressPercent            *int16
	RequiredPosition           *int64
	ProcessedPosition          *int64
	CurrentPhase               *models.ConfirmationPhase
	ConfirmationCalculatedAt   time.Time
	ScannerStale               bool
	ScannerLag                 *int64
	Fee                        *ledger.ExactAmount
	RawFee                     *string
	SenderAddress              *string
	RecipientAddress           *string
	ConfirmedAt                *time.Time
	RevertedAt                 *time.Time
	CreatedAt                  time.Time
	UpdatedAt                  time.Time
}

type WithdrawalRecord struct {
	ID                 uuid.UUID
	NetworkID          uuid.UUID
	AssetID            uuid.UUID
	Amount             ledger.ExactAmount
	RawAmount          string
	Source             string
	DestinationAddress string
	DestinationType    string
	DestinationTag     *int64
	DestinationMemo    *string
	FeePolicy          string
	RequestedBy        string
	ExternalID         *string
	Status             models.WithdrawalStatus
	EffectiveStatus    string
	LastSettledStatus  models.WithdrawalStatus
	ChainTransactionID *uuid.UUID
	TxHash             *string
	FailureCode        *string          `json:"-"`
	FailureMessage     *string          `json:"-"`
	FailureRetryable   *bool            `json:"-"`
	Failure            *ExternalFailure `gorm:"-"`
	WaitingReason      *models.WithdrawalWaitingReason
	CompletedAt        *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
	Transaction        *ExternalTransactionRecord `gorm:"-"`
}

// Capability is rechecked in CreateQueuedWithdrawal, so a replay canonicalizes after a network is disabled.
type WithdrawalDestinationDescriptor struct {
	ChainCode     string
	Network       models.BlockchainNetwork
	AssetStandard models.AssetStandard
}

type IdempotencyClaim struct {
	Key         string
	Operation   string
	RequestHash [32]byte
	// Unread: expiry is stamped by the database clock (see idempotencyTTL).
	ExpiresAt time.Time
}

type StoredCommandResponse struct {
	ResourceID uuid.UUID
	StatusCode int
	Headers    map[string]string
	Body       json.RawMessage
	Replayed   bool
}

type CreateDepositWalletParams struct {
	NetworkID   uuid.UUID
	ExternalID  string
	AddressType string
	AssetIDs    []uuid.UUID
	RequestedBy string
}

type CreateWithdrawalParams struct {
	AssetID            uuid.UUID
	Amount             ledger.ExactAmount
	DestinationAddress string
	DestinationType    string
	DestinationTag     *int64
	DestinationMemo    *string
	FeePolicy          string
	RequestedBy        string
	// The merchant's reference, unique for good; nil for none.
	ExternalID *string
}

func (s *SQLExternalAPIStore) ListNetworks(ctx context.Context, query NetworkListQuery) ([]ExternalNetworkRecord, error) {
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}

	// A network the operator added keeps network 'EVM' and names its environment in meta, which is the process mode.
	dbQuery := s.db.WithContext(ctx).Table("blockchains AS blockchain").
		Select(`
			blockchain.id,
			chain.code,
			CASE WHEN blockchain.network IS NULL OR blockchain.network IN ('MAINNET', 'EVM') THEN blockchain.name
			     ELSE blockchain.name || ' ' || initcap(blockchain.network) END AS name,
			COALESCE(native.symbol, blockchain.symbol) AS native_symbol,
			CASE WHEN blockchain.network = 'EVM' THEN blockchain.meta->>'environment' IS DISTINCT FROM 'mainnet'
			     ELSE blockchain.network IS DISTINCT FROM 'MAINNET' END AS testnet,
			NULLIF(blockchain.explorer_url, '') AS explorer_url,
			policy.required_confirmation_count AS required_confirmations,
			blockchain.created_at
		`).
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Joins("LEFT JOIN coins AS native ON native.id = chain.native_coin_id").
		// A network is listed with its count: provisioning writes the head before the network runs.
		Joins("JOIN confirmation_policy_heads AS head ON head.blockchain_id = blockchain.id").
		Joins(`JOIN confirmation_policies AS policy
			ON policy.id = head.policy_id
			AND policy.version = head.policy_version
			AND policy.blockchain_id = blockchain.id
			AND policy.required_confirmation_count IS NOT NULL`).
		Where("chain.is_active = ? AND blockchain.id IN ?", true, s.enabledNetworkIDs)
	if query.Cursor != nil {
		dbQuery = dbQuery.Where(
			"(blockchain.created_at, blockchain.id) < (?, ?)",
			query.Cursor.CreatedAt, query.Cursor.ID,
		)
	}

	var records []ExternalNetworkRecord
	if err := dbQuery.Order("blockchain.created_at DESC, blockchain.id DESC").Limit(query.Limit).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("list external networks: %w", err)
	}
	for i := range records {
		records[i].Family = chainFamily(records[i].Code)
	}
	return records, nil
}

// A request's network: an id as sent, or a network code among the networks this install runs, in any case.
func (s *SQLExternalAPIStore) ResolveNetwork(ctx context.Context, field, reference string) (uuid.UUID, error) {
	if id, err := uuid.Parse(reference); err == nil {
		return knownID(field, "network", id)
	}
	var ids []uuid.UUID
	if err := s.db.WithContext(ctx).Table("blockchains AS blockchain").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Where("lower(chain.code) = lower(?) AND chain.is_active AND blockchain.id IN ?", reference, s.enabledNetworkIDs).
		Order("blockchain.id").Limit(maxNamedCandidates).Pluck("blockchain.id", &ids).Error; err != nil {
		return uuid.Nil, fmt.Errorf("resolve the %s code: %w", field, err)
	}
	return oneMatch(field, "network", ids)
}

// A request's asset: an id as sent, or a coin code, in any case, among the assets of the networks this install runs,
// within networkID when the request names a network.
func (s *SQLExternalAPIStore) ResolveAsset(
	ctx context.Context, field, reference string, networkID *uuid.UUID,
) (uuid.UUID, error) {
	if id, err := uuid.Parse(reference); err == nil {
		return knownID(field, "asset", id)
	}
	query := s.db.WithContext(ctx).Table("chain_assets AS asset").
		Joins("JOIN coins AS coin ON coin.id = asset.coin_id").
		Joins("JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Where("lower(coin.code) = lower(?) AND chain.is_active AND asset.blockchain_id IN ?", reference, s.enabledNetworkIDs)
	if networkID != nil {
		query = query.Where("asset.blockchain_id = ?", *networkID)
	}
	var ids []uuid.UUID
	if err := query.Order("asset.id").Limit(maxNamedCandidates).Pluck("asset.id", &ids).Error; err != nil {
		return uuid.Nil, fmt.Errorf("resolve the %s code: %w", field, err)
	}
	return oneMatch(field, "asset", ids)
}

// The candidates a refusal of an ambiguous code names.
const maxNamedCandidates = 5

// An id is the caller's own; the list or the command that reads it refuses one naming nothing.
func knownID(field, names string, id uuid.UUID) (uuid.UUID, error) {
	if id == uuid.Nil {
		return uuid.Nil, &FieldError{Field: field, Message: field + " names no " + names + " on this install",
			Err: ErrExternalAPIInvalid}
	}
	return id, nil
}

// A code names exactly one thing or is refused: never the first of several, never an empty page.
func oneMatch(field, names string, ids []uuid.UUID) (uuid.UUID, error) {
	switch len(ids) {
	case 1:
		return ids[0], nil
	case 0:
		return uuid.Nil, &FieldError{Field: field, Message: field + " names no " + names + " this install runs",
			Err: ErrExternalAPIInvalid}
	default:
		named := make([]string, 0, len(ids))
		for _, id := range ids {
			named = append(named, id.String())
		}
		return uuid.Nil, &FieldError{Field: field, Err: ErrExternalAPIInvalid, Message: field + " names more than one " +
			names + " (" + strings.Join(named, ", ") + "); send the id of the one you mean"}
	}
}

func (s *SQLExternalAPIStore) ListAssets(ctx context.Context, query AssetListQuery) ([]ExternalAssetRecord, error) {
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	if query.State != nil && !query.State.Valid() {
		return nil, fmt.Errorf("%w: invalid asset state", ErrExternalAPIInvalid)
	}
	if err := refuseUnknownFilters(ctx, s.db, idFilter{"network", "blockchains", "network", query.NetworkID}); err != nil {
		return nil, err
	}
	if query.Code != "" {
		var known int64
		if err := s.db.WithContext(ctx).Table("coins").Where("lower(code) = lower(?)", query.Code).
			Count(&known).Error; err != nil {
			return nil, fmt.Errorf("validate the code filter: %w", err)
		}
		if known == 0 {
			return nil, &FieldError{Field: "code", Message: "code names no coin on this install", Err: ErrExternalAPIInvalid}
		}
	}

	dbQuery := s.db.WithContext(ctx).Table("chain_assets AS asset").
		Select(`
			asset.id,
			coin.code,
			chain.code AS network,
			asset.blockchain_id AS network_id,
			asset.asset_key,
			asset.standard,
			asset.decimals,
			asset.identity,
			coin.name,
			coin.symbol,
			NULLIF(coin.logo_url, '') AS logo_url,
			state.state,
			state.deposit_enabled,
			state.withdraw_enabled,
			state.sweep_enabled,
			state.allowlist_revision,
			asset.created_at
		`).
		Joins("JOIN coins AS coin ON coin.id = asset.coin_id").
		Joins("JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Joins(`JOIN chain_asset_states AS state
			ON state.chain_asset_id = asset.id
			AND state.blockchain_id = asset.blockchain_id`).
		Where("chain.is_active AND asset.blockchain_id IN ?", s.enabledNetworkIDs)
	if query.NetworkID != nil {
		dbQuery = dbQuery.Where("asset.blockchain_id = ?", *query.NetworkID)
	}
	if query.Code != "" {
		dbQuery = dbQuery.Where("lower(coin.code) = lower(?)", query.Code)
	}
	if query.State != nil {
		dbQuery = dbQuery.Where("state.state = ?", *query.State)
	}
	if query.Cursor != nil {
		dbQuery = dbQuery.Where(
			"(asset.created_at, asset.id) < (?, ?)",
			query.Cursor.CreatedAt, query.Cursor.ID,
		)
	}

	var records []ExternalAssetRecord
	if err := dbQuery.Order("asset.created_at DESC, asset.id DESC").Limit(query.Limit).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("list external assets: %w", err)
	}
	for i := range records {
		capability := s.runtimeAssetCapabilities[runtimeAssetCapabilityKey{
			networkID: records[i].NetworkID,
			standard:  records[i].Standard,
		}]
		// Never advertise an asset past the decoders' revision; a missing capability fails closed.
		if records[i].AllowlistRevision != capability.currentRevision() {
			records[i].DepositEnabled = false
			records[i].WithdrawEnabled = false
			records[i].SweepEnabled = false
			continue
		}
		records[i].DepositEnabled = records[i].DepositEnabled && capability.DepositEnabled
		records[i].WithdrawEnabled = records[i].WithdrawEnabled && capability.WithdrawalEnabled
		records[i].SweepEnabled = records[i].SweepEnabled && capability.SweepEnabled &&
			capability.sweepsAsset(records[i].AssetKey)
	}
	return records, nil
}

func (s *SQLExternalAPIStore) ListDepositWallets(ctx context.Context, query DepositWalletListQuery) ([]DepositWalletRecord, error) {
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	if query.Status != nil && !query.Status.Valid() {
		return nil, fmt.Errorf("%w: invalid deposit wallet status", ErrExternalAPIInvalid)
	}
	if err := refuseUnknownFilters(ctx, s.db, idFilter{"network", "blockchains", "network", query.NetworkID}); err != nil {
		return nil, err
	}

	dbQuery := s.db.WithContext(ctx).Table("deposit_wallets AS wallet").
		Select(`
			wallet.id,
			wallet.blockchain_id AS network_id,
			wallet.wallet_id,
			wallet.external_id,
			wallet.requested_address_type,
			wallet.address,
			wallet.actual_address_type,
			wallet.routing_tag::text AS routing_tag,
			wallet.status,
			wallet.history_sync_status,
			wallet.history_sync_failure_code,
			wallet.history_sync_failure_message,
			wallet.history_sync_failure_retryable,
			wallet.history_sync_completed_at,
			wallet.failure_code,
			wallet.failure_message,
			wallet.failure_retryable,
			wallet.created_at,
			wallet.updated_at
		`)
	if query.NetworkID != nil {
		dbQuery = dbQuery.Where("wallet.blockchain_id = ?", *query.NetworkID)
	}
	if query.ExternalID != "" {
		dbQuery = dbQuery.Where("wallet.external_id = ?", query.ExternalID)
	}
	if query.Status != nil {
		dbQuery = dbQuery.Where("wallet.status = ?", *query.Status)
	}
	if query.Cursor != nil {
		dbQuery = dbQuery.Where(
			"(wallet.created_at, wallet.id) < (?, ?)",
			query.Cursor.CreatedAt, query.Cursor.ID,
		)
	}

	var records []DepositWalletRecord
	if err := dbQuery.Order("wallet.created_at DESC, wallet.id DESC").Limit(query.Limit).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("list deposit wallets: %w", err)
	}
	hydrateDepositFailures(records)
	if err := s.loadDepositAssetIDs(ctx, records); err != nil {
		return nil, err
	}
	return records, nil
}

func (s *SQLExternalAPIStore) GetDepositWallet(ctx context.Context, id uuid.UUID) (*DepositWalletRecord, error) {
	records, err := s.listDepositWalletsUnpaginated(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("%w: deposit wallet", ErrExternalAPINotFound)
	}
	return &records[0], nil
}

// Lists every asset the project ever requested, so a merchant sees a zero rather than a missing row.
func (s *SQLExternalAPIStore) GetProjectBalances(
	ctx context.Context,
	networkID uuid.UUID,
) ([]ExternalProjectBalanceRecord, error) {
	return ProjectBalances(ctx, s.db, networkID)
}

// The merchant's balances; the treasury page reads the same figures.
func ProjectBalances(ctx context.Context, db *gorm.DB, networkID uuid.UUID) ([]ExternalProjectBalanceRecord, error) {
	if networkID == uuid.Nil {
		return nil, fmt.Errorf("%w: network is required", ErrExternalAPIInvalid)
	}
	var known bool
	if err := db.WithContext(ctx).Raw(
		"SELECT EXISTS (SELECT 1 FROM blockchains WHERE id = ?)", networkID,
	).Scan(&known).Error; err != nil {
		return nil, fmt.Errorf("get balance network identity: %w", err)
	}
	if !known {
		return nil, &FieldError{Field: "network", Message: "network names no network on this install", Err: ErrExternalAPIInvalid}
	}

	var records []ExternalProjectBalanceRecord
	if err := db.WithContext(ctx).Raw(`
		WITH canonical_network_health AS (
			-- The payout reservation guard's own scanner rule, for every family.
			SELECT network.id AS blockchain_id, public.canonical_checkpoint_admits_spend(network.id,
			           `+sqlfrag.LatestActivatedAllowlistRevision("network.id", "CURRENT_TIMESTAMP")+`) AS healthy
			  FROM (SELECT ?::uuid AS id) AS network
		),
		balance_assets AS (
			SELECT requested.chain_asset_id
			  FROM deposit_wallet_requested_assets requested
			  JOIN deposit_wallets wallet
			    ON wallet.id = requested.deposit_wallet_id
			 WHERE requested.blockchain_id = ?
			UNION
			SELECT account.chain_asset_id
			  FROM project_asset_accounts account
			 WHERE account.blockchain_id = ?
		),
		posting_totals AS (
			SELECT balance.project_asset_account_id, balance.posted AS confirmed
			  FROM project_asset_account_balances balance
			  JOIN project_asset_accounts posted_account ON posted_account.id = balance.project_asset_account_id
			 WHERE posted_account.blockchain_id = ?
		),
		active_hold_totals AS (
			SELECT hold.project_asset_account_id,
			       SUM(hold.amount) AS held
			  FROM active_project_asset_holds hold
			 WHERE hold.blockchain_id = ?
			 GROUP BY hold.project_asset_account_id
		),
		unresolved_reorg_fences AS (
			SELECT DISTINCT fence.project_asset_account_id
			  FROM outbound_canonical_reorg_account_fences fence
			  JOIN outbound_canonical_reorg_cases reorg_case
			    ON reorg_case.id = fence.case_id
			 WHERE fence.blockchain_id = ?
			   AND reorg_case.status <> 'resolved'
		),
		-- XRP and SOL the treasury must keep and can never pay out; NULL is an XRPL reserve not yet observed.
		treasury_floor AS (
			SELECT runtime.blockchain_id,
			       CASE runtime.namespace
			         WHEN 'solana' THEN 0.00089088
			         WHEN 'xrpl' THEN (
			             SELECT (reserve.reserve_base_drops +
			                     reserve.owner_count * reserve.reserve_increment_drops +
			                     -- Each deposit account the ledger credited keeps the base reserve, which no sweep
			                     -- moves; it owns no objects, so nothing more.
			                     reserve.reserve_base_drops * (
			                         SELECT count(*)
			                           FROM deposit_wallets AS deposit
			                          WHERE deposit.blockchain_id = runtime.blockchain_id
			                            AND EXISTS (
			                                SELECT 1
			                                  FROM chain_effects AS credit
			                                  JOIN chain_assets AS xrp
			                                    ON xrp.id = credit.chain_asset_id AND xrp.standard = 'native'
			                                  JOIN chain_events AS event
			                                    ON event.id = credit.event_id AND event.blockchain_id = credit.blockchain_id
			                                  JOIN chain_transactions AS chain_tx
			                                    ON chain_tx.id = event.chain_transaction_id
			                                   AND chain_tx.blockchain_id = event.blockchain_id
			                                 WHERE credit.wallet_id = deposit.wallet_id
			                                   AND credit.blockchain_id = deposit.blockchain_id
			                                   AND credit.kind = 'balance_delta' AND credit.amount > 0
			                                   AND event.status = 'canonical'
			                                   AND event.finality IN ('confirmed', 'finalized')
			                                   AND chain_tx.state = 'confirmed'))) * 0.000001
			               FROM chain_signer_bindings AS treasury
			               JOIN xrpl_account_reserves AS reserve
			                 ON reserve.blockchain_id = treasury.blockchain_id
			                AND reserve.account_address = treasury.main_address
			              WHERE treasury.blockchain_id = runtime.blockchain_id)
			       END AS amount
			  FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = ?
			   AND runtime.namespace IN ('xrpl', 'solana')
		)
		SELECT ?::uuid AS network_id,
		       balance_assets.chain_asset_id,
		       COALESCE(posting_totals.confirmed, 0) AS confirmed,
		       COALESCE(active_hold_totals.held, 0) AS held,
		       CASE
			           WHEN canonical_network_health.healthy IS NOT TRUE OR
			                account.status IS DISTINCT FROM 'active' OR
			                (payable.headroom < 0) IS NOT FALSE OR
		                unresolved_reorg_fences.project_asset_account_id IS NOT NULL OR
		                claim.refused
		           THEN 0
		           ELSE payable.headroom
		       END AS available,
		       NOT (
			           canonical_network_health.healthy IS NOT TRUE OR
			           account.status IS DISTINCT FROM 'active' OR
			           (payable.headroom < 0) IS NOT FALSE OR
		           unresolved_reorg_fences.project_asset_account_id IS NOT NULL OR
		           claim.refused
		       ) AS spendable
		  FROM balance_assets
		 CROSS JOIN canonical_network_health
		  LEFT JOIN project_asset_accounts account
		    ON account.blockchain_id = ?
		   AND account.chain_asset_id = balance_assets.chain_asset_id
		  LEFT JOIN posting_totals
		    ON posting_totals.project_asset_account_id = account.id
		  LEFT JOIN active_hold_totals
		    ON active_hold_totals.project_asset_account_id = account.id
		  LEFT JOIN unresolved_reorg_fences
		    ON unresolved_reorg_fences.project_asset_account_id = account.id
		  LEFT JOIN chain_assets AS asset
		    ON asset.id = balance_assets.chain_asset_id
		  LEFT JOIN treasury_floor
		    ON asset.standard = 'native'
		 CROSS JOIN LATERAL (
		       SELECT COALESCE(posting_totals.confirmed, 0) -
		              COALESCE(active_hold_totals.held, 0) -
		              CASE WHEN treasury_floor.blockchain_id IS NULL THEN 0
		                   ELSE treasury_floor.amount END AS headroom
		 ) AS payable
		 -- The payout claim's own fences: a frozen account, the asset's or the network's fee asset's, and a restore's
		 -- recovery the operator has not accepted.
		 CROSS JOIN LATERAL (
		       SELECT `+outbound.AccountFrozen+` OR (SELECT public.recovery_hold_open()) AS refused
		         FROM (SELECT canonical_network_health.blockchain_id, balance_assets.chain_asset_id) AS candidate
		 ) AS claim
		 ORDER BY balance_assets.chain_asset_id ASC
	`,
		networkID, networkID, networkID, networkID,
		networkID, networkID, networkID, networkID, networkID,
	).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("get project balances: %w", err)
	}
	if records == nil {
		records = make([]ExternalProjectBalanceRecord, 0)
	}
	return records, nil
}

func (s *SQLExternalAPIStore) ListTransactions(ctx context.Context, query TransactionListQuery) ([]ExternalTransactionRecord, error) {
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	if query.State != nil && !query.State.Valid() {
		return nil, fmt.Errorf("%w: invalid transaction state", ErrExternalAPIInvalid)
	}
	if query.Source != "" && query.Source != "deposit" && query.Source != "withdrawal" &&
		query.Source != "sweep" && query.Source != "manual" {
		return nil, fmt.Errorf("%w: invalid transaction source", ErrExternalAPIInvalid)
	}
	if query.CreatedFrom != nil && query.CreatedTo != nil && query.CreatedFrom.After(*query.CreatedTo) {
		return nil, fmt.Errorf("%w: created_from is after created_to", ErrExternalAPIInvalid)
	}
	if err := refuseUnknownFilters(ctx, s.db,
		idFilter{"wallet_id", "deposit_wallets", "customer address", query.WalletID},
		idFilter{"network", "blockchains", "network", query.NetworkID},
		idFilter{"asset", "chain_assets", "asset", query.AssetID},
	); err != nil {
		return nil, err
	}

	dbQuery := externalTransactionQuery(s.db.WithContext(ctx)).
		Where(`EXISTS (
			SELECT 1
			FROM project_chain_transaction_roles AS project_visibility
			WHERE project_visibility.chain_transaction_id = chain_tx.id
			  AND project_visibility.blockchain_id = chain_tx.blockchain_id
		)`)
	if query.NetworkID != nil {
		dbQuery = dbQuery.Where("chain_tx.blockchain_id = ?", *query.NetworkID)
	}
	if query.WalletID != nil {
		dbQuery = dbQuery.Where(`EXISTS (
			SELECT 1
			FROM deposit_wallets filtered_wallet
			JOIN chain_events filtered_event
			  ON filtered_event.chain_transaction_id = chain_tx.id
			 AND filtered_event.blockchain_id = chain_tx.blockchain_id
			JOIN chain_effects filtered_effect
			  ON filtered_effect.event_id = filtered_event.id
			 AND filtered_effect.blockchain_id = filtered_event.blockchain_id
			WHERE filtered_wallet.id = ?
			  AND filtered_effect.wallet_id = filtered_wallet.wallet_id
		)`, *query.WalletID)
	}
	// Each transaction's events by key and each event's effects by event alone (OFFSET 0): joined by the network or the
	// asset, stale statistics read every event of the network and the asset's whole history once per transaction.
	if query.AssetID != nil {
		dbQuery = dbQuery.Where(`EXISTS (
			SELECT 1
			  FROM (SELECT filtered_event.id, filtered_event.blockchain_id FROM chain_events filtered_event
			         WHERE filtered_event.chain_transaction_id = chain_tx.id
			        OFFSET 0) AS filtered_event
			 CROSS JOIN LATERAL (
			       SELECT filtered_effect.blockchain_id, filtered_effect.chain_asset_id FROM chain_effects filtered_effect
			        WHERE filtered_effect.event_id = filtered_event.id
			       OFFSET 0) AS filtered_effect
			 WHERE filtered_event.blockchain_id = chain_tx.blockchain_id
			   AND filtered_effect.blockchain_id = filtered_event.blockchain_id
			   AND filtered_effect.chain_asset_id = ?
		)`, *query.AssetID)
	}
	if query.State != nil {
		dbQuery = dbQuery.Where("chain_tx.state = ?", *query.State)
	}
	if query.ScannerStale != nil {
		dbQuery = dbQuery.Where("chain_tx.scanner_stale = ?", *query.ScannerStale)
	}
	if query.TxHash != "" {
		// As sent, or in rippled's spelling, which XRPL rows store: the query names no network.
		spellings := []string{query.TxHash}
		if xrpl, err := chainhash.Transaction(chainhash.XRPL, query.TxHash); err == nil {
			spellings = append(spellings, xrpl)
		}
		dbQuery = dbQuery.Where("chain_tx.tx_hash IN ?", spellings)
	}
	if query.Source != "" {
		dbQuery = dbQuery.Where(`EXISTS (
			SELECT 1
			FROM project_chain_transaction_roles AS source_visibility
			WHERE source_visibility.chain_transaction_id = chain_tx.id
			  AND source_visibility.blockchain_id = chain_tx.blockchain_id
			  AND source_visibility.role = ?
		)`, query.Source)
	}
	if query.CreatedFrom != nil {
		dbQuery = dbQuery.Where("chain_tx.created_at >= ?", *query.CreatedFrom)
	}
	if query.CreatedTo != nil {
		dbQuery = dbQuery.Where("chain_tx.created_at < ?", *query.CreatedTo)
	}
	if query.Cursor != nil {
		dbQuery = dbQuery.Where(
			"(chain_tx.created_at, chain_tx.id) < (?, ?)",
			query.Cursor.CreatedAt, query.Cursor.ID,
		)
	}

	var records []ExternalTransactionRecord
	if err := dbQuery.Order("chain_tx.created_at DESC, chain_tx.id DESC").Limit(query.Limit).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("list external transactions: %w", err)
	}
	pointers := make([]*ExternalTransactionRecord, 0, len(records))
	for index := range records {
		if err := records[index].hydrateSources(); err != nil {
			return nil, fmt.Errorf("list external transactions: %w", err)
		}
		pointers = append(pointers, &records[index])
	}
	if err := s.loadTransactionAmounts(ctx, pointers); err != nil {
		return nil, fmt.Errorf("list external transactions: %w", err)
	}
	return records, nil
}

// Ownership arms must mirror confirmationworker.ownedConfirmedEffectsQuery,
// or /transactions and /balances disagree.
func (s *SQLExternalAPIStore) loadTransactionAmounts(
	ctx context.Context,
	records []*ExternalTransactionRecord,
) error {
	if len(records) == 0 {
		return nil
	}
	listed := make([]string, 0, len(records))
	for _, record := range records {
		listed = append(listed, record.ID.String())
	}
	// Only the first arm names a customer address. Each arm reads a listed transaction's events by its id alone, then
	// each one's effects and each effect's deposit wallet by key (OFFSET 0): on stale statistics an IN list read every
	// event of the network, and joined effects read every event of an airdrop once per deposit wallet.
	movement := `
		WITH listed AS MATERIALIZED (SELECT unnest(?::uuid[]) AS id),
		project_movement AS (
			SELECT event.chain_transaction_id AS chain_transaction_id,
			       effect.chain_asset_id AS chain_asset_id,
			       effect.amount AS amount,
			       wallet.id AS deposit_wallet_id,
			       wallet.external_id
			  FROM listed
			 CROSS JOIN LATERAL (
			       SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status
			         FROM chain_events event
			        WHERE event.chain_transaction_id = listed.id
			       OFFSET 0) AS event
			 CROSS JOIN LATERAL (
			       SELECT effect.blockchain_id, effect.chain_asset_id, effect.amount, effect.wallet_id, effect.kind
			         FROM chain_effects effect
			        WHERE effect.event_id = event.id
			       OFFSET 0) AS effect
			 CROSS JOIN LATERAL (
			       SELECT wallet.id, wallet.blockchain_id, wallet.status, wallet.external_id
			         FROM deposit_wallets wallet
			        WHERE wallet.wallet_id = effect.wallet_id
			       OFFSET 0) AS wallet
			 WHERE effect.blockchain_id = event.blockchain_id
			   AND wallet.blockchain_id = effect.blockchain_id
			   AND wallet.status = 'active'
			   AND event.status <> 'orphaned'
			   AND effect.kind <> 'fee'
			UNION ALL
			SELECT event.chain_transaction_id,
			       effect.chain_asset_id,
			       effect.amount,
			       NULL::uuid,
			       NULL
			  FROM listed
			  JOIN evm_sweep_transaction_links link ON link.chain_transaction_id = listed.id
			 CROSS JOIN LATERAL (
			       SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status
			         FROM chain_events event
			        WHERE event.chain_transaction_id = listed.id
			       OFFSET 0) AS event
			 CROSS JOIN LATERAL (
			       SELECT effect.blockchain_id, effect.chain_asset_id, effect.amount, effect.wallet_id, effect.kind,
			              effect.address
			         FROM chain_effects effect
			        WHERE effect.event_id = event.id
			       OFFSET 0) AS effect
			 WHERE link.blockchain_id = event.blockchain_id
			   AND effect.blockchain_id = event.blockchain_id
			   AND event.status <> 'orphaned'
			   AND effect.kind <> 'fee'
			   -- The swept wallet's own leg is already the first arm's; taking
			   -- it here too would post its debit twice.
			   AND effect.wallet_id IS NULL
			   -- No lower(): the link columns are CHECK-pinned lowercase hex and
			   -- EVM ingests case-insensitively, so folding buys nothing here
			   -- and would silently drop the credit on a case-significant chain.
			   AND btrim(effect.address) IN (
			       link.source_address, link.destination_address
			   )
			UNION ALL
			SELECT event.chain_transaction_id,
			       effect.chain_asset_id,
			       effect.amount,
			       NULL::uuid,
			       NULL
			  FROM listed
			  -- A consolidation links one row per address it controls; only the
			  -- treasury row is the credit. The source rows are deposit wallets
			  -- and are the first arm's already.
			  JOIN bitcoin_sweep_transaction_links bitcoin_link
			    ON bitcoin_link.chain_transaction_id = listed.id AND bitcoin_link.is_treasury
			 CROSS JOIN LATERAL (
			       SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status
			         FROM chain_events event
			        WHERE event.chain_transaction_id = listed.id
			       OFFSET 0) AS event
			 CROSS JOIN LATERAL (
			       SELECT effect.blockchain_id, effect.chain_asset_id, effect.amount, effect.wallet_id, effect.kind,
			              effect.address
			         FROM chain_effects effect
			        WHERE effect.event_id = event.id
			       OFFSET 0) AS effect
			 WHERE bitcoin_link.blockchain_id = effect.blockchain_id
			   AND effect.blockchain_id = event.blockchain_id
			   AND event.status <> 'orphaned'
			   AND effect.kind <> 'fee'
			   AND effect.wallet_id IS NULL
			   AND btrim(effect.address) = bitcoin_link.address
			UNION ALL
			SELECT event.chain_transaction_id, effect.chain_asset_id, effect.amount, NULL::uuid, NULL
			  FROM listed
			  -- The transaction is asked first, by key, and its events hang on the answer: only an outside move into the
			  -- treasury reads its effects (fresh statistics read every listed airdrop's events first).
			 CROSS JOIN LATERAL (
			       SELECT transaction.id, transaction.blockchain_id FROM chain_transactions transaction
			        WHERE transaction.id = listed.id AND ` + sqlfrag.OutsideTransferIntoTheTreasury + `
			       OFFSET 0) AS transaction
			 CROSS JOIN LATERAL (
			       SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status
			         FROM chain_events event
			        WHERE event.chain_transaction_id = transaction.id
			       OFFSET 0) AS event
			 CROSS JOIN LATERAL (
			       SELECT effect.blockchain_id, effect.chain_asset_id, effect.amount, effect.wallet_id, effect.kind,
			              effect.address
			         FROM chain_effects effect
			        WHERE effect.event_id = event.id
			       OFFSET 0) AS effect
			 WHERE effect.blockchain_id = event.blockchain_id
			   AND event.status <> 'orphaned'
			   AND ` + sqlfrag.TreasuryLegOfAnOutsideTransfer + `
			UNION ALL
			SELECT withdrawal.chain_transaction_id,
			       withdrawal.chain_asset_id,
			       -withdrawal.amount,
			       NULL::uuid,
			       NULL
			  FROM listed
			  JOIN withdrawals withdrawal ON withdrawal.chain_transaction_id = listed.id
			  JOIN chain_transactions chain_tx
			    ON chain_tx.id = withdrawal.chain_transaction_id
			   AND chain_tx.blockchain_id = withdrawal.blockchain_id
			 WHERE withdrawal.status <> 'failed'
			   AND chain_tx.state <> 'reverted'
			   -- By the schema's outcome, one that failed or moved nothing paid no principal, as transaction.confirmed says.
			   AND COALESCE(public.withdrawal_transaction_outcome(withdrawal.id, chain_tx.id), chain_tx.succeeded)
			       IS NOT FALSE
		)`
	arguments := []any{"{" + strings.Join(listed, ",") + "}"}
	// In one pass: each transaction's amounts, each customer address it credited, and each payment and asset our own
	// wallet sent, whose credits name no customer (transaction.confirmed's rule, sqlfrag.OwnSpend once per payment and
	// asset). No movement is joined to another relation: stale statistics read every movement once per deposit wallet.
	var rows []struct {
		Part string `gorm:"column:part"`
		ExternalTransactionAmountRecord
		WalletID   *uuid.UUID `gorm:"column:wallet_id"`
		ExternalID *string    `gorm:"column:external_id"`
	}
	if err := s.db.WithContext(ctx).Raw(movement+`, credited AS MATERIALIZED (
		     SELECT chain_transaction_id, deposit_wallet_id, external_id, chain_asset_id, SUM(amount) AS amount
		       FROM project_movement
		      WHERE deposit_wallet_id IS NOT NULL
		      GROUP BY chain_transaction_id, deposit_wallet_id, external_id, chain_asset_id
		     HAVING SUM(amount) > 0
		)
		SELECT 'moved' AS part, chain_transaction_id, chain_asset_id, SUM(amount) AS amount, NULL::uuid AS wallet_id,
		       NULL AS external_id
		  FROM project_movement
		 GROUP BY chain_transaction_id, chain_asset_id
		UNION ALL
		SELECT 'credited', chain_transaction_id, chain_asset_id, amount, deposit_wallet_id, external_id FROM credited
		UNION ALL
		SELECT 'own', paid.chain_transaction_id, paid.chain_asset_id, 0, NULL, NULL
		  FROM (SELECT DISTINCT chain_asset_id, chain_transaction_id FROM credited) AS paid
		  JOIN chain_transactions AS payment ON payment.id = paid.chain_transaction_id
		 WHERE `+sqlfrag.OwnSpend("payment", "paid.chain_asset_id")+`
		 ORDER BY 2, 5 NULLS FIRST, 3
	`, arguments...).Scan(&rows).Error; err != nil {
		return fmt.Errorf("load external transaction amounts: %w", err)
	}
	own := make(map[[2]uuid.UUID]bool)
	for _, row := range rows {
		if row.Part == "own" {
			own[[2]uuid.UUID{row.ChainTransactionID, row.ChainAssetID}] = true
		}
	}
	byTransaction := make(map[uuid.UUID][]ExternalTransactionAmountRecord, len(records))
	walletsByTransaction := make(map[uuid.UUID][]ExternalTransactionWalletRecord, len(records))
	for _, row := range rows {
		switch {
		case row.Part == "moved":
			byTransaction[row.ChainTransactionID] = append(byTransaction[row.ChainTransactionID],
				row.ExternalTransactionAmountRecord)
		case row.Part == "credited" && !own[[2]uuid.UUID{row.ChainTransactionID, row.ChainAssetID}]:
			wallets := walletsByTransaction[row.ChainTransactionID]
			if last := len(wallets) - 1; last < 0 || wallets[last].WalletID != *row.WalletID {
				wallets = append(wallets, ExternalTransactionWalletRecord{WalletID: *row.WalletID, ExternalID: *row.ExternalID})
			}
			wallet := &wallets[len(wallets)-1]
			wallet.Amounts = append(wallet.Amounts, row.ExternalTransactionAmountRecord)
			walletsByTransaction[row.ChainTransactionID] = wallets
		}
	}
	for _, record := range records {
		amounts := byTransaction[record.ID]
		if amounts == nil {
			amounts = make([]ExternalTransactionAmountRecord, 0)
		}
		record.Amounts = amounts
		record.Wallets = walletsByTransaction[record.ID]
	}
	return nil
}

func (s *SQLExternalAPIStore) GetTransaction(ctx context.Context, id uuid.UUID) (*ExternalTransactionRecord, error) {
	var record ExternalTransactionRecord
	result := externalTransactionQuery(s.db.WithContext(ctx)).
		Where(`chain_tx.id = ? AND EXISTS (
			SELECT 1
			FROM project_chain_transaction_roles AS project_visibility
			WHERE project_visibility.chain_transaction_id = chain_tx.id
			  AND project_visibility.blockchain_id = chain_tx.blockchain_id
		)`, id).
		Limit(1).Scan(&record)
	if result.Error != nil {
		return nil, fmt.Errorf("get external transaction: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, fmt.Errorf("%w: transaction", ErrExternalAPINotFound)
	}
	if err := record.hydrateSources(); err != nil {
		return nil, fmt.Errorf("get external transaction: %w", err)
	}
	if err := s.loadTransactionAmounts(ctx, []*ExternalTransactionRecord{&record}); err != nil {
		return nil, fmt.Errorf("get external transaction: %w", err)
	}
	return &record, nil
}

// withdrawals.last_error of a claim handed back, its attempt refunded, because the network's node or scanner could not
// serve it, or a stop or the cycle's deadline cut its signing; protect_withdrawal_lease_fence's refund list names each.
var networkBackPressureCodes = []string{
	"rpc_estimate_failed", "reference_block_unavailable", "blockhash_unavailable", "destination_token_account_unknown",
	"trust_line_unavailable", outbound.CheckpointUnavailableCode, "send_outcome_unknown", "node_not_ready",
	"fee_below_node_floor", outbound.SigningInterruptedCode, "validated_ledger_unchanged", outbound.FeeAboveLimitCode,
}

// The last_error codes the waiting reason reads, bound as text[] in the order its placeholders take them.
var (
	heldBackCodes = sqlfrag.TextArray([]string{models.WithdrawalHeldBackReserve, models.WithdrawalHeldBackRentExempt,
		models.WithdrawalHeldBackFunds})
	backPressureCodes = sqlfrag.TextArray(networkBackPressureCodes)
)

// Why a queued payout waits, first match: the claims' own gates read live, then what its lane last recorded on it.
var withdrawalWaitingReason = `CASE WHEN withdrawal.status = 'queued' THEN CASE
	WHEN NOT ` + quarantine.Filter("withdrawal.id", "", quarantine.Payout) + ` OR EXISTS (
	    SELECT 1 FROM outbound_reconciliation_cases AS parked
	     WHERE parked.withdrawal_id = withdrawal.id AND parked.status NOT IN ('resolved', 'cancelled'))
	  -- A treasury incident's transaction already paid it: fail-payout or release-repeated-payout ends the wait.
	  OR NOT ` + sqlfrag.NoRepeatHold("withdrawal") + `
	THEN 'set_aside'
	WHEN EXISTS (SELECT 1 FROM withdrawals AS candidate WHERE candidate.id = withdrawal.id AND ` + outbound.AccountFrozen + `)
	THEN 'reorg_in_progress'
	-- An operator recovering the database after a restore, or holding payout sends: none goes out until it ends.
	WHEN (SELECT public.recovery_hold_open()) OR NOT ` + sqlfrag.NoPayoutSendHold + ` THEN 'network_unavailable'
	-- The scanner rule at the revision its claim waits for (the newest activated where its capability says so, binds a
	-- text[]), and no step this long: nothing scans the network, such as one left out at startup.
	WHEN public.canonical_checkpoint_admits_spend(withdrawal.blockchain_id, GREATEST(withdrawal.allowlist_revision,
	       CASE WHEN withdrawal.blockchain_id::text = ANY(?::text[]) THEN
	       ` + sqlfrag.LatestActivatedAllowlistRevision("withdrawal.blockchain_id", "CURRENT_TIMESTAMP") + ` END)) IS NOT TRUE
	  OR NOT EXISTS (
	    SELECT 1 FROM chain_sync_checkpoints AS checkpoint
	     WHERE checkpoint.blockchain_id = withdrawal.blockchain_id
	       AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
	       AND checkpoint.last_successful_scan_at > clock_timestamp() - interval '10 minutes')
	THEN 'network_unavailable'
	WHEN EXISTS (SELECT 1 FROM evm_treasury_nonce_drifts AS drift WHERE drift.blockchain_id = withdrawal.blockchain_id)
	THEN 'treasury_nonce_drift'
	WHEN withdrawal.last_error = ANY(?::text[])
	THEN 'treasury_underfunded'
	-- An EVM treasury sends one transaction at a time: another payout's, or a sweep's top-up.
	WHEN EXISTS (
	    SELECT 1 FROM active_evm_address_lanes AS lane
	      JOIN chain_signer_bindings AS treasury
	        ON treasury.blockchain_id = lane.blockchain_id AND lane.address = lower(treasury.main_address)
	      JOIN chain_runtime_identities AS runtime
	        ON runtime.blockchain_id = lane.blockchain_id AND runtime.namespace = 'eip155'
	     WHERE lane.blockchain_id = withdrawal.blockchain_id)
	THEN 'treasury_busy'
	WHEN withdrawal.last_error = ANY(?::text[]) OR EXISTS (
	    SELECT 1 FROM outbound_fee_limit_holds AS held
	     WHERE held.blockchain_id = withdrawal.blockchain_id AND held.chain_asset_id = withdrawal.chain_asset_id
	       AND ` + sqlfrag.FeeLimitHoldActive + `)
	THEN 'network_unavailable'
	WHEN withdrawal.last_error = '` + outbound.AccountFrozenCode + `' THEN 'reorg_in_progress'
	WHEN withdrawal.last_error IS NOT NULL AND withdrawal.next_attempt_at > clock_timestamp() THEN 'retry_scheduled'
END END`

func (s *SQLExternalAPIStore) GetWithdrawal(ctx context.Context, id uuid.UUID) (*WithdrawalRecord, error) {
	var record WithdrawalRecord
	result := s.db.WithContext(ctx).Table("withdrawals AS withdrawal").
		Select(`
			withdrawal.id,
			withdrawal.blockchain_id AS network_id,
			withdrawal.chain_asset_id AS asset_id,
			withdrawal.amount,
			withdrawal.raw_amount,
			withdrawal.source,
			withdrawal.destination_address,
			withdrawal.destination_type,
			withdrawal.destination_tag,
			withdrawal.destination_memo,
			withdrawal.fee_policy,
			withdrawal.requested_by,
			withdrawal.external_id,
			withdrawal.status,
			withdrawal.status AS last_settled_status,
			CASE WHEN EXISTS (
				SELECT 1
				  FROM outbound_canonical_reorg_cases reorg_case
				 WHERE reorg_case.withdrawal_id = withdrawal.id
				   AND reorg_case.blockchain_id = withdrawal.blockchain_id
				   AND reorg_case.chain_asset_id = withdrawal.chain_asset_id
				   AND reorg_case.status <> 'resolved'
			) THEN 'reconciliation_required' ELSE withdrawal.status END AS effective_status,
			-- A superseded case's transaction is dead: the payout's own columns name what pays it.
			COALESCE((
				SELECT CASE WHEN reorg_case.superseded_reason_code IS NULL THEN reorg_case.chain_transaction_id END
				  FROM outbound_canonical_reorg_cases reorg_case
				 WHERE reorg_case.withdrawal_id = withdrawal.id
				   AND reorg_case.blockchain_id = withdrawal.blockchain_id
				   AND reorg_case.chain_asset_id = withdrawal.chain_asset_id
				 ORDER BY reorg_case.generation DESC,
				          reorg_case.created_at DESC,
				          reorg_case.id DESC
				 LIMIT 1
			), withdrawal.chain_transaction_id) AS chain_transaction_id,
			COALESCE((
				SELECT CASE WHEN reorg_case.superseded_reason_code IS NULL THEN reorg_case.tx_hash END
				  FROM outbound_canonical_reorg_cases reorg_case
				 WHERE reorg_case.withdrawal_id = withdrawal.id
				   AND reorg_case.blockchain_id = withdrawal.blockchain_id
				   AND reorg_case.chain_asset_id = withdrawal.chain_asset_id
				 ORDER BY reorg_case.generation DESC,
				          reorg_case.created_at DESC,
				          reorg_case.id DESC
				 LIMIT 1
			), withdrawal.tx_hash) AS tx_hash,
			withdrawal.failure_code,
			withdrawal.failure_message,
			withdrawal.failure_retryable,
			`+withdrawalWaitingReason+` AS waiting_reason,
			withdrawal.completed_at,
			withdrawal.created_at,
			withdrawal.updated_at
		`, s.newestRevisionClaims, heldBackCodes, backPressureCodes).Where("withdrawal.id = ?", id).
		Limit(1).Scan(&record)
	if result.Error != nil {
		return nil, fmt.Errorf("get withdrawal: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, fmt.Errorf("%w: withdrawal", ErrExternalAPINotFound)
	}
	if record.LastSettledStatus == "" {
		record.LastSettledStatus = record.Status
	}
	if record.EffectiveStatus == "" {
		record.EffectiveStatus = string(record.Status)
	}
	hydrateWithdrawalFailure(&record)
	if record.ChainTransactionID != nil {
		transaction, err := s.GetTransaction(ctx, *record.ChainTransactionID)
		if err != nil {
			return nil, fmt.Errorf("load withdrawal transaction: %w", err)
		}
		record.Transaction = transaction
	}
	return &record, nil
}

func (s *SQLExternalAPIStore) GetWithdrawalDestinationDescriptor(ctx context.Context, assetID uuid.UUID) (WithdrawalDestinationDescriptor, error) {
	if assetID == uuid.Nil {
		return WithdrawalDestinationDescriptor{}, fmt.Errorf("%w: asset id is required", ErrExternalAPIInvalid)
	}
	return withdrawalDestinationDescriptor(s.db.WithContext(ctx), assetID)
}

func withdrawalDestinationDescriptor(db *gorm.DB, assetID uuid.UUID) (WithdrawalDestinationDescriptor, error) {
	var descriptor WithdrawalDestinationDescriptor
	result := db.Table("chain_assets AS asset").
		Select("chain.code AS chain_code, blockchain.network, asset.standard AS asset_standard").
		Joins("JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Where("asset.id = ?", assetID).
		Limit(1).Scan(&descriptor)
	if result.Error != nil {
		return WithdrawalDestinationDescriptor{}, fmt.Errorf("get withdrawal destination descriptor: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return WithdrawalDestinationDescriptor{}, unknownPayoutAsset
	}
	return descriptor, nil
}

func (s *SQLExternalAPIStore) CreateQueuedDepositWallet(ctx context.Context, claim IdempotencyClaim, params CreateDepositWalletParams) (StoredCommandResponse, error) {
	if err := validateIdempotencyClaim(claim); err != nil {
		return StoredCommandResponse{}, err
	}
	params.ExternalID = strings.TrimSpace(params.ExternalID)
	params.AddressType = strings.TrimSpace(params.AddressType)
	params.RequestedBy = strings.TrimSpace(params.RequestedBy)
	if params.NetworkID == uuid.Nil || params.ExternalID == "" || params.RequestedBy == "" {
		return StoredCommandResponse{}, fmt.Errorf("%w: wallet fields are required", ErrExternalAPIInvalid)
	}
	// Characters, as varchar(255) and the spec's maxLength count them.
	if utf8.RuneCountInString(params.ExternalID) > 255 || len(params.AddressType) > 32 || len(params.RequestedBy) > 255 {
		return StoredCommandResponse{}, fmt.Errorf("%w: wallet field exceeds maximum length", ErrExternalAPIInvalid)
	}
	assetIDs, err := uniqueUUIDs(params.AssetIDs)
	if err != nil {
		return StoredCommandResponse{}, err
	}
	params.AssetIDs = assetIDs

	response, err := s.createQueuedDepositWallet(ctx, claim, params)
	if isConstraint(err, "uq_idempotency_keys_key") {
		return s.replayIdempotency(ctx, claim)
	}
	return response, classifyExternalWriteError(err)
}

func (s *SQLExternalAPIStore) createQueuedDepositWallet(ctx context.Context, claim IdempotencyClaim, params CreateDepositWalletParams) (StoredCommandResponse, error) {
	var response StoredCommandResponse
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if replay, found, err := loadIdempotency(tx, claim, true); err != nil {
			return err
		} else if found {
			response = replay
			return nil
		}
		chainCode, err := loadActiveNetworkCode(tx, params.NetworkID, s.enabledNetworkIDs)
		if err != nil {
			return err
		}
		params.AddressType, err = s.normalizeDepositWalletAddressType(params.NetworkID, chainCode, params.AddressType)
		if err != nil {
			return err
		}

		assetRevisions, err := loadDepositAssetRevisions(tx, params.NetworkID, params.AssetIDs, s.runtimeAssetCapabilities)
		if err != nil {
			return err
		}
		if err := createProcessingClaim(tx, claim); err != nil {
			return err
		}

		// Database time: a host clock ahead would drag the address's later events to it.
		now, err := dbclock.Transaction(tx)
		if err != nil {
			return err
		}
		resourceID := uuid.New()
		wallet := models.DepositWallet{
			ID:                   resourceID,
			BlockchainID:         params.NetworkID,
			ExternalID:           params.ExternalID,
			RequestedAddressType: params.AddressType,
			Status:               models.DepositWalletStatusQueued,
			HistorySyncStatus:    models.DepositHistorySyncStatusPending,
			MaxAttempts:          10,
			NextAttemptAt:        &now,
			RequestedBy:          params.RequestedBy,
			CreatedAt:            now,
			UpdatedAt:            now,
		}
		if err := tx.Omit(clause.Associations).Create(&wallet).Error; err != nil {
			return err
		}
		for _, assetID := range params.AssetIDs {
			requested := models.DepositWalletRequestedAsset{
				DepositWalletID:   resourceID,
				BlockchainID:      params.NetworkID,
				ChainAssetID:      assetID,
				AllowlistRevision: assetRevisions[assetID],
				CreatedAt:         now,
			}
			if err := tx.Omit(clause.Associations).Create(&requested).Error; err != nil {
				return err
			}
		}

		body, err := marshalDepositWalletRecord(DepositWalletRecord{
			ID:                   resourceID,
			NetworkID:            params.NetworkID,
			ExternalID:           params.ExternalID,
			RequestedAddressType: params.AddressType,
			Status:               models.DepositWalletStatusQueued,
			HistorySyncStatus:    models.DepositHistorySyncStatusPending,
			AssetIDs:             append([]uuid.UUID(nil), params.AssetIDs...),
			CreatedAt:            now,
			UpdatedAt:            now,
		})
		if err != nil {
			return err
		}
		response = newStoredResponse(resourceID, "/api/v1/wallets/"+resourceID.String(), body)
		return completeClaim(tx, claim, "deposit_wallet", response)
	})
	return response, err
}

func (s *SQLExternalAPIStore) CreateQueuedWithdrawal(ctx context.Context, claim IdempotencyClaim, params CreateWithdrawalParams) (StoredCommandResponse, error) {
	if err := validateIdempotencyClaim(claim); err != nil {
		return StoredCommandResponse{}, err
	}
	params.DestinationAddress = strings.TrimSpace(params.DestinationAddress)
	params.DestinationType = strings.TrimSpace(params.DestinationType)
	params.FeePolicy = strings.TrimSpace(params.FeePolicy)
	params.RequestedBy = strings.TrimSpace(params.RequestedBy)
	if params.AssetID == uuid.Nil || params.DestinationAddress == "" || params.RequestedBy == "" {
		return StoredCommandResponse{}, fmt.Errorf("%w: withdrawal fields are required", ErrExternalAPIInvalid)
	}
	destinationType := models.WithdrawalDestinationType(params.DestinationType)
	if !destinationType.Valid() {
		return StoredCommandResponse{}, fmt.Errorf("%w: invalid destination type", ErrExternalAPIInvalid)
	}
	feePolicy := models.WithdrawalFeePolicy(params.FeePolicy)
	if !feePolicy.Valid() {
		return StoredCommandResponse{}, fmt.Errorf("%w: invalid fee policy", ErrExternalAPIInvalid)
	}
	if params.Amount.Cmp(ledger.ExactAmount{}) <= 0 {
		return StoredCommandResponse{}, fmt.Errorf("%w: amount must be positive", ErrExternalAPIInvalid)
	}
	if params.DestinationTag != nil && (*params.DestinationTag < 0 || *params.DestinationTag > 4_294_967_295) {
		return StoredCommandResponse{}, fmt.Errorf("%w: destination tag out of range", ErrExternalAPIInvalid)
	}
	if params.DestinationMemo != nil {
		memo := strings.TrimSpace(*params.DestinationMemo)
		if memo == "" {
			return StoredCommandResponse{}, fmt.Errorf("%w: destination memo is empty", ErrExternalAPIInvalid)
		}
		params.DestinationMemo = &memo
	}
	if params.ExternalID != nil && (*params.ExternalID == "" || strings.TrimSpace(*params.ExternalID) != *params.ExternalID ||
		utf8.RuneCountInString(*params.ExternalID) > 255) {
		return StoredCommandResponse{}, fmt.Errorf("%w: invalid external_id", ErrExternalAPIInvalid)
	}

	response, err := s.createQueuedWithdrawal(ctx, claim, params)
	// A concurrent create took the external_id first and committed: once more, its payout answers.
	if isConstraint(err, "uq_withdrawals_external_id") {
		response, err = s.createQueuedWithdrawal(ctx, claim, params)
	}
	if isConstraint(err, "uq_idempotency_keys_key") {
		return s.replayIdempotency(ctx, claim)
	}
	return response, classifyExternalWriteError(err)
}

func (s *SQLExternalAPIStore) createQueuedWithdrawal(ctx context.Context, claim IdempotencyClaim, params CreateWithdrawalParams) (StoredCommandResponse, error) {
	var response StoredCommandResponse
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if replay, found, err := loadIdempotency(tx, claim, true); err != nil {
			return err
		} else if found {
			response = replay
			return nil
		}
		// Before the asset's checks, as a key's replay: a payout stays retrievable after its asset is turned off.
		if replay, found, err := loadWithdrawalReference(tx, params); err != nil {
			return err
		} else if found {
			// The presenting key keeps this answer, so it refuses another body as any used key does.
			response = replay
			if err := createProcessingClaim(tx, claim); err != nil {
				return err
			}
			return completeClaim(tx, claim, "withdrawal", replay)
		}
		asset, err := loadWithdrawalAsset(tx, params.AssetID, s.enabledNetworkIDs, s.runtimeAssetCapabilities)
		if err != nil {
			return err
		}
		if err := validateAssetAmount(params.Amount, asset.AmountModel, asset.Decimals,
			ledger.MaxTransferAtomic(asset.ChainCode, string(asset.Standard))); err != nil {
			return err
		}
		validatedDestination, err := validateWithdrawalDestination(asset, params)
		if err != nil {
			return err
		}
		if err := validateAboveDust(params.Amount, asset.Decimals, validatedDestination.ScriptPubKey); err != nil {
			return err
		}
		params.DestinationAddress = validatedDestination.CanonicalAddress
		params.DestinationTag = validatedDestination.Tag
		params.DestinationMemo = validatedDestination.Memo
		if err := createProcessingClaim(tx, claim); err != nil {
			return err
		}

		// Database time: withdrawal.queued takes updated_at, and the payout's later events read after it.
		now, err := dbclock.Transaction(tx)
		if err != nil {
			return err
		}
		resourceID := uuid.New()
		canonicalAmount := params.Amount.String()
		withdrawal := models.Withdrawal{
			ID:                 resourceID,
			BlockchainID:       asset.NetworkID,
			ChainAssetID:       params.AssetID,
			AllowlistRevision:  asset.AllowlistRevision,
			Source:             "treasury",
			Amount:             params.Amount,
			RawAmount:          canonicalAmount,
			DestinationType:    models.WithdrawalDestinationType(params.DestinationType),
			DestinationAddress: params.DestinationAddress,
			DestinationTag:     params.DestinationTag,
			DestinationMemo:    params.DestinationMemo,
			FeePolicy:          models.WithdrawalFeePolicy(params.FeePolicy),
			Status:             models.WithdrawalStatusQueued,
			MaxAttempts:        10,
			NextAttemptAt:      &now,
			RequestedBy:        params.RequestedBy,
			ExternalID:         params.ExternalID,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		if err := tx.Omit(clause.Associations).Create(&withdrawal).Error; err != nil {
			return err
		}

		response, err = queuedWithdrawalResponse(withdrawal)
		if err != nil {
			return err
		}
		// No event here: the withdrawals outbox trigger emits `withdrawal.queued` in this transaction.
		return completeClaim(tx, claim, "withdrawal", response)
	})
	return response, err
}

// The 202 a payout's create answered: its creation re-told from the row it wrote.
func queuedWithdrawalResponse(withdrawal models.Withdrawal) (StoredCommandResponse, error) {
	createdAt := withdrawal.CreatedAt.UTC()
	body, err := marshalWithdrawalRecord(WithdrawalRecord{
		ID:                 withdrawal.ID,
		NetworkID:          withdrawal.BlockchainID,
		AssetID:            withdrawal.ChainAssetID,
		Amount:             withdrawal.Amount,
		RawAmount:          withdrawal.RawAmount,
		Source:             withdrawal.Source,
		DestinationAddress: withdrawal.DestinationAddress,
		DestinationType:    string(withdrawal.DestinationType),
		DestinationTag:     withdrawal.DestinationTag,
		DestinationMemo:    withdrawal.DestinationMemo,
		FeePolicy:          string(withdrawal.FeePolicy),
		RequestedBy:        withdrawal.RequestedBy,
		ExternalID:         withdrawal.ExternalID,
		Status:             models.WithdrawalStatusQueued,
		CreatedAt:          createdAt,
		UpdatedAt:          createdAt,
	})
	if err != nil {
		return StoredCommandResponse{}, err
	}
	return newStoredResponse(withdrawal.ID, "/api/v1/withdrawals/"+withdrawal.ID.String(), body), nil
}

// The payout an external_id names, at any age: the same request gets its first response, another is refused.
func loadWithdrawalReference(tx *gorm.DB, params CreateWithdrawalParams) (StoredCommandResponse, bool, error) {
	if params.ExternalID == nil {
		return StoredCommandResponse{}, false, nil
	}
	var withdrawal models.Withdrawal
	if err := tx.Where("external_id = ?", *params.ExternalID).Take(&withdrawal).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return StoredCommandResponse{}, false, nil
		}
		return StoredCommandResponse{}, false, err
	}
	sameDestination := withdrawal.DestinationAddress == params.DestinationAddress
	// Stored canonical: a retry may spell it as first sent, such as an upper-case bech32.
	if !sameDestination && withdrawal.ChainAssetID == params.AssetID {
		descriptor, err := withdrawalDestinationDescriptor(tx, params.AssetID)
		if err != nil {
			return StoredCommandResponse{}, true, err
		}
		canonical, err := withdrawaldestination.Validate(withdrawaldestination.Config{
			ChainCode: descriptor.ChainCode, Network: descriptor.Network, AssetStandard: descriptor.AssetStandard,
			DestinationType: models.WithdrawalDestinationType(params.DestinationType),
			Address:         params.DestinationAddress, Tag: params.DestinationTag, Memo: params.DestinationMemo,
		})
		sameDestination = err == nil && canonical.CanonicalAddress == withdrawal.DestinationAddress
	}
	if withdrawal.ChainAssetID != params.AssetID || withdrawal.RawAmount != params.Amount.String() ||
		string(withdrawal.DestinationType) != params.DestinationType || !sameDestination ||
		!equalPointers(withdrawal.DestinationTag, params.DestinationTag) ||
		!equalPointers(withdrawal.DestinationMemo, params.DestinationMemo) ||
		string(withdrawal.FeePolicy) != params.FeePolicy {
		return StoredCommandResponse{}, true, ErrWithdrawalExternalIDConflict
	}
	response, err := queuedWithdrawalResponse(withdrawal)
	if err != nil {
		return StoredCommandResponse{}, true, err
	}
	response.Replayed = true
	return response, true, nil
}

func equalPointers[T comparable](a, b *T) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func (s *SQLExternalAPIStore) replayIdempotency(ctx context.Context, claim IdempotencyClaim) (StoredCommandResponse, error) {
	var response StoredCommandResponse
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		loaded, found, err := loadIdempotency(tx, claim, true)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("idempotency race resolved without a persisted claim")
		}
		response = loaded
		return nil
	})
	return response, err
}

func validatePageQuery(cursor *PageCursor, limit int) error {
	if limit <= 0 || limit > maxExternalAPIPageSize {
		return fmt.Errorf("%w: page limit must be between 1 and %d", ErrExternalAPIInvalid, maxExternalAPIPageSize)
	}
	if cursor != nil && (cursor.ID == uuid.Nil || cursor.CreatedAt.IsZero()) {
		return fmt.Errorf("%w: incomplete page cursor", ErrExternalAPIInvalid)
	}
	return nil
}

func validateIdempotencyClaim(claim IdempotencyClaim) error {
	if claim.Key == "" || strings.TrimSpace(claim.Key) != claim.Key || len(claim.Key) > 255 {
		return fmt.Errorf("%w: invalid idempotency key", ErrExternalAPIInvalid)
	}
	if claim.Operation == "" || strings.TrimSpace(claim.Operation) != claim.Operation || len(claim.Operation) > 255 {
		return fmt.Errorf("%w: invalid idempotency operation", ErrExternalAPIInvalid)
	}
	if claim.RequestHash == ([32]byte{}) {
		return fmt.Errorf("%w: request hash is required", ErrExternalAPIInvalid)
	}
	return nil
}

func loadActiveNetworkCode(tx *gorm.DB, networkID uuid.UUID, enabledNetworkIDs []uuid.UUID) (string, error) {
	var chainCode string
	result := tx.Table("blockchains AS blockchain").
		Select("chain.code").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Where("blockchain.id = ? AND chain.is_active AND blockchain.id IN ?", networkID, enabledNetworkIDs).
		Limit(1).Scan(&chainCode)
	if result.Error != nil {
		return "", result.Error
	}
	if result.RowsAffected == 0 {
		return "", &FieldError{Field: "network", Message: "network is unknown or not enabled on this install",
			Err: ErrExternalAPINotFound}
	}
	return chainCode, nil
}

const evmFamily = "evm"

// A network's family by its chain code: every EVM network is evm, and every other chain is its own family.
func chainFamily(chainCode string) string {
	if chainCode == "ethereum" || chainCode == "bsc" || strings.HasPrefix(chainCode, "evm-") {
		return evmFamily
	}
	return chainCode
}

func normalizeAddressType(chainCode, requested string) (string, error) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	switch chainFamily(chainCode) {
	case "bitcoin":
		if requested == "" {
			return "p2tr", nil
		}
		if requested == "p2wpkh" {
			return "bech32", nil
		}
		// Never p2pkh: a legacy signature does not commit to its coin's amount.
		switch requested {
		case "p2sh", "bech32", "p2tr":
			return requested, nil
		default:
			return "", fmt.Errorf("%w: unsupported Bitcoin address type", ErrExternalAPIInvalid)
		}
	case evmFamily:
		return fixedAddressType(requested, "evm_hex")
	case "tron":
		return fixedAddressType(requested, "tron_base58check")
	case "solana":
		return fixedAddressType(requested, "solana_base58")
	case "xrpl":
		return fixedAddressType(requested, "xrpl_classic")
	default:
		return "", fmt.Errorf("%w: unknown network address family", ErrExternalAPIInvalid)
	}
}

func (s *SQLExternalAPIStore) normalizeDepositWalletAddressType(networkID uuid.UUID, chainCode, requested string) (string, error) {
	configured, ok := s.depositWalletAddressTypes[networkID]
	if !ok {
		return "", fmt.Errorf("%w: deposit wallet allocation is unavailable for this network", ErrAssetUnavailable)
	}
	configured, err := normalizeAddressType(chainCode, configured)
	if err != nil {
		return "", fmt.Errorf("invalid runtime deposit wallet capability: %w", err)
	}
	if requested == "" {
		return configured, nil
	}
	requested, err = normalizeAddressType(chainCode, requested)
	if err != nil {
		return "", err
	}
	if requested != configured {
		return "", fmt.Errorf("%w: address type is not enabled by the runtime wallet manager", ErrExternalAPIInvalid)
	}
	return configured, nil
}

func fixedAddressType(requested, canonical string) (string, error) {
	if requested == "" || requested == canonical {
		return canonical, nil
	}
	return "", fmt.Errorf("%w: address type does not match network", ErrExternalAPIInvalid)
}

func loadDepositAssetRevisions(tx *gorm.DB, networkID uuid.UUID, assetIDs []uuid.UUID, runtimeCapabilities map[runtimeAssetCapabilityKey]RuntimeAssetCapability) (map[uuid.UUID]int64, error) {
	revisions := make(map[uuid.UUID]int64, len(assetIDs))
	if len(assetIDs) == 0 {
		return nil, fmt.Errorf("%w: at least one deposit asset is required", ErrExternalAPIInvalid)
	}
	type row struct {
		ID                uuid.UUID
		Standard          models.AssetStandard
		AllowlistRevision int64
	}
	var rows []row
	if err := tx.Table("chain_assets AS asset").
		Select("asset.id, asset.standard, state.allowlist_revision").
		Joins(`JOIN chain_asset_states AS state
			ON state.chain_asset_id = asset.id
			AND state.blockchain_id = asset.blockchain_id`).
		Where(`asset.blockchain_id = ? AND asset.id IN ?
			AND state.state = 'active' AND state.deposit_enabled`, networkID, assetIDs).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) != len(assetIDs) {
		return nil, &FieldError{Field: "asset_ids", Message: "an asset in asset_ids is not on this network or takes no deposits",
			Err: ErrAssetUnavailable}
	}
	for _, row := range rows {
		capability := runtimeCapabilities[runtimeAssetCapabilityKey{
			networkID: networkID,
			standard:  row.Standard,
		}]
		if !capability.DepositEnabled {
			return nil, fmt.Errorf("%w: deposit asset runtime", ErrAssetUnavailable)
		}
		// Asset-exact: until the scanner adopts the asset's revision, payments to it would be ignored.
		if live := capability.currentRevision(); row.AllowlistRevision != live {
			return nil, fmt.Errorf(
				"%w: deposit asset runtime decodes allowlist revision %d, asset is at %d",
				ErrAssetUnavailable, live, row.AllowlistRevision)
		}
		revisions[row.ID] = row.AllowlistRevision
	}
	return revisions, nil
}

// An asset_id naming no asset, or one that is not active on a network this install runs: one answer for both.
var unknownPayoutAsset = &FieldError{Field: "asset_id", Message: "asset_id names no active asset on this install",
	Err: ErrAssetUnavailable}

type withdrawalAsset struct {
	NetworkID         uuid.UUID
	ChainCode         string
	Network           models.BlockchainNetwork
	Standard          models.AssetStandard
	AmountModel       ledger.AmountModel
	Decimals          *int
	AllowlistRevision int64
	WithdrawEnabled   bool
}

func loadWithdrawalAsset(tx *gorm.DB, assetID uuid.UUID, enabledNetworkIDs []uuid.UUID, runtimeCapabilities map[runtimeAssetCapabilityKey]RuntimeAssetCapability) (withdrawalAsset, error) {
	var asset withdrawalAsset
	result := tx.Table("chain_assets AS asset").
		Select(`asset.blockchain_id AS network_id, chain.code AS chain_code,
			blockchain.network, asset.standard, asset.amount_model, asset.decimals,
			state.allowlist_revision, state.withdraw_enabled`).
		Joins(`JOIN chain_asset_states AS state
			ON state.chain_asset_id = asset.id
			AND state.blockchain_id = asset.blockchain_id`).
		Joins("JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Where(`asset.id = ? AND asset.blockchain_id IN ? AND chain.is_active
			AND state.state = 'active'`, assetID, enabledNetworkIDs).
		Limit(1).Scan(&asset)
	if result.Error != nil {
		return withdrawalAsset{}, result.Error
	}
	if result.RowsAffected == 0 {
		return withdrawalAsset{}, unknownPayoutAsset
	}
	capability := runtimeCapabilities[runtimeAssetCapabilityKey{
		networkID: asset.NetworkID,
		standard:  asset.Standard,
	}]
	if !asset.WithdrawEnabled {
		return withdrawalAsset{}, fmt.Errorf("%w: withdrawal asset", ErrWithdrawalsOff)
	}
	if !capability.WithdrawalEnabled {
		return withdrawalAsset{}, fmt.Errorf("%w: withdrawal asset runtime", ErrWithdrawalsOff)
	}
	// As listed: refused until the network's scanner decodes the asset's revision.
	if live := capability.currentRevision(); asset.AllowlistRevision != live {
		return withdrawalAsset{}, fmt.Errorf(
			"%w: withdrawal asset runtime decodes allowlist revision %d, asset is at %d",
			ErrAssetUnavailable, live, asset.AllowlistRevision)
	}
	return asset, nil
}

func validateWithdrawalDestination(asset withdrawalAsset, params CreateWithdrawalParams) (withdrawaldestination.Result, error) {
	validated, err := withdrawaldestination.Validate(withdrawaldestination.Config{
		ChainCode:       asset.ChainCode,
		Network:         asset.Network,
		AssetStandard:   asset.Standard,
		DestinationType: models.WithdrawalDestinationType(params.DestinationType),
		Address:         params.DestinationAddress,
		Tag:             params.DestinationTag,
		Memo:            params.DestinationMemo,
	})
	if err != nil {
		return withdrawaldestination.Result{}, fmt.Errorf("%w: invalid withdrawal destination: %v", ErrExternalAPIInvalid, err)
	}
	return validated, nil
}

// Only a Bitcoin destination carries a script; the amount's precision is checked already.
func validateAboveDust(amount ledger.ExactAmount, decimals *int, script []byte) error {
	if script == nil || decimals == nil {
		return nil
	}
	atomic, err := amount.AtomicUnits(uint32(*decimals))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrAmountPrecision, err)
	}
	if limit := txsize.DustLimit(script); atomic.Cmp(big.NewInt(limit)) < 0 {
		return fmt.Errorf("%w: %s sat, and this address type needs at least %d", ErrAmountBelowDust, atomic, limit)
	}
	return nil
}

func validateAssetAmount(amount ledger.ExactAmount, model ledger.AmountModel, decimals *int, maxAtomic *big.Int) error {
	switch model {
	case ledger.AmountModelAtomicInteger:
		if decimals == nil || *decimals < 0 {
			return fmt.Errorf("%w: missing atomic decimals", ErrAmountPrecision)
		}
		atomic, err := amount.AtomicUnits(uint32(*decimals))
		if err != nil {
			return fmt.Errorf("%w: %v", ErrAmountPrecision, err)
		}
		// Past what its signer can carry, a payout would wait forever.
		if atomic.Cmp(maxAtomic) > 0 {
			return fmt.Errorf("%w: amount is %s atomic units, and one transfer carries at most %s", ErrExternalAPIInvalid,
				atomic, maxAtomic)
		}
		return nil
	case ledger.AmountModelXRPLDecimal:
		coefficient := amount.Coefficient()
		if coefficient.Sign() < 0 {
			coefficient.Abs(coefficient)
		}
		digits := coefficient.String()
		significant := strings.TrimRight(digits, "0")
		if len(significant) == 0 || len(significant) > 16 {
			return fmt.Errorf("%w: XRPL significant digits", ErrAmountPrecision)
		}
		adjustedExponent := int64(amount.Exponent()) + int64(len(digits)) - 1
		if adjustedExponent < -81 || adjustedExponent > 95 {
			return fmt.Errorf("%w: XRPL exponent", ErrAmountPrecision)
		}
		return nil
	default:
		return fmt.Errorf("%w: unknown amount model", ErrAmountPrecision)
	}
}

func uniqueUUIDs(values []uuid.UUID) ([]uuid.UUID, error) {
	seen := make(map[uuid.UUID]struct{}, len(values))
	result := make([]uuid.UUID, 0, len(values))
	for _, value := range values {
		if value == uuid.Nil {
			return nil, fmt.Errorf("%w: asset id is required", ErrExternalAPIInvalid)
		}
		if _, duplicate := seen[value]; duplicate {
			return nil, fmt.Errorf("%w: duplicate asset id", ErrExternalAPIInvalid)
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Slice(result, func(i, j int) bool { return bytes.Compare(result[i][:], result[j][:]) < 0 })
	return result, nil
}

// Timestamps come from the database clock, which the row's CHECKs and the reap compare against.
func createProcessingClaim(tx *gorm.DB, claim IdempotencyClaim) error {
	return tx.Model(&models.IdempotencyKey{}).Create(map[string]any{
		"id":                     uuid.New(),
		"idempotency_key":        claim.Key,
		"operation":              claim.Operation,
		"request_hash":           claim.RequestHash[:],
		"request_hash_algorithm": "sha256",
		"status":                 models.IdempotencyStatusProcessing,
		"expires_at":             gorm.Expr("clock_timestamp() + make_interval(secs => ?)", idempotencyTTL.Seconds()),
	}).Error
}

// A key is one call's: a key holding another call's scope cannot take it first and refuse this call.
func loadIdempotency(tx *gorm.DB, claim IdempotencyClaim, lock bool) (StoredCommandResponse, bool, error) {
	query := tx.Where("idempotency_key = ? AND operation = ?", claim.Key, claim.Operation)
	if lock {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var row models.IdempotencyKey
	if err := query.Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return StoredCommandResponse{}, false, nil
		}
		return StoredCommandResponse{}, false, err
	}
	if lock {
		result := tx.Where(
			"id = ? AND expires_at <= clock_timestamp()", row.ID,
		).Delete(&models.IdempotencyKey{})
		if result.Error != nil {
			return StoredCommandResponse{}, false, result.Error
		}
		if result.RowsAffected == 1 {
			return StoredCommandResponse{}, false, nil
		}
	}
	if !bytes.Equal(row.RequestHash, claim.RequestHash[:]) {
		return StoredCommandResponse{}, true, ErrIdempotencyConflict
	}
	if row.Status == models.IdempotencyStatusProcessing {
		return StoredCommandResponse{}, true, ErrIdempotencyInProgress
	}
	if row.ResourceID == nil || row.ResponseStatus == nil || len(row.ResponseHeaders) == 0 || len(row.ResponseBody) == 0 {
		return StoredCommandResponse{}, true, errors.New("terminal idempotency response is incomplete")
	}
	var headers map[string]string
	if err := json.Unmarshal(row.ResponseHeaders, &headers); err != nil {
		return StoredCommandResponse{}, true, fmt.Errorf("decode idempotency response headers: %w", err)
	}
	return StoredCommandResponse{
		ResourceID: *row.ResourceID,
		StatusCode: *row.ResponseStatus,
		Headers:    headers,
		Body:       append(json.RawMessage(nil), row.ResponseBody...),
		Replayed:   true,
	}, true, nil
}

func completeClaim(tx *gorm.DB, claim IdempotencyClaim, resourceType string, response StoredCommandResponse) error {
	headers, err := json.Marshal(response.Headers)
	if err != nil {
		return err
	}
	status := response.StatusCode
	result := tx.Model(&models.IdempotencyKey{}).
		Where("idempotency_key = ? AND operation = ? AND status = ?",
			claim.Key, claim.Operation, models.IdempotencyStatusProcessing).
		Updates(map[string]any{
			"status":           models.IdempotencyStatusCompleted,
			"resource_type":    resourceType,
			"resource_id":      response.ResourceID,
			"response_status":  status,
			"response_headers": datatypes.JSON(headers),
			"response_body":    datatypes.JSON(response.Body),
			"completed_at":     gorm.Expr("clock_timestamp()"),
			"updated_at":       gorm.Expr("clock_timestamp()"),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("idempotency claim was not completed")
	}
	return nil
}

func newStoredResponse(resourceID uuid.UUID, location string, body []byte) StoredCommandResponse {
	return StoredCommandResponse{
		ResourceID: resourceID,
		StatusCode: 202,
		Headers: map[string]string{
			"Content-Type": "application/json",
			"Location":     location,
		},
		Body: append(json.RawMessage(nil), body...),
	}
}

func marshalDepositWalletRecord(record DepositWalletRecord) ([]byte, error) {
	addressType := record.RequestedAddressType
	if record.ActualAddressType != nil {
		addressType = *record.ActualAddressType
	}
	return json.Marshal(struct {
		ID          uuid.UUID                  `json:"id"`
		NetworkID   uuid.UUID                  `json:"network_id"`
		ExternalID  string                     `json:"external_id"`
		AddressType string                     `json:"address_type"`
		Address     *string                    `json:"address"`
		RoutingTag  *string                    `json:"routing_tag"`
		Status      models.DepositWalletStatus `json:"status"`
		HistorySync struct {
			Status      models.DepositHistorySyncStatus `json:"status"`
			CompletedAt *time.Time                      `json:"completed_at"`
			Failure     *ExternalFailure                `json:"failure"`
		} `json:"history_sync"`
		AssetIDs  []uuid.UUID      `json:"asset_ids"`
		Failure   *ExternalFailure `json:"failure"`
		CreatedAt time.Time        `json:"created_at"`
		UpdatedAt time.Time        `json:"updated_at"`
	}{
		ID: record.ID, NetworkID: record.NetworkID, ExternalID: record.ExternalID,
		AddressType: addressType,
		Address:     record.Address, RoutingTag: record.RoutingTag, Status: record.Status,
		AssetIDs: record.AssetIDs, Failure: record.Failure,
		CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
		HistorySync: struct {
			Status      models.DepositHistorySyncStatus `json:"status"`
			CompletedAt *time.Time                      `json:"completed_at"`
			Failure     *ExternalFailure                `json:"failure"`
		}{
			Status: record.HistorySyncStatus, CompletedAt: record.HistorySyncCompletedAt,
			Failure: record.HistorySyncFailure,
		},
	})
}

func marshalWithdrawalRecord(record WithdrawalRecord) ([]byte, error) {
	effectiveStatus := record.EffectiveStatus
	if effectiveStatus == "" {
		effectiveStatus = string(record.Status)
	}
	lastSettledStatus := record.LastSettledStatus
	if lastSettledStatus == "" {
		lastSettledStatus = record.Status
	}
	return json.Marshal(struct {
		ID          uuid.UUID          `json:"id"`
		NetworkID   uuid.UUID          `json:"network_id"`
		AssetID     uuid.UUID          `json:"asset_id"`
		Source      string             `json:"source"`
		Amount      ledger.ExactAmount `json:"amount"`
		Destination struct {
			Address string  `json:"address"`
			Type    string  `json:"type"`
			Tag     *int64  `json:"tag"`
			Memo    *string `json:"memo"`
		} `json:"destination"`
		FeePolicy          string                          `json:"fee_policy"`
		ExternalID         *string                         `json:"external_id"`
		Status             string                          `json:"status"`
		LastSettledStatus  models.WithdrawalStatus         `json:"last_settled_status"`
		WaitingReason      *models.WithdrawalWaitingReason `json:"waiting_reason"`
		ChainTransactionID *uuid.UUID                      `json:"chain_transaction_id"`
		TxHash             *string                         `json:"tx_hash"`
		Failure            *ExternalFailure                `json:"failure"`
		Transaction        *ExternalTransactionRecord      `json:"transaction"`
		CompletedAt        *time.Time                      `json:"completed_at"`
		CreatedAt          time.Time                       `json:"created_at"`
		UpdatedAt          time.Time                       `json:"updated_at"`
	}{
		ID: record.ID, NetworkID: record.NetworkID, AssetID: record.AssetID,
		Source: record.Source, Amount: record.Amount,
		Destination: struct {
			Address string  `json:"address"`
			Type    string  `json:"type"`
			Tag     *int64  `json:"tag"`
			Memo    *string `json:"memo"`
		}{
			Address: record.DestinationAddress, Type: record.DestinationType,
			Tag: record.DestinationTag, Memo: record.DestinationMemo,
		},
		FeePolicy: record.FeePolicy, ExternalID: record.ExternalID, Status: effectiveStatus,
		LastSettledStatus:  lastSettledStatus,
		WaitingReason:      record.WaitingReason,
		ChainTransactionID: record.ChainTransactionID, TxHash: record.TxHash,
		Failure: record.Failure, Transaction: record.Transaction, CompletedAt: record.CompletedAt,
		CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
	})
}

func hydrateDepositFailures(records []DepositWalletRecord) {
	for i := range records {
		records[i].Failure = externalFailure(
			records[i].FailureCode, records[i].FailureMessage, records[i].FailureRetryable,
		)
		records[i].HistorySyncFailure = externalFailure(
			records[i].HistorySyncFailureCode,
			records[i].HistorySyncFailureMessage,
			records[i].HistorySyncFailureRetryable,
		)
	}
}

func hydrateWithdrawalFailure(record *WithdrawalRecord) {
	if record == nil {
		return
	}
	record.Failure = externalFailure(record.FailureCode, record.FailureMessage, record.FailureRetryable)
}

func externalFailure(code, message *string, retryable *bool) *ExternalFailure {
	if code == nil || message == nil || retryable == nil {
		return nil
	}
	return &ExternalFailure{Code: *code, Message: *message, Retryable: *retryable}
}

func externalTransactionQuery(db *gorm.DB) *gorm.DB {
	return db.Table("chain_transactions AS chain_tx").Select(`
		chain_tx.id,
		chain_tx.blockchain_id AS network_id,
		chain_tx.tx_hash,
		COALESCE((
			SELECT string_agg(role_visibility.role::text, ',' ORDER BY
				CASE role_visibility.role
					WHEN 'deposit' THEN 1
					WHEN 'withdrawal' THEN 2
					WHEN 'sweep' THEN 3
					WHEN 'manual' THEN 4
					ELSE 5
				END)
			FROM project_chain_transaction_roles AS role_visibility
			WHERE role_visibility.chain_transaction_id = chain_tx.id
			  AND role_visibility.blockchain_id = chain_tx.blockchain_id
		), '') AS sources_csv,
		chain_tx.inclusion_position,
		chain_tx.inclusion_block_hash,
		chain_tx.state,
		chain_tx.confirmation_mode,
		chain_tx.effective_policy_id,
		chain_tx.effective_policy_version,
		chain_tx.required_confirmation_count,
		chain_tx.target_phase,
		chain_tx.current_confirmation_count,
		chain_tx.remaining_confirmation_count,
		chain_tx.progress_percent,
		chain_tx.required_position,
		chain_tx.processed_position,
		chain_tx.current_phase,
		chain_tx.confirmation_calculated_at,
		chain_tx.scanner_stale,
		chain_tx.scanner_lag,
		chain_tx.fee,
		chain_tx.raw_fee,
		chain_tx.sender_address,
		chain_tx.recipient_address,
		chain_tx.confirmed_at,
		chain_tx.reverted_at,
		chain_tx.created_at,
		chain_tx.updated_at
	`)
}

func (record *ExternalTransactionRecord) hydrateSources() error {
	if record == nil || record.SourcesCSV == "" {
		return errors.New("transaction visibility has no role")
	}
	parts := strings.Split(record.SourcesCSV, ",")
	record.Sources = make([]models.ProjectTransactionSource, 0, len(parts))
	for _, part := range parts {
		source := models.ProjectTransactionSource(part)
		if !source.Valid() {
			return fmt.Errorf("transaction visibility has invalid role %q", part)
		}
		record.Sources = append(record.Sources, source)
	}
	return nil
}

func (s *SQLExternalAPIStore) listDepositWalletsUnpaginated(ctx context.Context, id uuid.UUID) ([]DepositWalletRecord, error) {
	var records []DepositWalletRecord
	if err := s.db.WithContext(ctx).Table("deposit_wallets AS wallet").
		Select(`
			wallet.id, wallet.blockchain_id AS network_id,
			wallet.wallet_id, wallet.external_id, wallet.requested_address_type,
			wallet.address, wallet.actual_address_type,
			wallet.routing_tag::text AS routing_tag, wallet.status,
			wallet.history_sync_status, wallet.history_sync_failure_code,
			wallet.history_sync_failure_message, wallet.history_sync_failure_retryable,
			wallet.history_sync_completed_at, wallet.failure_code,
			wallet.failure_message, wallet.failure_retryable,
			wallet.created_at, wallet.updated_at
		`).Where("wallet.id = ?", id).
		Limit(1).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("get deposit wallet: %w", err)
	}
	if err := s.loadDepositAssetIDs(ctx, records); err != nil {
		return nil, err
	}
	hydrateDepositFailures(records)
	return records, nil
}

func (s *SQLExternalAPIStore) loadDepositAssetIDs(ctx context.Context, records []DepositWalletRecord) error {
	if len(records) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(records))
	index := make(map[uuid.UUID]int, len(records))
	for i := range records {
		ids[i] = records[i].ID
		index[records[i].ID] = i
		records[i].AssetIDs = []uuid.UUID{}
	}
	type assetRow struct {
		DepositWalletID uuid.UUID
		ChainAssetID    uuid.UUID
	}
	var rows []assetRow
	if err := s.db.WithContext(ctx).Table("deposit_wallet_requested_assets AS requested").
		Select("requested.deposit_wallet_id, requested.chain_asset_id").
		Joins("JOIN deposit_wallets AS wallet ON wallet.id = requested.deposit_wallet_id").
		Where("requested.deposit_wallet_id IN ?", ids).
		Order("requested.deposit_wallet_id, requested.chain_asset_id").Scan(&rows).Error; err != nil {
		return fmt.Errorf("load deposit wallet requested assets: %w", err)
	}
	for _, row := range rows {
		i, ok := index[row.DepositWalletID]
		if ok {
			records[i].AssetIDs = append(records[i].AssetIDs, row.ChainAssetID)
		}
	}
	return nil
}

func isConstraint(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation && pgErr.ConstraintName == constraint
}

func classifyExternalWriteError(err error) error {
	if err == nil || errors.Is(err, ErrExternalAPINotFound) || errors.Is(err, ErrExternalAPIInvalid) ||
		errors.Is(err, ErrIdempotencyConflict) || errors.Is(err, ErrIdempotencyInProgress) ||
		errors.Is(err, ErrAssetUnavailable) || errors.Is(err, ErrAmountPrecision) || errors.Is(err, ErrAmountBelowDust) {
		return err
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
		return fmt.Errorf("%w: %s", ErrExternalAPIConflict, pgErr.ConstraintName)
	}
	return err
}
