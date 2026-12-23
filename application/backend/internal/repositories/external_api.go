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

	"github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/txsize"
	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/withdrawaldestination"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrExternalAPINotFound = errors.New("external API resource not found")
	ErrExternalAPIConflict = errors.New("external API resource conflict")
	ErrExternalAPIInvalid  = errors.New("invalid external API request")
	ErrIdempotencyConflict = errors.New("idempotency key was used for a different request")
	ErrAssetUnavailable    = errors.New("asset capability is unavailable")
	ErrAmountPrecision     = errors.New("amount precision is unsupported by asset")
	// A Bitcoin payout below its destination script's dust limit: no node relays such an output.
	ErrAmountBelowDust = errors.New("amount is below the destination's dust limit")
	// An active asset whose withdraw capability is off, by its row or its network's payout lane.
	ErrWithdrawalsOff = fmt.Errorf("%w: payouts of this asset are off", ErrAssetUnavailable)
	// A payout already holds this external_id with another asset, amount, destination or fee policy.
	ErrWithdrawalExternalIDConflict = fmt.Errorf("%w: external_id was already used for another payout",
		ErrExternalAPIConflict)
	// A code that names no network or asset this install runs.
	ErrUnknownCode = fmt.Errorf("%w: unknown code", ErrExternalAPIInvalid)
	// The install cannot do the call now: its network does not run here, or a recovery is open; retry later.
	ErrServiceUnavailable = errors.New("service unavailable")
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
	db                       *gorm.DB
	enabledNetworkIDs        []uuid.UUID
	depositAddresses         map[uuid.UUID]DepositAddressSource
	runtimeAssetCapabilities map[runtimeAssetCapabilityKey]RuntimeAssetCapability
	// What prices a payout for the install's approval limits; nil prices nothing.
	usdPrice USDPrice
}

// How a network this process runs issues a customer address: its one address type, and Create, which reserves the
// next derivation index, derives its address and writes its wallets row, all on tx.
type DepositAddressSource struct {
	AddressType string
	Create      func(ctx context.Context, tx *gorm.DB, walletID uuid.UUID) (string, error)
}

// Process-local: a stored asset cannot advertise a workflow this process did not compose.
type RuntimeAssetCapability struct {
	NetworkID         uuid.UUID
	Standard          models.AssetStandard
	DepositEnabled    bool
	WithdrawalEnabled bool
	SweepEnabled      bool
	// Asked at each listing: the lane's policies and its network's auto sweep change while it runs.
	SweepAssetKeys func() []string
}

// An empty set means no asset, never all of them.
func (c RuntimeAssetCapability) sweepsAsset(assetKey string) bool {
	return c.SweepAssetKeys != nil && slices.Contains(c.SweepAssetKeys(), assetKey)
}

type runtimeAssetCapabilityKey struct {
	networkID uuid.UUID
	standard  models.AssetStandard
}

func NewExternalAPIStore(blockchains *SQLBlockchainRepository, enabledNetworkIDs []uuid.UUID, depositAddresses map[uuid.UUID]DepositAddressSource, runtimeAssetCapabilities []RuntimeAssetCapability) (*SQLExternalAPIStore, error) {
	if blockchains == nil || blockchains.db == nil {
		return nil, errors.New("external API store requires SQL blockchain repository")
	}
	return NewSQLExternalAPIStore(blockchains.db, enabledNetworkIDs, depositAddresses, runtimeAssetCapabilities)
}

func NewSQLExternalAPIStore(db *gorm.DB, enabledNetworkIDs []uuid.UUID, depositAddresses map[uuid.UUID]DepositAddressSource, runtimeAssetCapabilities []RuntimeAssetCapability) (*SQLExternalAPIStore, error) {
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
	sources := make(map[uuid.UUID]DepositAddressSource, len(depositAddresses))
	for networkID, source := range depositAddresses {
		source.AddressType = strings.TrimSpace(source.AddressType)
		if networkID == uuid.Nil || source.AddressType == "" || source.Create == nil {
			return nil, errors.New("deposit address source is invalid")
		}
		if _, ok := enabledSet[networkID]; !ok {
			return nil, fmt.Errorf("deposit address source references disabled network %s", networkID)
		}
		sources[networkID] = source
	}
	assetCapabilities := make(map[runtimeAssetCapabilityKey]RuntimeAssetCapability, len(runtimeAssetCapabilities))
	for _, capability := range runtimeAssetCapabilities {
		if capability.NetworkID == uuid.Nil || !capability.Standard.Valid() {
			return nil, errors.New("runtime asset capability is invalid")
		}
		if _, ok := enabledSet[capability.NetworkID]; !ok {
			return nil, fmt.Errorf("runtime asset capability references disabled network %s", capability.NetworkID)
		}
		key := runtimeAssetCapabilityKey{networkID: capability.NetworkID, standard: capability.Standard}
		if _, duplicate := assetCapabilities[key]; duplicate {
			return nil, fmt.Errorf("duplicate runtime asset capability for network %s standard %s", capability.NetworkID, capability.Standard)
		}
		assetCapabilities[key] = capability
	}
	return &SQLExternalAPIStore{
		db: db, enabledNetworkIDs: enabled, depositAddresses: sources,
		runtimeAssetCapabilities: assetCapabilities,
	}, nil
}

// Prices each payout for the install's approval limits: rates.FreshUSDPrices under the install's rate policy.
func (s *SQLExternalAPIStore) PriceWith(price USDPrice) *SQLExternalAPIStore {
	s.usdPrice = price
	return s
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
	// As stored, or in any case on an EVM network.
	Address string
	Cursor  *PageCursor
	Limit   int
}

type TransactionListQuery struct {
	WalletID *uuid.UUID
	// A customer's reference: the transactions of each address it names, on NetworkID's alone when that is set.
	ExternalID string
	NetworkID  *uuid.UUID
	AssetID    *uuid.UUID
	// The status the API shows: pending (detected or confirming), confirmed or reverted.
	Status string
	// One of TransactionTypes.
	Type        string
	TxHash      string
	CreatedFrom *time.Time
	CreatedTo   *time.Time
	Cursor      *PageCursor
	Limit       int
}

// A transaction's types, in the order the API lists them: it paid a customer (transaction.* events announce it), it is
// a payout's, or a sweep's or a gas top-up's.
var TransactionTypes = []string{"payment", "payout", "sweep"}

// The chain states each status the API shows stands for.
var transactionStatusStates = map[string][]models.ChainTransactionState{
	"pending":   {models.ChainTransactionStateDetected, models.ChainTransactionStateConfirming},
	"confirmed": {models.ChainTransactionStateConfirmed},
	"reverted":  {models.ChainTransactionStateReverted},
}

// The status the API shows for a chain state: detected and confirming are both pending.
func TransactionStatus(state models.ChainTransactionState) string {
	for status, states := range transactionStatusStates {
		if slices.Contains(states, state) {
			return status
		}
	}
	return string(state)
}

// A page of payouts, the newest first; Status is the status the API shows, reorged included.
type WithdrawalListQuery struct {
	ExternalID  string
	Status      string
	NetworkID   *uuid.UUID
	AssetID     *uuid.UUID
	CreatedFrom *time.Time
	CreatedTo   *time.Time
	Cursor      *PageCursor
	Limit       int
}

type ExternalNetworkRecord struct {
	ID   uuid.UUID
	Code string
	// evm, tron, bitcoin, solana or xrpl.
	Family string `gorm:"-"`
	// The type of every customer address this install issues on the network.
	AddressType string `gorm:"-"`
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
	Code            string
	Network         string
	NetworkID       uuid.UUID
	AssetKey        string
	Standard        models.AssetStandard
	Decimals        *int
	Identity        json.RawMessage
	Name            string
	Symbol          string
	LogoURL         *string
	State           models.ChainAssetLifecycleState
	DepositEnabled  bool
	WithdrawEnabled bool
	SweepEnabled    bool
	CreatedAt       time.Time
}

type DepositWalletRecord struct {
	ID        uuid.UUID
	NetworkID uuid.UUID
	// The code of NetworkID.
	Network    string
	ExternalID string
	Address    string
	// The codes of the assets the address accepts now (deposit_wallet_accepted_assets).
	Assets    []string `gorm:"-"`
	CreatedAt time.Time
}

// Ledger-wide on purpose: no hold names a deposit wallet, so a per-wallet split would be wrong.
type ExternalLedgerBalanceRecord struct {
	NetworkID    uuid.UUID
	ChainAssetID uuid.UUID
	// The codes of NetworkID and ChainAssetID.
	Network   string
	Asset     string
	Confirmed ledger.ExactAmount
	Held      ledger.ExactAmount
	Available ledger.ExactAmount
	Spendable bool
}

// A failed payout is final: a new payout is the retry, so nothing says whether this one may be retried.
type ExternalFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Net across the ledger's custody: positive credits, negative debits; an internal sweep nets to zero. Asset is the
// asset's code; USDRate the asset's USD reference rate kept at the transaction's confirmation, nil without one.
type ExternalTransactionAmountRecord struct {
	ChainTransactionID uuid.UUID           `gorm:"column:chain_transaction_id"`
	ChainAssetID       uuid.UUID           `gorm:"column:chain_asset_id"`
	Asset              string              `gorm:"column:asset"`
	Amount             ledger.ExactAmount  `gorm:"column:amount"`
	USDRate            *ledger.ExactAmount `gorm:"column:usd_rate"`
}

// What one customer address received in one asset.
type ExternalTransactionCreditRecord struct {
	WalletID   uuid.UUID
	ExternalID string
	ExternalTransactionAmountRecord
}

type ExternalTransactionRecord struct {
	ID        uuid.UUID
	NetworkID uuid.UUID
	// The code of NetworkID.
	Network string
	TxHash  string
	Amounts []ExternalTransactionAmountRecord `gorm:"-"`
	Credits []ExternalTransactionCreditRecord `gorm:"-"`
	// TransactionTypes it is, in their order.
	Types    []string `gorm:"-"`
	RolesCSV string   `gorm:"column:roles_csv" json:"-"`
	// A transaction.* event named a credit of it.
	Announced                 bool `json:"-"`
	InclusionPosition         *int64
	InclusionBlockHash        *string
	State                     models.ChainTransactionState
	RequiredConfirmationCount *int64
	CurrentConfirmationCount  *int64
	Fee                       *ledger.ExactAmount
	SenderAddress             *string
	ConfirmedAt               *time.Time
	RevertedAt                *time.Time
	CreatedAt                 time.Time
	UpdatedAt                 time.Time
}

type WithdrawalRecord struct {
	ID        uuid.UUID
	NetworkID uuid.UUID
	// The codes of NetworkID and AssetID, as listNetworks and listAssets name them.
	Network            string
	AssetID            uuid.UUID
	Asset              string
	Amount             ledger.ExactAmount
	DestinationAddress string
	DestinationTag     *int64
	FeePolicy          string
	RequestedBy        string
	ExternalID         *string
	Status             models.WithdrawalStatus
	EffectiveStatus    string
	ApprovalReason     *string
	ChainTransactionID *uuid.UUID
	TxHash             *string
	FailureCode        *string          `json:"-"`
	FailureMessage     *string          `json:"-"`
	Failure            *ExternalFailure `gorm:"-"`
	WaitingReason      *models.WithdrawalWaitingReason
	CompletedAt        *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
	Transaction        *ExternalTransactionRecord `gorm:"-"`
}

// Capability is rechecked in CreateQueuedWithdrawal, so a replay canonicalizes after a network is disabled.
type WithdrawalDestinationDescriptor struct {
	NetworkID     uuid.UUID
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
	NetworkID  uuid.UUID
	ExternalID string
	// The assets credited at the address; none with AllAssets: every asset the network takes deposits in, then and
	// later.
	AssetIDs    []uuid.UUID
	AllAssets   bool
	RequestedBy string
}

// The destination's type is the asset's own (withdrawaldestination.DestinationTypeFor), never the caller's.
type CreateWithdrawalParams struct {
	AssetID            uuid.UUID
	Amount             ledger.ExactAmount
	DestinationAddress string
	DestinationTag     *int64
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
		records[i].AddressType = s.depositAddresses[records[i].ID].AddressType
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
			Err: ErrUnknownCode}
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
			asset.state,
			asset.deposit_enabled,
			asset.withdraw_enabled,
			asset.created_at
		`).
		Joins("JOIN coins AS coin ON coin.id = asset.coin_id").
		Joins("JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Where("chain.is_active AND asset.blockchain_id IN ?", s.enabledNetworkIDs)
	if query.NetworkID != nil {
		dbQuery = dbQuery.Where("asset.blockchain_id = ?", *query.NetworkID)
	}
	if query.Code != "" {
		dbQuery = dbQuery.Where("lower(coin.code) = lower(?)", query.Code)
	}
	if query.State != nil {
		dbQuery = dbQuery.Where("asset.state = ?", *query.State)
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
		// A missing capability is all false: it fails closed.
		records[i].DepositEnabled = records[i].DepositEnabled && capability.DepositEnabled
		records[i].WithdrawEnabled = records[i].WithdrawEnabled && capability.WithdrawalEnabled
		// The lane's live keys: an active asset's enabled policy row, or a family's own (Bitcoin's native).
		records[i].SweepEnabled = records[i].State == models.ChainAssetStateActive && capability.SweepEnabled &&
			capability.sweepsAsset(records[i].AssetKey)
	}
	return records, nil
}

func (s *SQLExternalAPIStore) ListDepositWallets(ctx context.Context, query DepositWalletListQuery) ([]DepositWalletRecord, error) {
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	if err := refuseUnknownFilters(ctx, s.db, idFilter{"network", "blockchains", "network", query.NetworkID}); err != nil {
		return nil, err
	}

	dbQuery := depositWalletQuery(s.db.WithContext(ctx))
	if query.NetworkID != nil {
		dbQuery = dbQuery.Where("wallet.blockchain_id = ?", *query.NetworkID)
	}
	if query.ExternalID != "" {
		dbQuery = dbQuery.Where("wallet.external_id = ?", query.ExternalID)
	}
	if query.Address != "" {
		dbQuery = dbQuery.Where("lower(wallet.address) = lower(?)", query.Address)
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
	if query.Address != "" {
		// Only an EVM address is the same in another case.
		records = slices.DeleteFunc(records, func(record DepositWalletRecord) bool {
			return record.Address != query.Address && chainFamily(record.Network) != evmFamily
		})
	}
	if err := loadDepositAssets(s.db.WithContext(ctx), records); err != nil {
		return nil, err
	}
	return records, nil
}

// A wallet is a customer address once it has one: a row from before creation answered with it is none.
func depositWalletQuery(db *gorm.DB) *gorm.DB {
	return db.Table("deposit_wallets AS wallet").
		Select("wallet.id, wallet.blockchain_id AS network_id, chain.code AS network, wallet.external_id, " +
			"wallet.address, wallet.created_at").
		Joins("JOIN blockchains AS blockchain ON blockchain.id = wallet.blockchain_id").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Where("wallet.address IS NOT NULL")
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

// Lists every asset a customer address accepts, so a merchant sees a zero rather than a missing row.
func (s *SQLExternalAPIStore) GetLedgerBalances(
	ctx context.Context,
	networkID uuid.UUID,
) ([]ExternalLedgerBalanceRecord, error) {
	return LedgerBalances(ctx, s.db, networkID)
}

// Every network this install runs, each as GetLedgerBalances lists it, networks in id order.
func (s *SQLExternalAPIStore) GetAllLedgerBalances(ctx context.Context) ([]ExternalLedgerBalanceRecord, error) {
	networks := slices.Clone(s.enabledNetworkIDs)
	slices.SortFunc(networks, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	records := make([]ExternalLedgerBalanceRecord, 0)
	for _, networkID := range networks {
		balances, err := LedgerBalances(ctx, s.db, networkID)
		if err != nil {
			return nil, err
		}
		records = append(records, balances...)
	}
	return records, nil
}

// The merchant's balances; the treasury page reads the same figures.
func LedgerBalances(ctx context.Context, db *gorm.DB, networkID uuid.UUID) ([]ExternalLedgerBalanceRecord, error) {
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

	var records []ExternalLedgerBalanceRecord
	if err := db.WithContext(ctx).Raw(`
		WITH canonical_network_health AS (
			-- The payout reservation guard's own scanner rule, for every family.
			SELECT network.id AS blockchain_id, public.canonical_checkpoint_admits_spend(network.id) AS healthy
			  FROM (SELECT ?::uuid AS id) AS network
		),
		balance_assets AS (
			SELECT requested.chain_asset_id
			  FROM deposit_wallet_requested_assets requested
			 WHERE requested.blockchain_id = ?
			UNION
			-- deposit_wallet_accepted_assets' all-assets arm, once per asset rather than once per address.
			SELECT asset.id
			  FROM chain_assets asset
			 WHERE asset.blockchain_id = ? AND asset.state = 'active' AND asset.deposit_enabled
			   AND EXISTS (SELECT 1 FROM deposit_wallets deposit
			                WHERE deposit.blockchain_id = asset.blockchain_id AND deposit.accepts_all_assets)
			UNION
			SELECT account.chain_asset_id
			  FROM ledger_accounts account
			 WHERE account.blockchain_id = ?
		),
		posting_totals AS (
			SELECT balance.ledger_account_id, balance.posted AS confirmed
			  FROM ledger_account_balances balance
			  JOIN ledger_accounts posted_account ON posted_account.id = balance.ledger_account_id
			 WHERE posted_account.blockchain_id = ?
		),
		active_hold_totals AS (
			SELECT hold.ledger_account_id,
			       SUM(hold.amount) AS held
			  FROM active_ledger_holds hold
			 WHERE hold.blockchain_id = ?
			 GROUP BY hold.ledger_account_id
		),
		unresolved_reorg_fences AS (
			SELECT DISTINCT fence.ledger_account_id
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
		       (SELECT chain.code FROM blockchains AS blockchain JOIN chains AS chain ON chain.id = blockchain.chain_id
		         WHERE blockchain.id = canonical_network_health.blockchain_id) AS network,
		       coin.code AS asset,
		       COALESCE(posting_totals.confirmed, 0) AS confirmed,
		       COALESCE(active_hold_totals.held, 0) AS held,
		       CASE
			           WHEN canonical_network_health.healthy IS NOT TRUE OR
			                account.status IS DISTINCT FROM 'active' OR
			                (payable.headroom < 0) IS NOT FALSE OR
		                unresolved_reorg_fences.ledger_account_id IS NOT NULL OR
		                claim.refused
		           THEN 0
		           ELSE payable.headroom
		       END AS available,
		       NOT (
			           canonical_network_health.healthy IS NOT TRUE OR
			           account.status IS DISTINCT FROM 'active' OR
			           (payable.headroom < 0) IS NOT FALSE OR
		           unresolved_reorg_fences.ledger_account_id IS NOT NULL OR
		           claim.refused
		       ) AS spendable
		  FROM balance_assets
		 CROSS JOIN canonical_network_health
		  LEFT JOIN ledger_accounts account
		    ON account.blockchain_id = ?
		   AND account.chain_asset_id = balance_assets.chain_asset_id
		  LEFT JOIN posting_totals
		    ON posting_totals.ledger_account_id = account.id
		  LEFT JOIN active_hold_totals
		    ON active_hold_totals.ledger_account_id = account.id
		  LEFT JOIN unresolved_reorg_fences
		    ON unresolved_reorg_fences.ledger_account_id = account.id
		  LEFT JOIN chain_assets AS asset
		    ON asset.id = balance_assets.chain_asset_id
		  LEFT JOIN coins AS coin
		    ON coin.id = asset.coin_id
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
		networkID, networkID, networkID, networkID, networkID,
		networkID, networkID, networkID, networkID, networkID,
	).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("get ledger balances: %w", err)
	}
	if records == nil {
		records = make([]ExternalLedgerBalanceRecord, 0)
	}
	return records, nil
}

func (s *SQLExternalAPIStore) ListTransactions(ctx context.Context, query TransactionListQuery) ([]ExternalTransactionRecord, error) {
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	states, known := transactionStatusStates[query.Status]
	if query.Status != "" && !known {
		return nil, fmt.Errorf("%w: invalid transaction status", ErrExternalAPIInvalid)
	}
	if query.Type != "" && !slices.Contains(TransactionTypes, query.Type) {
		return nil, fmt.Errorf("%w: invalid transaction type", ErrExternalAPIInvalid)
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

	// A payout's and a sweep's type is its role, asked with the role every listed transaction holds; before the dearer
	// filters, as a join (no OFFSET 0) it came after them.
	role := map[string]models.LedgerTransactionSource{
		"payout": models.LedgerTransactionSourceWithdrawal, "sweep": models.LedgerTransactionSourceSweep,
	}[query.Type]
	dbQuery := externalTransactionQuery(s.db.WithContext(ctx)).
		Where(`EXISTS (
			SELECT 1
			FROM ledger_chain_transaction_roles AS ledger_visibility
			WHERE ledger_visibility.chain_transaction_id = chain_tx.id
			  AND ledger_visibility.blockchain_id = chain_tx.blockchain_id
			  AND ? IN ('', ledger_visibility.role)
			OFFSET 0)`, role)
	if query.NetworkID != nil {
		dbQuery = dbQuery.Where("chain_tx.blockchain_id = ?", *query.NetworkID)
	}
	for _, filter := range []struct {
		moves string
		id    any
		set   bool
	}{
		{"filtered_effect.wallet_id = ANY (ARRAY(SELECT wallet_id FROM deposit_wallets WHERE id = ?))",
			query.WalletID, query.WalletID != nil},
		{"filtered_effect.wallet_id = ANY (ARRAY(SELECT wallet_id FROM deposit_wallets WHERE external_id = ?))",
			query.ExternalID, query.ExternalID != ""},
		{"filtered_effect.chain_asset_id = ?", query.AssetID, query.AssetID != nil},
	} {
		if !filter.set {
			continue
		}
		condition, err := s.transactionsWhoseEffects(ctx, filter.moves, filter.id)
		if err != nil {
			return nil, err
		}
		dbQuery = dbQuery.Where(condition, filter.id)
	}
	if states != nil {
		dbQuery = dbQuery.Where("chain_tx.state IN ?", states)
	}
	if query.TxHash != "" {
		// As sent, or in rippled's spelling, which XRPL rows store: the query names no network.
		spellings := []string{query.TxHash}
		if xrpl, err := chainhash.Transaction(chainhash.XRPL, query.TxHash); err == nil {
			spellings = append(spellings, xrpl)
		}
		dbQuery = dbQuery.Where("chain_tx.tx_hash IN ?", spellings)
	}
	if query.Type == "payment" {
		// hydrateTypes' rule: one transaction.* events announced, or one whose credits (loadTransactionAmounts' first arm
		// and own-spend rule) name a customer, which its confirmation announces.
		dbQuery = dbQuery.Where(`(` + announcedTransaction + ` OR EXISTS (
			SELECT 1
			  FROM (SELECT event.id, event.blockchain_id FROM chain_events event
			         WHERE event.chain_transaction_id = chain_tx.id AND event.status <> 'orphaned'
			        OFFSET 0) AS event
			 CROSS JOIN LATERAL (
			       SELECT effect.blockchain_id, effect.chain_asset_id, effect.amount, effect.wallet_id, effect.kind
			         FROM chain_effects effect
			        WHERE effect.event_id = event.id
			       OFFSET 0) AS effect
			 CROSS JOIN LATERAL (
			       SELECT wallet.id, wallet.blockchain_id, wallet.status
			         FROM deposit_wallets wallet
			        WHERE wallet.wallet_id = effect.wallet_id
			       OFFSET 0) AS wallet
			 WHERE effect.blockchain_id = event.blockchain_id
			   AND wallet.blockchain_id = effect.blockchain_id
			   AND wallet.status = 'active'
			   AND effect.kind <> 'fee'
			 GROUP BY wallet.id, effect.chain_asset_id
			HAVING SUM(effect.amount) > 0 AND NOT ` + sqlfrag.OwnSpend("chain_tx", "effect.chain_asset_id") + `))`)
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
		pointers = append(pointers, &records[index])
	}
	if err := s.loadTransactionAmounts(ctx, pointers); err != nil {
		return nil, fmt.Errorf("list external transactions: %w", err)
	}
	return records, nil
}

// Up to this many, a customer's or an asset's transactions are read from its own effects; past it, the list's newest
// transactions fill a page sooner.
const fewEffects = 10_000

// The condition that a listed transaction holds an effect the filter picks. Asked of each transaction, a filter that
// picks less than a page has every transaction of the install read. Either way each event and effect is read by its key
// alone (OFFSET 0): on stale statistics a join read a network's every event or an asset's whole history per transaction.
func (s *SQLExternalAPIStore) transactionsWhoseEffects(ctx context.Context, picks string, id any) (string, error) {
	var effects int
	if err := s.db.WithContext(ctx).Raw(`SELECT count(*) FROM (
			SELECT 1 FROM chain_effects AS filtered_effect WHERE `+picks+` LIMIT ?) AS picked`, id, fewEffects+1).
		Scan(&effects).Error; err != nil {
		return "", fmt.Errorf("count the effects a transaction filter picks: %w", err)
	}
	if effects <= fewEffects {
		return `chain_tx.id = ANY (ARRAY(
			SELECT filtered_event.chain_transaction_id
			  FROM (SELECT filtered_effect.event_id FROM chain_effects AS filtered_effect
			         WHERE ` + picks + `
			        OFFSET 0) AS filtered_effect
			 CROSS JOIN LATERAL (
			       SELECT filtered_event.chain_transaction_id FROM chain_events AS filtered_event
			        WHERE filtered_event.id = filtered_effect.event_id
			       OFFSET 0) AS filtered_event))`, nil
	}
	return `EXISTS (
			SELECT 1
			  FROM (SELECT filtered_event.id FROM chain_events AS filtered_event
			         WHERE filtered_event.chain_transaction_id = chain_tx.id
			        OFFSET 0) AS filtered_event
			 CROSS JOIN LATERAL (
			       SELECT filtered_effect.wallet_id, filtered_effect.chain_asset_id FROM chain_effects AS filtered_effect
			        WHERE filtered_effect.event_id = filtered_event.id
			       OFFSET 0) AS filtered_effect
			 WHERE ` + picks + `)`, nil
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
		ledger_movement AS (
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
			  -- An internal move's legs no wallet names, as the ledger posts them; the first arm has the rest.
			 CROSS JOIN LATERAL (` + sqlfrag.InternalMoveLeg("listed.id") + `) AS leg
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
			 WHERE effect.blockchain_id = event.blockchain_id
			   AND event.status <> 'orphaned'
			   AND effect.kind <> 'fee'
			   AND effect.wallet_id IS NULL
			   AND btrim(effect.address) IN (leg.source, leg.destination)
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
			 WHERE withdrawal.kind = 'payout'
			   AND withdrawal.status <> 'failed'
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
		       FROM ledger_movement
		      WHERE deposit_wallet_id IS NOT NULL
		      GROUP BY chain_transaction_id, deposit_wallet_id, external_id, chain_asset_id
		     HAVING SUM(amount) > 0
		)
		SELECT listed_row.*,
		       (SELECT coin.code FROM chain_assets AS asset JOIN coins AS coin ON coin.id = asset.coin_id
		         WHERE asset.id = listed_row.chain_asset_id) AS asset,
		       (SELECT stamp.usd_rate FROM transaction_usd_rates AS stamp
		         WHERE stamp.chain_transaction_id = listed_row.chain_transaction_id
		           AND stamp.chain_asset_id = listed_row.chain_asset_id) AS usd_rate
		  FROM (
		       SELECT 'moved' AS part, chain_transaction_id, chain_asset_id, SUM(amount) AS amount,
		              NULL::uuid AS wallet_id, NULL AS external_id
		         FROM ledger_movement
		        GROUP BY chain_transaction_id, chain_asset_id
		       UNION ALL
		       SELECT 'credited', chain_transaction_id, chain_asset_id, amount, deposit_wallet_id, external_id FROM credited
		       UNION ALL
		       SELECT 'own', paid.chain_transaction_id, paid.chain_asset_id, 0, NULL, NULL
		         FROM (SELECT DISTINCT chain_asset_id, chain_transaction_id FROM credited) AS paid
		         JOIN chain_transactions AS payment ON payment.id = paid.chain_transaction_id
		        WHERE `+sqlfrag.OwnSpend("payment", "paid.chain_asset_id")+`
		       ) AS listed_row
		 ORDER BY listed_row.chain_transaction_id, listed_row.wallet_id NULLS FIRST, listed_row.chain_asset_id
	`, arguments...).Scan(&rows).Error; err != nil {
		return fmt.Errorf("load external transaction amounts: %w", err)
	}
	own := make(map[[2]uuid.UUID]bool)
	for _, row := range rows {
		if row.Part == "own" {
			own[[2]uuid.UUID{row.ChainTransactionID, row.ChainAssetID}] = true
		}
	}
	// A rate is kept at each confirmation; one from an earlier confirmation says nothing of a pending transaction.
	confirmed := make(map[uuid.UUID]bool, len(records))
	for _, record := range records {
		confirmed[record.ID] = record.State == models.ChainTransactionStateConfirmed
	}
	byTransaction := make(map[uuid.UUID][]ExternalTransactionAmountRecord, len(records))
	creditsByTransaction := make(map[uuid.UUID][]ExternalTransactionCreditRecord, len(records))
	for _, row := range rows {
		if !confirmed[row.ChainTransactionID] {
			row.USDRate = nil
		}
		switch {
		case row.Part == "moved":
			byTransaction[row.ChainTransactionID] = append(byTransaction[row.ChainTransactionID],
				row.ExternalTransactionAmountRecord)
		case row.Part == "credited" && !own[[2]uuid.UUID{row.ChainTransactionID, row.ChainAssetID}]:
			creditsByTransaction[row.ChainTransactionID] = append(creditsByTransaction[row.ChainTransactionID],
				ExternalTransactionCreditRecord{
					WalletID: *row.WalletID, ExternalID: *row.ExternalID, ExternalTransactionAmountRecord: row.ExternalTransactionAmountRecord,
				})
		}
	}
	for _, record := range records {
		record.Amounts = byTransaction[record.ID]
		if record.Amounts == nil {
			record.Amounts = make([]ExternalTransactionAmountRecord, 0)
		}
		record.Credits = creditsByTransaction[record.ID]
		if record.Credits == nil {
			record.Credits = make([]ExternalTransactionCreditRecord, 0)
		}
		if err := record.hydrateTypes(); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLExternalAPIStore) GetTransaction(ctx context.Context, id uuid.UUID) (*ExternalTransactionRecord, error) {
	var record ExternalTransactionRecord
	result := externalTransactionQuery(s.db.WithContext(ctx)).
		Where(`chain_tx.id = ? AND EXISTS (
			SELECT 1
			FROM ledger_chain_transaction_roles AS ledger_visibility
			WHERE ledger_visibility.chain_transaction_id = chain_tx.id
			  AND ledger_visibility.blockchain_id = chain_tx.blockchain_id
		)`, id).
		Limit(1).Scan(&record)
	if result.Error != nil {
		return nil, fmt.Errorf("get external transaction: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, fmt.Errorf("%w: transaction", ErrExternalAPINotFound)
	}
	if err := s.loadTransactionAmounts(ctx, []*ExternalTransactionRecord{&record}); err != nil {
		return nil, fmt.Errorf("get external transaction: %w", err)
	}
	return &record, nil
}

// withdrawals.last_error of a claim handed back, its attempt refunded, because the network's node or scanner could not
// serve it, or a stop or the cycle's deadline cut its signing; the table withdrawal_refund_codes names each.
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
	  -- A treasury incident's transaction already paid it: failing or releasing it ends the wait.
	  OR NOT ` + sqlfrag.NoRepeatHold("withdrawal") + `
	  -- An operator turned its asset's payouts off: no lane claims it until they are on again or it is failed.
	  OR (withdrawal.kind <> 'sweep' AND NOT EXISTS (
	    SELECT 1 FROM chain_assets AS asset WHERE asset.id = withdrawal.chain_asset_id AND asset.withdraw_enabled))
	THEN 'needs_operator'
	WHEN EXISTS (SELECT 1 FROM withdrawals AS candidate WHERE candidate.id = withdrawal.id AND ` + outbound.AccountFrozen + `)
	THEN 'reorg_in_progress'
	-- An operator recovering the database after a restore, or holding payout sends: none goes out until it ends.
	WHEN (SELECT public.recovery_hold_open()) OR NOT ` + sqlfrag.NoPayoutSendHold + ` THEN 'network_unavailable'
	-- The scanner rule, and no step this long: nothing scans the network, such as one left out at startup.
	WHEN public.canonical_checkpoint_admits_spend(withdrawal.blockchain_id) IS NOT TRUE
	  OR NOT EXISTS (
	    SELECT 1 FROM chain_sync_checkpoints AS checkpoint
	     WHERE checkpoint.blockchain_id = withdrawal.blockchain_id
	       AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
	       AND checkpoint.last_successful_scan_at > clock_timestamp() - interval '10 minutes')
	THEN 'network_unavailable'
	WHEN EXISTS (SELECT 1 FROM evm_treasury_nonce_drifts AS drift WHERE drift.blockchain_id = withdrawal.blockchain_id)
	THEN 'treasury_nonce_drift'
	-- A Tron or EVM lane names it once per asset, the others on the payout.
	WHEN withdrawal.last_error = ANY(?::text[]) OR ` + sqlfrag.TreasuryShort("withdrawal") + `
	THEN 'treasury_underfunded'
	-- An EVM treasury sends one transaction at a time: another payout's, or a sweep's top-up.
	WHEN EXISTS (
	    SELECT 1 FROM active_address_lanes AS lane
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

// The payouts a merchant reads, as getPayout and listPayouts show them: never a sweep or a gas top-up.
func payoutsQuery(db *gorm.DB) *gorm.DB {
	return db.Table("withdrawals AS withdrawal").
		Select(`
			withdrawal.id,
			withdrawal.blockchain_id AS network_id,
			(SELECT chain.code FROM blockchains AS blockchain JOIN chains AS chain ON chain.id = blockchain.chain_id
			  WHERE blockchain.id = withdrawal.blockchain_id) AS network,
			withdrawal.chain_asset_id AS asset_id,
			(SELECT coin.code FROM chain_assets AS asset JOIN coins AS coin ON coin.id = asset.coin_id
			  WHERE asset.id = withdrawal.chain_asset_id) AS asset,
			withdrawal.amount,
			withdrawal.destination_address,
			withdrawal.destination_tag,
			withdrawal.fee_policy,
			withdrawal.requested_by,
			withdrawal.external_id,
			withdrawal.status,
			CASE WHEN `+openReorgCase+` THEN 'reorged' ELSE withdrawal.status END AS effective_status,
			withdrawal.approval_reason,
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
			`+withdrawalWaitingReason+` AS waiting_reason,
			withdrawal.completed_at,
			withdrawal.created_at,
			withdrawal.updated_at
		`, heldBackCodes, backPressureCodes).Where("withdrawal.kind = 'payout'")
}

// A reorganisation case of the payout (alias withdrawal) still open: the payout reads reorged meanwhile.
const openReorgCase = `EXISTS (
				SELECT 1
				  FROM outbound_canonical_reorg_cases reorg_case
				 WHERE reorg_case.withdrawal_id = withdrawal.id
				   AND reorg_case.blockchain_id = withdrawal.blockchain_id
				   AND reorg_case.chain_asset_id = withdrawal.chain_asset_id
				   AND reorg_case.status <> 'resolved')`

func (s *SQLExternalAPIStore) GetWithdrawal(ctx context.Context, id uuid.UUID) (*WithdrawalRecord, error) {
	var records []WithdrawalRecord
	if err := payoutsQuery(s.db.WithContext(ctx)).Where("withdrawal.id = ?", id).Limit(1).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("get withdrawal: %w", err)
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("%w: withdrawal", ErrExternalAPINotFound)
	}
	if err := s.completeWithdrawals(ctx, records); err != nil {
		return nil, err
	}
	return &records[0], nil
}

func (s *SQLExternalAPIStore) ListWithdrawals(ctx context.Context, query WithdrawalListQuery) ([]WithdrawalRecord, error) {
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	if err := refuseUnknownFilters(ctx, s.db,
		idFilter{"network", "blockchains", "network", query.NetworkID},
		idFilter{"asset", "chain_assets", "asset", query.AssetID},
	); err != nil {
		return nil, err
	}
	dbQuery := payoutsQuery(s.db.WithContext(ctx))
	if query.ExternalID != "" {
		dbQuery = dbQuery.Where("withdrawal.external_id = ?", query.ExternalID)
	}
	switch query.Status {
	case "":
	case "reorged":
		dbQuery = dbQuery.Where(openReorgCase)
	default:
		dbQuery = dbQuery.Where("withdrawal.status = ? AND NOT "+openReorgCase, query.Status)
	}
	if query.NetworkID != nil {
		dbQuery = dbQuery.Where("withdrawal.blockchain_id = ?", *query.NetworkID)
	}
	if query.AssetID != nil {
		dbQuery = dbQuery.Where("withdrawal.chain_asset_id = ?", *query.AssetID)
	}
	if query.CreatedFrom != nil {
		dbQuery = dbQuery.Where("withdrawal.created_at >= ?", *query.CreatedFrom)
	}
	if query.CreatedTo != nil {
		dbQuery = dbQuery.Where("withdrawal.created_at < ?", *query.CreatedTo)
	}
	if query.Cursor != nil {
		dbQuery = dbQuery.Where("(withdrawal.created_at, withdrawal.id) < (?, ?)", query.Cursor.CreatedAt, query.Cursor.ID)
	}
	var records []WithdrawalRecord
	if err := dbQuery.Order("withdrawal.created_at DESC, withdrawal.id DESC").Limit(query.Limit).
		Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("list withdrawals: %w", err)
	}
	if err := s.completeWithdrawals(ctx, records); err != nil {
		return nil, err
	}
	return records, nil
}

// Each payout's failure and its linked transaction, every transaction of the page read at once.
func (s *SQLExternalAPIStore) completeWithdrawals(ctx context.Context, records []WithdrawalRecord) error {
	linked := make([]uuid.UUID, 0, len(records))
	for index := range records {
		record := &records[index]
		if record.EffectiveStatus == "" {
			record.EffectiveStatus = string(record.Status)
		}
		hydrateWithdrawalFailure(record)
		if record.ChainTransactionID != nil {
			linked = append(linked, *record.ChainTransactionID)
		}
	}
	if len(linked) == 0 {
		return nil
	}
	var transactions []ExternalTransactionRecord
	if err := externalTransactionQuery(s.db.WithContext(ctx)).Where("chain_tx.id IN ?", linked).
		Scan(&transactions).Error; err != nil {
		return fmt.Errorf("load withdrawal transactions: %w", err)
	}
	byID := make(map[uuid.UUID]*ExternalTransactionRecord, len(transactions))
	pointers := make([]*ExternalTransactionRecord, 0, len(transactions))
	for index := range transactions {
		byID[transactions[index].ID] = &transactions[index]
		pointers = append(pointers, &transactions[index])
	}
	if err := s.loadTransactionAmounts(ctx, pointers); err != nil {
		return fmt.Errorf("load withdrawal transactions: %w", err)
	}
	for index := range records {
		if id := records[index].ChainTransactionID; id != nil {
			if records[index].Transaction = byID[*id]; records[index].Transaction == nil {
				return fmt.Errorf("load withdrawal transaction: %w: transaction", ErrExternalAPINotFound)
			}
		}
	}
	return nil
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
		Select("asset.blockchain_id AS network_id, chain.code AS chain_code, blockchain.network, "+
			"asset.standard AS asset_standard").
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

// claim.Key may be empty: the wallet's network and external_id replay a retry.
func (s *SQLExternalAPIStore) CreateDepositWallet(ctx context.Context, claim IdempotencyClaim, params CreateDepositWalletParams) (StoredCommandResponse, error) {
	if claim.Key != "" {
		if err := validateIdempotencyClaim(claim); err != nil {
			return StoredCommandResponse{}, err
		}
	}
	params.ExternalID = strings.TrimSpace(params.ExternalID)
	params.RequestedBy = strings.TrimSpace(params.RequestedBy)
	if params.NetworkID == uuid.Nil || params.ExternalID == "" || params.RequestedBy == "" {
		return StoredCommandResponse{}, fmt.Errorf("%w: wallet fields are required", ErrExternalAPIInvalid)
	}
	// Characters, as ck_deposit_wallets_external_id_length and the spec's maxLength count them.
	if utf8.RuneCountInString(params.ExternalID) > 255 || len(params.RequestedBy) > 255 {
		return StoredCommandResponse{}, fmt.Errorf("%w: wallet field exceeds maximum length", ErrExternalAPIInvalid)
	}
	if params.AllAssets != (len(params.AssetIDs) == 0) {
		return StoredCommandResponse{}, fmt.Errorf("%w: a wallet takes a list of assets or every asset", ErrExternalAPIInvalid)
	}
	assetIDs, err := uniqueUUIDs(params.AssetIDs)
	if err != nil {
		return StoredCommandResponse{}, err
	}
	params.AssetIDs = assetIDs

	response, err := s.createDepositWallet(ctx, claim, params)
	// A concurrent create took the external_id first and committed: once more, its wallet answers.
	if isConstraint(err, "uq_deposit_wallets_network_external") {
		response, err = s.createDepositWallet(ctx, claim, params)
	}
	if isConstraint(err, "uq_idempotency_keys_key") {
		return s.replayIdempotency(ctx, claim)
	}
	return response, classifyExternalWriteError(err)
}

// One transaction: the index, the address, the wallet, its assets and the answer commit together, so an address is
// answered only once the scanner's tracked set holds it.
func (s *SQLExternalAPIStore) createDepositWallet(ctx context.Context, claim IdempotencyClaim, params CreateDepositWalletParams) (StoredCommandResponse, error) {
	var response StoredCommandResponse
	keyed := claim.Key != ""
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if keyed {
			if replay, found, err := loadIdempotency(tx, claim, true); err != nil {
				return err
			} else if found {
				response = replay
				return nil
			}
		}
		if replay, found, err := loadWalletReference(tx, params); err != nil {
			return err
		} else if found {
			response = replay
			if !keyed {
				return nil
			}
			// The presenting key keeps this answer, so it refuses another body as any used key does.
			if err := createProcessingClaim(tx, claim); err != nil {
				return err
			}
			return completeClaim(tx, claim, replay)
		}
		source, err := s.depositAddressSource(tx, params.NetworkID)
		if err != nil {
			return err
		}
		if err := checkDepositAssets(tx, params.NetworkID, params.AssetIDs, s.runtimeAssetCapabilities); err != nil {
			return err
		}
		// A restored database could hand out again an index it issued after its point.
		var held bool
		if err := tx.Raw(`SELECT public.recovery_hold_open()`).Scan(&held).Error; err != nil {
			return err
		}
		if held {
			return fmt.Errorf("%w: a point-in-time recovery is open, so no address is issued until it is accepted",
				ErrServiceUnavailable)
		}
		// Nothing scans a halted network, and starting it over forgets its customer addresses.
		var halts []string
		if err := tx.Raw(`SELECT halt_reason FROM chain_sync_checkpoints
			WHERE blockchain_id = ? AND halted_at IS NOT NULL`, params.NetworkID).Scan(&halts).Error; err != nil {
			return err
		}
		if len(halts) > 0 {
			return &ConflictError{Code: "network_halted", Message: "the network is halted (" + halts[0] + "), so a " +
				"payment to a new address would not be credited; ask the operator, whose console names the halt"}
		}
		if keyed {
			if err := createProcessingClaim(tx, claim); err != nil {
				return err
			}
		}

		// Database time: a host clock ahead would drag the address's later events to it.
		now, err := dbclock.Transaction(tx)
		if err != nil {
			return err
		}
		walletID := uuid.New()
		address, err := source.Create(ctx, tx, walletID)
		if err != nil {
			return fmt.Errorf("%w: the network issued no address: %w", ErrServiceUnavailable, err)
		}
		// Unlocked, so no block write waits for an address: a lower floor only widens the history walk.
		var floor *int64
		if err := tx.Raw(`SELECT GREATEST(min(next_position) - 1, 0) FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
			params.NetworkID).Scan(&floor).Error; err != nil {
			return err
		}
		wallet := models.DepositWallet{
			ID:                   walletID,
			BlockchainID:         params.NetworkID,
			WalletID:             &walletID,
			ExternalID:           params.ExternalID,
			AcceptsAllAssets:     params.AllAssets,
			ActualAddressType:    &source.AddressType,
			Address:              &address,
			Status:               models.DepositWalletStatusActive,
			HistorySyncStatus:    models.DepositHistorySyncStatusPending,
			HistoryFloorPosition: floor,
			RequestedBy:          params.RequestedBy,
			CreatedAt:            now,
			UpdatedAt:            now,
		}
		if err := tx.Omit(clause.Associations).Create(&wallet).Error; err != nil {
			return err
		}
		for _, assetID := range params.AssetIDs {
			requested := models.DepositWalletRequestedAsset{
				DepositWalletID: walletID,
				BlockchainID:    params.NetworkID,
				ChainAssetID:    assetID,
				CreatedAt:       now,
			}
			if err := tx.Omit(clause.Associations).Create(&requested).Error; err != nil {
				return err
			}
		}

		response, err = depositWalletResponse(tx, 201, walletID)
		if err != nil || !keyed {
			return err
		}
		return completeClaim(tx, claim, response)
	})
	return response, err
}

// The wallet the network's external_id names, at any age: the same request gets it as it is now, another is refused.
// The same request is the one that created it: its list as first sent, without assets an operator accepted later,
// or every asset.
func loadWalletReference(tx *gorm.DB, params CreateDepositWalletParams) (StoredCommandResponse, bool, error) {
	var wallet struct {
		ID               uuid.UUID
		AcceptsAllAssets bool
		CreatedAt        time.Time
		Address          *string
	}
	if err := tx.Raw(`SELECT id, accepts_all_assets, created_at, address FROM deposit_wallets
		WHERE blockchain_id = ? AND external_id = ?`, params.NetworkID, params.ExternalID).Scan(&wallet).Error; err != nil {
		return StoredCommandResponse{}, false, fmt.Errorf("find the external_id's wallet: %w", err)
	}
	if wallet.ID == uuid.Nil {
		return StoredCommandResponse{}, false, nil
	}
	// The create stamps its rows with the wallet's own created_at; a later acceptance, with its own transaction's.
	var original []uuid.UUID
	if err := tx.Raw(`SELECT chain_asset_id FROM deposit_wallet_requested_assets
		WHERE deposit_wallet_id = ? AND created_at = ? ORDER BY chain_asset_id`, wallet.ID, wallet.CreatedAt).
		Scan(&original).Error; err != nil {
		return StoredCommandResponse{}, true, fmt.Errorf("read the wallet's first request: %w", err)
	}
	if wallet.Address == nil || wallet.AcceptsAllAssets != params.AllAssets || !slices.Equal(original, params.AssetIDs) {
		return StoredCommandResponse{}, true, &FieldError{Field: "external_id", Err: ErrExternalAPIConflict,
			Message: "external_id already names customer address " + wallet.ID.String() +
				" on this network, created for other assets"}
	}
	response, err := depositWalletResponse(tx, 200, wallet.ID)
	response.Replayed = true
	return response, true, err
}

// The wallet as getWallet reads it, as the create's answer.
func depositWalletResponse(tx *gorm.DB, status int, walletID uuid.UUID) (StoredCommandResponse, error) {
	var records []DepositWalletRecord
	if err := depositWalletQuery(tx).Where("wallet.id = ?", walletID).Scan(&records).Error; err != nil {
		return StoredCommandResponse{}, fmt.Errorf("read the created wallet: %w", err)
	}
	if len(records) != 1 {
		return StoredCommandResponse{}, errors.New("the created wallet has no address")
	}
	if err := loadDepositAssets(tx, records); err != nil {
		return StoredCommandResponse{}, err
	}
	body, err := marshalDepositWalletRecord(records[0])
	if err != nil {
		return StoredCommandResponse{}, err
	}
	return newStoredResponse(status, walletID, "/api/v1/wallets/"+walletID.String(), body), nil
}

// An id naming no network answers 404; a network this process does not run answers 503, as another replica may.
func (s *SQLExternalAPIStore) depositAddressSource(tx *gorm.DB, networkID uuid.UUID) (DepositAddressSource, error) {
	var active []bool
	if err := tx.Table("blockchains AS blockchain").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Where("blockchain.id = ?", networkID).Pluck("chain.is_active", &active).Error; err != nil {
		return DepositAddressSource{}, err
	}
	if len(active) == 0 {
		return DepositAddressSource{}, &FieldError{Field: "network", Message: "network names no network on this install",
			Err: ErrExternalAPINotFound}
	}
	source, running := s.depositAddresses[networkID]
	if !running || !active[0] {
		return DepositAddressSource{}, &FieldError{Field: "network", Message: "network does not run on this install now",
			Err: ErrServiceUnavailable}
	}
	return source, nil
}

// claim.Key may be empty: the payout's external_id, which the schema requires, replays a retry.
func (s *SQLExternalAPIStore) CreateQueuedWithdrawal(ctx context.Context, claim IdempotencyClaim, params CreateWithdrawalParams) (StoredCommandResponse, error) {
	if params.ExternalID == nil {
		return StoredCommandResponse{}, fmt.Errorf("%w: a payout needs an external_id", ErrExternalAPIInvalid)
	}
	if claim.Key != "" {
		if err := validateIdempotencyClaim(claim); err != nil {
			return StoredCommandResponse{}, err
		}
	}
	params.DestinationAddress = strings.TrimSpace(params.DestinationAddress)
	params.FeePolicy = strings.TrimSpace(params.FeePolicy)
	params.RequestedBy = strings.TrimSpace(params.RequestedBy)
	if params.AssetID == uuid.Nil || params.DestinationAddress == "" || params.RequestedBy == "" {
		return StoredCommandResponse{}, fmt.Errorf("%w: withdrawal fields are required", ErrExternalAPIInvalid)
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
	if *params.ExternalID == "" || strings.TrimSpace(*params.ExternalID) != *params.ExternalID ||
		utf8.RuneCountInString(*params.ExternalID) > 255 {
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
	keyed := claim.Key != ""
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if keyed {
			if replay, found, err := loadIdempotency(tx, claim, true); err != nil {
				return err
			} else if found {
				response = replay
				return nil
			}
		}
		// Before the asset's checks, as a key's replay: a payout stays retrievable after its asset is turned off.
		if replay, found, err := loadWithdrawalReference(tx, params); err != nil {
			return err
		} else if found {
			response = replay
			if !keyed {
				return nil
			}
			// The presenting key keeps this answer, so it refuses another body as any used key does.
			if err := createProcessingClaim(tx, claim); err != nil {
				return err
			}
			return completeClaim(tx, claim, replay)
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
		if keyed {
			if err := createProcessingClaim(tx, claim); err != nil {
				return err
			}
		}

		// Database time: payout.queued takes updated_at, and the payout's later events read after it.
		now, err := dbclock.Transaction(tx)
		if err != nil {
			return err
		}
		// Last before the insert: under Auto it holds the install's lock to the commit.
		approval, err := decidePayoutApproval(ctx, tx, s.usdPrice, asset.AssetCode, networkToken{asset.NetworkID, asset.AssetKey},
			params.DestinationAddress, params.DestinationTag, params.Amount)
		if err != nil {
			return err
		}
		nextAttempt := &now
		if approval.status == models.WithdrawalStatusNeedsApproval {
			nextAttempt = nil
		}
		resourceID := uuid.New()
		withdrawal := models.Withdrawal{
			ID:                 resourceID,
			BlockchainID:       asset.NetworkID,
			ChainAssetID:       params.AssetID,
			Amount:             params.Amount,
			DestinationType:    withdrawaldestination.DestinationTypeFor(asset.Standard),
			DestinationAddress: params.DestinationAddress,
			DestinationTag:     params.DestinationTag,
			FeePolicy:          models.WithdrawalFeePolicy(params.FeePolicy),
			Status:             approval.status,
			MaxAttempts:        10,
			NextAttemptAt:      nextAttempt,
			RequestedBy:        params.RequestedBy,
			ExternalID:         params.ExternalID,
			ApprovalReason:     approval.reason,
			USDValue:           approval.usdValue,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		if err := tx.Omit(clause.Associations).Create(&withdrawal).Error; err != nil {
			return err
		}

		response, err = queuedWithdrawalResponse(withdrawal, asset.ChainCode, asset.AssetCode)
		if err != nil || !keyed {
			return err
		}
		// No event here: the withdrawals outbox trigger emits payout.queued or payout.needs_approval in this transaction.
		return completeClaim(tx, claim, response)
	})
	return response, err
}

// The 202 a payout's create answered: its creation re-told from the row it wrote, with its network's and asset's codes.
func queuedWithdrawalResponse(withdrawal models.Withdrawal, network, asset string) (StoredCommandResponse, error) {
	createdAt := withdrawal.CreatedAt.UTC()
	body, err := marshalWithdrawalRecord(WithdrawalRecord{
		ID:                 withdrawal.ID,
		NetworkID:          withdrawal.BlockchainID,
		Network:            network,
		AssetID:            withdrawal.ChainAssetID,
		Asset:              asset,
		Amount:             withdrawal.Amount,
		DestinationAddress: withdrawal.DestinationAddress,
		DestinationTag:     withdrawal.DestinationTag,
		FeePolicy:          string(withdrawal.FeePolicy),
		RequestedBy:        withdrawal.RequestedBy,
		ExternalID:         withdrawal.ExternalID,
		Status:             withdrawal.Status,
		ApprovalReason:     withdrawal.ApprovalReason,
		CreatedAt:          createdAt,
		UpdatedAt:          createdAt,
	})
	if err != nil {
		return StoredCommandResponse{}, err
	}
	return newStoredResponse(202, withdrawal.ID, "/api/v1/payouts/"+withdrawal.ID.String(), body), nil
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
			DestinationType: withdrawaldestination.DestinationTypeFor(descriptor.AssetStandard),
			Address:         params.DestinationAddress, Tag: params.DestinationTag,
		})
		sameDestination = err == nil && canonical.CanonicalAddress == withdrawal.DestinationAddress
	}
	if withdrawal.ChainAssetID != params.AssetID || withdrawal.Amount.Cmp(params.Amount) != 0 ||
		!sameDestination || !equalPointers(withdrawal.DestinationTag, params.DestinationTag) ||
		string(withdrawal.FeePolicy) != params.FeePolicy {
		return StoredCommandResponse{}, true, ErrWithdrawalExternalIDConflict
	}
	var codes struct{ Network, Asset string }
	if err := tx.Table("chain_assets AS asset").Select("chain.code AS network, coin.code AS asset").
		Joins("JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Joins("JOIN coins AS coin ON coin.id = asset.coin_id").
		Where("asset.id = ?", withdrawal.ChainAssetID).Take(&codes).Error; err != nil {
		return StoredCommandResponse{}, true, fmt.Errorf("read the payout's codes: %w", err)
	}
	response, err := queuedWithdrawalResponse(withdrawal, codes.Network, codes.Asset)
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

const evmFamily = "evm"

// A network's family by its chain code: every EVM network is evm, and every other chain is its own family.
func chainFamily(chainCode string) string {
	if chainCode == "ethereum" || chainCode == "bsc" || strings.HasPrefix(chainCode, "evm-") {
		return evmFamily
	}
	return chainCode
}

func checkDepositAssets(tx *gorm.DB, networkID uuid.UUID, assetIDs []uuid.UUID, runtimeCapabilities map[runtimeAssetCapabilityKey]RuntimeAssetCapability) error {
	if len(assetIDs) == 0 {
		return nil
	}
	var standards []models.AssetStandard
	if err := tx.Table("chain_assets AS asset").
		Where(`asset.blockchain_id = ? AND asset.id IN ?
			AND asset.state = 'active' AND asset.deposit_enabled`, networkID, assetIDs).
		Pluck("asset.standard", &standards).Error; err != nil {
		return err
	}
	if len(standards) != len(assetIDs) {
		return &FieldError{Field: "assets", Message: "an asset in assets is not on this network or takes no deposits",
			Err: ErrAssetUnavailable}
	}
	for _, standard := range standards {
		capability := runtimeCapabilities[runtimeAssetCapabilityKey{
			networkID: networkID,
			standard:  standard,
		}]
		if !capability.DepositEnabled {
			return fmt.Errorf("%w: deposit asset runtime", ErrAssetUnavailable)
		}
	}
	return nil
}

// An asset naming no asset, or one that is not active on a network this install runs: one answer for both.
var unknownPayoutAsset = &FieldError{Field: "asset", Message: "asset names no active asset on this install",
	Err: ErrAssetUnavailable}

type withdrawalAsset struct {
	NetworkID       uuid.UUID
	ChainCode       string
	AssetCode       string
	AssetKey        assets.AssetKey
	Network         models.BlockchainNetwork
	Standard        models.AssetStandard
	AmountModel     ledger.AmountModel
	Decimals        *int
	WithdrawEnabled bool
}

func loadWithdrawalAsset(tx *gorm.DB, assetID uuid.UUID, enabledNetworkIDs []uuid.UUID, runtimeCapabilities map[runtimeAssetCapabilityKey]RuntimeAssetCapability) (withdrawalAsset, error) {
	var asset withdrawalAsset
	result := tx.Table("chain_assets AS asset").
		Select(`asset.blockchain_id AS network_id, chain.code AS chain_code, coin.code AS asset_code,
			asset.asset_key, blockchain.network, asset.standard, asset.amount_model, asset.decimals, asset.withdraw_enabled`).
		Joins("JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Joins("JOIN coins AS coin ON coin.id = asset.coin_id").
		Where(`asset.id = ? AND asset.blockchain_id IN ? AND chain.is_active
			AND asset.state = 'active'`, assetID, enabledNetworkIDs).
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
	return asset, nil
}

func validateWithdrawalDestination(asset withdrawalAsset, params CreateWithdrawalParams) (withdrawaldestination.Result, error) {
	validated, err := withdrawaldestination.Validate(withdrawaldestination.Config{
		ChainCode:       asset.ChainCode,
		Network:         asset.Network,
		AssetStandard:   asset.Standard,
		DestinationType: withdrawaldestination.DestinationTypeFor(asset.Standard),
		Address:         params.DestinationAddress,
		Tag:             params.DestinationTag,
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
	atomic, err := amount.AtomicUnits(uint32(*decimals)) //nolint:gosec // G115: validateAssetAmount held it to 0..255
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
		if decimals == nil || *decimals < 0 || *decimals > 255 {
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
		"id":              uuid.New(),
		"idempotency_key": claim.Key,
		"operation":       claim.Operation,
		"request_hash":    claim.RequestHash[:],
		"expires_at":      gorm.Expr("clock_timestamp() + make_interval(secs => ?)", idempotencyTTL.Seconds()),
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

func completeClaim(tx *gorm.DB, claim IdempotencyClaim, response StoredCommandResponse) error {
	headers, err := json.Marshal(response.Headers)
	if err != nil {
		return err
	}
	status := response.StatusCode
	result := tx.Model(&models.IdempotencyKey{}).
		Where("idempotency_key = ? AND operation = ? AND response_status IS NULL", claim.Key, claim.Operation).
		Updates(map[string]any{
			"resource_id":      response.ResourceID,
			"response_status":  status,
			"response_headers": datatypes.JSON(headers),
			"response_body":    datatypes.JSON(response.Body),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("idempotency claim was not completed")
	}
	return nil
}

func newStoredResponse(status int, resourceID uuid.UUID, location string, body []byte) StoredCommandResponse {
	return StoredCommandResponse{
		ResourceID: resourceID,
		StatusCode: status,
		Headers: map[string]string{
			"Content-Type": "application/json",
			"Location":     location,
		},
		Body: append(json.RawMessage(nil), body...),
	}
}

func marshalDepositWalletRecord(record DepositWalletRecord) ([]byte, error) {
	return json.Marshal(struct {
		ID         uuid.UUID `json:"id"`
		ExternalID string    `json:"external_id"`
		NetworkID  uuid.UUID `json:"network_id"`
		Network    string    `json:"network"`
		Address    string    `json:"address"`
		Assets     []string  `json:"assets"`
		CreatedAt  time.Time `json:"created_at"`
	}{
		ID: record.ID, ExternalID: record.ExternalID, NetworkID: record.NetworkID, Network: record.Network,
		Address: record.Address, Assets: record.Assets, CreatedAt: record.CreatedAt.UTC(),
	})
}

func marshalWithdrawalRecord(record WithdrawalRecord) ([]byte, error) {
	effectiveStatus := record.EffectiveStatus
	if effectiveStatus == "" {
		effectiveStatus = string(record.Status)
	}
	type destination struct {
		Address string `json:"address"`
		Tag     *int64 `json:"tag"`
	}
	return json.Marshal(struct {
		ID            uuid.UUID                       `json:"id"`
		NetworkID     uuid.UUID                       `json:"network_id"`
		Network       string                          `json:"network"`
		AssetID       uuid.UUID                       `json:"asset_id"`
		Asset         string                          `json:"asset"`
		Amount        ledger.ExactAmount              `json:"amount"`
		Destination   destination                     `json:"destination"`
		FeePolicy     *string                         `json:"fee_policy"`
		ExternalID    *string                         `json:"external_id"`
		Status        string                          `json:"status"`
		WaitingReason *models.WithdrawalWaitingReason `json:"waiting_reason"`
		TxHash        *string                         `json:"tx_hash"`
		Failure       *ExternalFailure                `json:"failure"`
		Transaction   *ExternalTransactionRecord      `json:"transaction"`
		CompletedAt   *time.Time                      `json:"completed_at"`
		CreatedAt     time.Time                       `json:"created_at"`
		UpdatedAt     time.Time                       `json:"updated_at"`

		ApprovalReason *string `json:"approval_reason"`
	}{
		ID: record.ID, NetworkID: record.NetworkID, Network: record.Network, AssetID: record.AssetID,
		Asset: record.Asset, Amount: record.Amount,
		Destination: destination{Address: record.DestinationAddress, Tag: record.DestinationTag},
		FeePolicy:   record.ShownFeePolicy(), ExternalID: record.ExternalID, Status: effectiveStatus,
		WaitingReason: record.WaitingReason, TxHash: record.TxHash,
		Failure: record.Failure, Transaction: record.Transaction, CompletedAt: record.CompletedAt,
		CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt, ApprovalReason: record.ApprovalReason,
	})
}

// The payout's fee_policy as the API shows it: null on a network whose lane prices no payout by it.
func (record WithdrawalRecord) ShownFeePolicy() *string {
	if !withdrawaldestination.TakesFeePolicy(record.Network) {
		return nil
	}
	policy := record.FeePolicy
	return &policy
}

func hydrateWithdrawalFailure(record *WithdrawalRecord) {
	if record == nil || record.FailureCode == nil || record.FailureMessage == nil {
		return
	}
	record.Failure = &ExternalFailure{Code: *record.FailureCode, Message: *record.FailureMessage}
}

// A transaction.* event named a credit of the transaction (alias chain_tx), by the aggregate's key: an earlier release
// announced payouts and sweeps too, naming none.
const announcedTransaction = `EXISTS (
			SELECT 1 FROM outbox_events AS told
			 WHERE told.aggregate_type = 'chain_transaction' AND told.aggregate_id = chain_tx.id::text
			   AND told.payload->'credits' <> '[]'::jsonb)`

func externalTransactionQuery(db *gorm.DB) *gorm.DB {
	return db.Table("chain_transactions AS chain_tx").Select(`
		chain_tx.id,
		chain_tx.blockchain_id AS network_id,
		(SELECT chain.code FROM blockchains AS blockchain JOIN chains AS chain ON chain.id = blockchain.chain_id
		  WHERE blockchain.id = chain_tx.blockchain_id) AS network,
		chain_tx.tx_hash,
		COALESCE((
			SELECT string_agg(role_visibility.role::text, ',')
			FROM ledger_chain_transaction_roles AS role_visibility
			WHERE role_visibility.chain_transaction_id = chain_tx.id
			  AND role_visibility.blockchain_id = chain_tx.blockchain_id
		), '') AS roles_csv,
		` + announcedTransaction + ` AS announced,
		chain_tx.inclusion_position,
		chain_tx.inclusion_block_hash,
		chain_tx.state,
		chain_tx.required_confirmation_count,
		chain_tx.current_confirmation_count,
		chain_tx.fee,
		chain_tx.sender_address,
		chain_tx.confirmed_at,
		chain_tx.reverted_at,
		chain_tx.created_at,
		chain_tx.updated_at
	`)
}

// The TransactionTypes a record is, from its roles: a payment once an event named its credits, or while they name a
// customer.
func (record *ExternalTransactionRecord) hydrateTypes() error {
	roles := map[models.LedgerTransactionSource]bool{}
	for part := range strings.SplitSeq(record.RolesCSV, ",") {
		if role := models.LedgerTransactionSource(part); role.Valid() {
			roles[role] = true
		} else if part != "" {
			return fmt.Errorf("transaction visibility has invalid role %q", part)
		}
	}
	record.Types = make([]string, 0, len(TransactionTypes))
	for index, is := range []bool{
		record.Announced || len(record.Credits) > 0,
		roles[models.LedgerTransactionSourceWithdrawal],
		roles[models.LedgerTransactionSourceSweep],
	} {
		if is {
			record.Types = append(record.Types, TransactionTypes[index])
		}
	}
	return nil
}

func (s *SQLExternalAPIStore) listDepositWalletsUnpaginated(ctx context.Context, id uuid.UUID) ([]DepositWalletRecord, error) {
	var records []DepositWalletRecord
	if err := depositWalletQuery(s.db.WithContext(ctx)).Where("wallet.id = ?", id).
		Limit(1).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("get deposit wallet: %w", err)
	}
	if err := loadDepositAssets(s.db.WithContext(ctx), records); err != nil {
		return nil, err
	}
	return records, nil
}

// Each address's accepted assets by code, in code order.
func loadDepositAssets(db *gorm.DB, records []DepositWalletRecord) error {
	if len(records) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(records))
	index := make(map[uuid.UUID]int, len(records))
	for i := range records {
		ids[i] = records[i].ID
		index[records[i].ID] = i
		records[i].Assets = []string{}
	}
	var rows []struct {
		DepositWalletID uuid.UUID
		Code            string
	}
	if err := db.Table("deposit_wallet_accepted_assets AS accepted").
		Select("accepted.deposit_wallet_id, coin.code").
		Joins("JOIN chain_assets AS asset ON asset.id = accepted.chain_asset_id").
		Joins("JOIN coins AS coin ON coin.id = asset.coin_id").
		Where("accepted.deposit_wallet_id IN ?", ids).
		Order("accepted.deposit_wallet_id, coin.code, accepted.chain_asset_id").Scan(&rows).Error; err != nil {
		return fmt.Errorf("load the wallets' accepted assets: %w", err)
	}
	for _, row := range rows {
		if i, ok := index[row.DepositWalletID]; ok {
			records[i].Assets = append(records[i].Assets, row.Code)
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
		errors.Is(err, ErrIdempotencyConflict) ||
		errors.Is(err, ErrAssetUnavailable) || errors.Is(err, ErrAmountPrecision) || errors.Is(err, ErrAmountBelowDust) ||
		errors.Is(err, ErrServiceUnavailable) {
		return err
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
		return fmt.Errorf("%w: %s", ErrExternalAPIConflict, pgErr.ConstraintName)
	}
	return err
}
