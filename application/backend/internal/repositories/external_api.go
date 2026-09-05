package repositories

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/withdrawaldestination"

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
)

const maxExternalAPIPageSize = 1000

// idempotencyTTL is applied by the database clock: expires_at is stamped as
// clock_timestamp() + idempotencyTTL and reaped when expires_at <= clock_timestamp().
const idempotencyTTL = 24 * time.Hour

// SQLExternalAPIStore is deliberately separate from the legacy repository
// aggregate. It owns only the v1 project-scoped read models and durable command
// transactions: project_chain_transactions and its roles come from migration 2,
// the ledger and reorg tables from migration 3, and the API key and idempotency
// tables that gate them from migration 6.
type SQLExternalAPIStore struct {
	db                        *gorm.DB
	enabledNetworkIDs         []uuid.UUID
	depositWalletAddressTypes map[uuid.UUID]string
	runtimeAssetCapabilities  map[runtimeAssetCapabilityKey]RuntimeAssetCapability
}

// RuntimeAssetCapability is a process-local, immutable admission row for one
// exact network and asset standard. Persisted chain_asset_states remain
// necessary, but cannot advertise a workflow that this process did not compose.
type RuntimeAssetCapability struct {
	NetworkID uuid.UUID
	Standard  models.AssetStandard
	// AllowlistRevision is the immutable revision the composing process pinned
	// every one of this network's decoders to. It makes the capability
	// ASSET-exact rather than merely standard-exact: an asset admitted after
	// this process started carries a newer revision on its chain_asset_states
	// row — adoption moves every row on the network in the admitting
	// transaction — and no worker here can decode, settle, pay out or
	// consolidate it. Enabling such an asset therefore stays unavailable until a
	// controlled restart pins the new revision, instead of promising a deposit
	// address nothing here reads.
	AllowlistRevision int64
	DepositEnabled    bool
	WithdrawalEnabled bool
	SweepEnabled      bool
	// SweepAssetKeys are the asset keys this process composed a sweep policy for,
	// within this network and standard. It is what makes the SWEEP capability
	// asset-exact, and it is required whenever SweepEnabled is true.
	//
	// AllowlistRevision above already makes deposit and withdrawal asset-exact,
	// because admitting an asset moves every row on the network to a new revision
	// and a process pinned to the old one publishes nothing. Sweeping needed its
	// own answer: `fiatless enable-asset -sweep` opens the gate on an ALREADY
	// admitted asset, which leaves the revision untouched, so the revision fence
	// never fires and a standard-level flag would advertise consolidation for a
	// token this deployment's policy does not name.
	//
	// The lane cannot perform it — a sweep claim resolves its policy by
	// {namespace, reference, asset_key} and skips an asset with no entry, in
	// silence, forever — so the deposits accumulate in per-wallet addresses and
	// never reach the treasury that withdrawals spend.
	//
	// Composition refuses that disagreement at startup on every family
	// (refuseUnpolicedSweepAssets). This is the same truth applied to the window
	// BEFORE the next restart, and it is a publication rule rather than a write:
	// a replica must never rewrite a gate another replica's policy owns.
	SweepAssetKeys []string
}

// sweepsAsset reports whether this capability covers one asset by key.
//
// An empty set means NO asset, never "all of them". A chain that publishes
// SweepEnabled and forgets to name its keys therefore advertises nothing, which
// is the direction that cannot invent a capability; the constructor also refuses
// that combination outright so the mistake is a startup failure rather than a
// quiet loss of advertising.
func (c RuntimeAssetCapability) sweepsAsset(assetKey string) bool {
	for _, key := range c.SweepAssetKeys {
		if key == assetKey {
			return true
		}
	}
	return false
}

type runtimeAssetCapabilityKey struct {
	networkID uuid.UUID
	standard  models.AssetStandard
}

// NewExternalAPIStore is the narrow production bridge that avoids changing the
// high-risk Repositories aggregate or NewRepositories. The application already
// owns a SQLBlockchainRepository, so this constructor reuses its connection
// inside the repositories package where the private field remains encapsulated.
func NewExternalAPIStore(blockchains BlockchainRepository, enabledNetworkIDs []uuid.UUID, depositWalletAddressTypes map[uuid.UUID]string, runtimeAssetCapabilities []RuntimeAssetCapability) (*SQLExternalAPIStore, error) {
	sqlRepository, ok := blockchains.(*SQLBlockchainRepository)
	if !ok || sqlRepository == nil || sqlRepository.db == nil {
		return nil, errors.New("external API store requires SQL blockchain repository")
	}
	return NewSQLExternalAPIStore(sqlRepository.db, enabledNetworkIDs, depositWalletAddressTypes, runtimeAssetCapabilities)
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
	for _, capability := range runtimeAssetCapabilities {
		if capability.NetworkID == uuid.Nil || !capability.Standard.Valid() ||
			capability.Standard == models.AssetStandardLegacyContract {
			return nil, errors.New("runtime asset capability is invalid")
		}
		if _, ok := enabledSet[capability.NetworkID]; !ok {
			return nil, fmt.Errorf("runtime asset capability references disabled network %s", capability.NetworkID)
		}
		// No revision, no money. A zero here would compare unequal to every
		// asset's own revision and close the network — fail-closed, but as an
		// accident rather than a decision, and unreadable when it happened. The
		// composing chain module knows the revision it pinned; refusing to
		// construct the store without it keeps the answer where it is known.
		if capability.AllowlistRevision <= 0 {
			return nil, fmt.Errorf(
				"runtime asset capability for network %s standard %s names no pinned "+
					"allowlist revision", capability.NetworkID, capability.Standard)
		}
		// A sweep capability with no asset keys would publish nothing, which is
		// safe but silent — the operator would see consolidation disappear with no
		// reason given. Refuse it here so a chain that forgets to name its policy
		// assets fails to start instead.
		if capability.SweepEnabled && len(capability.SweepAssetKeys) == 0 {
			return nil, fmt.Errorf(
				"runtime asset capability for network %s standard %s advertises "+
					"sweeping but names no policy asset key",
				capability.NetworkID, capability.Standard)
		}
		key := runtimeAssetCapabilityKey{networkID: capability.NetworkID, standard: capability.Standard}
		if _, duplicate := assetCapabilities[key]; duplicate {
			return nil, fmt.Errorf("duplicate runtime asset capability for network %s standard %s", capability.NetworkID, capability.Standard)
		}
		assetCapabilities[key] = capability
	}
	return &SQLExternalAPIStore{
		db: db, enabledNetworkIDs: enabled, depositWalletAddressTypes: capabilities,
		runtimeAssetCapabilities: assetCapabilities,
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
	State     *models.ChainAssetLifecycleState
	Cursor    *PageCursor
	Limit     int
}

type DepositWalletListQuery struct {
	NetworkID  *uuid.UUID
	ExternalID string
	Status     *models.DepositWalletStatus
	Cursor     *PageCursor
	Limit      int
}

type TransactionListQuery struct {
	WalletID         *uuid.UUID
	NetworkID        *uuid.UUID
	AssetID          *uuid.UUID
	State            *models.ChainTransactionState
	Source           string
	ConfirmationMode *models.ConfirmationPolicyMode
	ScannerStale     *bool
	TxHash           string
	CreatedFrom      *time.Time
	CreatedTo        *time.Time
	Cursor           *PageCursor
	Limit            int
}

type ExternalNetworkRecord struct {
	ID                        uuid.UUID
	ChainID                   uuid.UUID
	ChainCode                 string
	Name                      string
	Symbol                    string
	Network                   models.BlockchainNetwork
	ExplorerURL               string
	PolicyID                  *uuid.UUID
	PolicyVersion             *int64
	ConfirmationMode          *models.ConfirmationPolicyMode
	RequiredConfirmationCount *int64
	TargetPhase               *models.ConfirmationPhase
	CreatedAt                 time.Time
}

type ExternalAssetRecord struct {
	ID                uuid.UUID
	CoinID            uuid.UUID
	NetworkID         uuid.UUID
	AssetKey          string
	Standard          models.AssetStandard
	AmountModel       ledger.AmountModel
	Decimals          *int
	Identity          json.RawMessage
	Name              string
	Symbol            string
	LogoURL           string
	State             models.ChainAssetLifecycleState
	ReasonCode        *string
	DepositEnabled    bool
	WithdrawEnabled   bool
	SweepEnabled      bool
	AllowlistRevision int64
	VerifiedPosition  *int64
	VerifiedBlockHash *string
	Verification      json.RawMessage
	CreatedAt         time.Time
}

type DepositWalletRecord struct {
	ID                          uuid.UUID
	ProjectID                   uuid.UUID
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

// ExternalProjectBalanceRecord is one PROJECT's exact custody balance for one
// network asset. Every field is project scoped, deliberately and consistently.
//
// A per-wallet split of these numbers cannot be built and must not be
// attempted. No hold in this system names a deposit wallet — withdrawals and
// sweep fees reserve the project account — so scoping `confirmed` to a wallet
// while `held` stays project scoped is wrong in both directions at once: one
// in-flight withdrawal zeroes the availability of every wallet, and once it
// settles an unswept wallet reports funds the project no longer has. Holds are
// a project concept; so, therefore, is availability.
//
// Per-wallet reconciliation is answered by `/transactions?wallet_id=...`, which
// is a receipt list and cannot drift from the ledger the way a derived
// per-wallet balance would.
//
// ponytail: ExternalWalletBalanceRecord below is an alias kept only because
// internal/evmoutbound and internal/chainsync/scan name the old type in their
// reorg assertions and are owned elsewhere. Delete it once they are updated.
type ExternalProjectBalanceRecord struct {
	NetworkID    uuid.UUID
	ChainAssetID uuid.UUID
	Confirmed    ledger.ExactAmount
	Held         ledger.ExactAmount
	Available    ledger.ExactAmount
	Spendable    bool
}

// ExternalWalletBalanceRecord is the former, misleading name. Nothing in it was
// ever wallet scoped.
type ExternalWalletBalanceRecord = ExternalProjectBalanceRecord

type ExternalFailure struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// ExternalTransactionAmountRecord is one asset's net movement across the
// custody THIS project owns, never a raw chain field and never a
// counterparty's leg, so the number a merchant reconciles against is the
// number the ledger posts.
//
// SIGN CONVENTION: positive credits the project, negative debits it. A deposit
// is positive, an ordinary treasury withdrawal is negative, and an INTERNAL
// transfer nets to zero — a sweep of a deposit wallet into the project's own
// treasury as much as a payout of that treasury into its own deposit wallet —
// because across the project's custody, nothing moved.
type ExternalTransactionAmountRecord struct {
	ChainTransactionID uuid.UUID          `gorm:"column:chain_transaction_id"`
	ChainAssetID       uuid.UUID          `gorm:"column:chain_asset_id"`
	Amount             ledger.ExactAmount `gorm:"column:amount"`
}

type ExternalTransactionRecord struct {
	ID                         uuid.UUID
	NetworkID                  uuid.UUID
	TxHash                     string
	Amounts                    []ExternalTransactionAmountRecord `gorm:"-"`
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
	ProjectID          uuid.UUID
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
	Status             models.WithdrawalStatus
	EffectiveStatus    string
	LastSettledStatus  models.WithdrawalStatus
	ChainTransactionID *uuid.UUID
	TxHash             *string
	FailureCode        *string          `json:"-"`
	FailureMessage     *string          `json:"-"`
	FailureRetryable   *bool            `json:"-"`
	Failure            *ExternalFailure `gorm:"-"`
	CompletedAt        *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
	Transaction        *ExternalTransactionRecord `gorm:"-"`
}

// WithdrawalDestinationDescriptor is the immutable codec identity needed to
// canonicalize a withdrawal before its idempotency hash is computed. Command
// capability is deliberately rechecked inside CreateQueuedWithdrawal so an
// idempotent replay can still be canonicalized after a network is disabled.
type WithdrawalDestinationDescriptor struct {
	ChainCode     string
	Network       models.BlockchainNetwork
	AssetStandard models.AssetStandard
}

type IdempotencyClaim struct {
	Key         string
	Operation   string
	RequestHash [32]byte
	APIKeyID    *uuid.UUID
	// ExpiresAt is unread: a caller's clock never decides when a key expires
	// (see idempotencyTTL). It remains only because tests still set it.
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
}

func (s *SQLExternalAPIStore) ListNetworks(ctx context.Context, projectID uuid.UUID, query NetworkListQuery) ([]ExternalNetworkRecord, error) {
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return nil, err
	}

	dbQuery := s.db.WithContext(ctx).Table("blockchains AS blockchain").
		Select(`
			blockchain.id,
			blockchain.chain_id,
			chain.code AS chain_code,
			blockchain.name,
			blockchain.symbol,
			blockchain.network,
			COALESCE(blockchain.explorer_url, '') AS explorer_url,
			head.policy_id,
			head.policy_version,
			policy.mode AS confirmation_mode,
			policy.required_confirmation_count,
			policy.target_phase,
			blockchain.created_at
		`).
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Joins("LEFT JOIN confirmation_policy_heads AS head ON head.blockchain_id = blockchain.id").
		Joins(`LEFT JOIN confirmation_policies AS policy
			ON policy.id = head.policy_id
			AND policy.version = head.policy_version
			AND policy.blockchain_id = blockchain.id`).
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
	return records, nil
}

func (s *SQLExternalAPIStore) ListAssets(ctx context.Context, projectID uuid.UUID, query AssetListQuery) ([]ExternalAssetRecord, error) {
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	if query.State != nil && !query.State.Valid() {
		return nil, fmt.Errorf("%w: invalid asset state", ErrExternalAPIInvalid)
	}
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return nil, err
	}

	dbQuery := s.db.WithContext(ctx).Table("chain_assets AS asset").
		Select(`
			asset.id,
			asset.coin_id,
			asset.blockchain_id AS network_id,
			asset.asset_key,
			asset.standard,
			asset.amount_model,
			asset.decimals,
			asset.identity,
			coin.name,
			coin.symbol,
			COALESCE(coin.logo_url, '') AS logo_url,
			state.state,
			state.reason_code,
			state.deposit_enabled,
			state.withdraw_enabled,
			state.sweep_enabled,
			state.allowlist_revision,
			state.verified_position,
			state.verified_block_hash,
			state.verification,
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
		// This listing is where the API ADVERTISES a capability, and the two
		// commands that act on one — CreateQueuedDepositWallet and
		// CreateQueuedWithdrawal — refuse any asset whose state has moved past
		// the revision this process pinned. Publishing the persisted flags for
		// such an asset would advertise a deposit address and a payout that
		// every command then refuses: adoption moves EVERY row on the network in
		// the admitting transaction, so between an operator's enable and the
		// controlled restart that is the whole network, native included.
		//
		// A missing capability leaves the zero value here, whose revision is 0
		// and equals no asset's, so an unknown standard fails closed on this
		// branch rather than on the intersection below.
		if records[i].AllowlistRevision != capability.AllowlistRevision {
			records[i].DepositEnabled = false
			records[i].WithdrawEnabled = false
			records[i].SweepEnabled = false
			continue
		}
		records[i].DepositEnabled = records[i].DepositEnabled && capability.DepositEnabled
		records[i].WithdrawEnabled = records[i].WithdrawEnabled && capability.WithdrawalEnabled
		// AND the asset, not just the standard. See RuntimeAssetCapability.
		records[i].SweepEnabled = records[i].SweepEnabled && capability.SweepEnabled &&
			capability.sweepsAsset(records[i].AssetKey)
	}
	return records, nil
}

func (s *SQLExternalAPIStore) ListDepositWallets(ctx context.Context, projectID uuid.UUID, query DepositWalletListQuery) ([]DepositWalletRecord, error) {
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	if query.Status != nil && !query.Status.Valid() {
		return nil, fmt.Errorf("%w: invalid deposit wallet status", ErrExternalAPIInvalid)
	}
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return nil, err
	}

	dbQuery := s.db.WithContext(ctx).Table("deposit_wallets AS wallet").
		Select(`
			wallet.id,
			wallet.project_id,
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
		`).Where("wallet.project_id = ?", projectID)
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
	if err := s.loadDepositAssetIDs(ctx, projectID, records); err != nil {
		return nil, err
	}
	return records, nil
}

func (s *SQLExternalAPIStore) GetDepositWallet(ctx context.Context, projectID, id uuid.UUID) (*DepositWalletRecord, error) {
	records, err := s.listDepositWalletsUnpaginated(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("%w: deposit wallet", ErrExternalAPINotFound)
	}
	return &records[0], nil
}

// GetDepositWalletBalances resolves a wallet to its network and returns that
// network's PROJECT balances. It is not a per-wallet balance and never was;
// the public route that claimed otherwise is gone. It survives as the
// convenience probe several canonical-ingestion and outbound tests use to
// assert the project ledger after a reorg.
func (s *SQLExternalAPIStore) GetDepositWalletBalances(
	ctx context.Context,
	projectID, walletID uuid.UUID,
) ([]ExternalProjectBalanceRecord, error) {
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	var wallet struct {
		NetworkID uuid.UUID `gorm:"column:network_id"`
	}
	result := s.db.WithContext(ctx).Table("deposit_wallets").
		Select("blockchain_id AS network_id").
		Where("id = ? AND project_id = ?", walletID, projectID).
		Limit(1).
		Scan(&wallet)
	if result.Error != nil {
		return nil, fmt.Errorf("get balance wallet identity: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, fmt.Errorf("%w: deposit wallet", ErrExternalAPINotFound)
	}
	return s.GetProjectBalances(ctx, projectID, wallet.NetworkID)
}

// GetProjectBalances returns a statement-consistent exact projection of the
// project's custody on one network, and never contacts a chain node or
// provider. Confirmed is the project account's append-only credits minus
// debits; every active durable withdrawal or sweep hold on that account
// contributes to held. Released and consumed reservations are terminal
// provenance and therefore do not reduce availability; holds deliberately have
// no expiry/lease semantics.
//
// Every asset the project ever requested on this network is listed, including
// ones with no activity, so a merchant sees a zero rather than a missing row.
func (s *SQLExternalAPIStore) GetProjectBalances(
	ctx context.Context,
	projectID, networkID uuid.UUID,
) ([]ExternalProjectBalanceRecord, error) {
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	if networkID == uuid.Nil {
		return nil, fmt.Errorf("%w: network_id is required", ErrExternalAPIInvalid)
	}
	var known bool
	if err := s.db.WithContext(ctx).Raw(
		"SELECT EXISTS (SELECT 1 FROM blockchains WHERE id = ?)", networkID,
	).Scan(&known).Error; err != nil {
		return nil, fmt.Errorf("get balance network identity: %w", err)
	}
	if !known {
		return nil, fmt.Errorf("%w: network", ErrExternalAPINotFound)
	}

	var records []ExternalProjectBalanceRecord
	if err := s.db.WithContext(ctx).Raw(`
		WITH canonical_network_health AS (
			SELECT COALESCE((
				SELECT CASE
					WHEN chain.code IN ('ethereum', 'bsc') OR
					     chain.code ~ '^evm-[1-9][0-9]*$' OR
					     EXISTS (
						 SELECT 1 FROM chain_runtime_identities AS runtime
						  WHERE runtime.blockchain_id = blockchain.id
						    AND runtime.namespace = 'eip155'
					     ) OR
					     EXISTS (
						 SELECT 1 FROM chain_sync_checkpoints AS typed_checkpoint
						  WHERE typed_checkpoint.blockchain_id = blockchain.id
						    AND typed_checkpoint.stream = 'live:evm:canonical:v1'
					     )
					THEN EXISTS (
						SELECT 1
						  FROM chain_sync_checkpoints AS checkpoint
						 WHERE checkpoint.blockchain_id = blockchain.id
						   AND checkpoint.stream = 'live:evm:canonical:v1'
						   AND checkpoint.allowlist_revision = (
						       SELECT revision.revision
						         FROM asset_allowlist_revisions AS revision
						        WHERE revision.blockchain_id = blockchain.id
						          AND revision.activated_at <= CURRENT_TIMESTAMP
						        ORDER BY revision.revision DESC
						        LIMIT 1
						   )
						   AND checkpoint.version > 0
						   AND checkpoint.next_position > 0
						   AND checkpoint.last_block_id IS NOT NULL
						   AND checkpoint.last_block_hash IS NOT NULL
						   AND btrim(checkpoint.last_block_hash) <> ''
						   AND checkpoint.node_heads_observed_at IS NOT NULL
						   AND checkpoint.last_successful_scan_at IS NOT NULL
						   AND checkpoint.scanner_stale IS FALSE
						   AND checkpoint.scanner_lag = 0
						   AND checkpoint.halted_at IS NULL
						   AND checkpoint.halt_reason IS NULL
						   AND checkpoint.last_error IS NULL
					)
					ELSE true
				END
				  FROM blockchains AS blockchain
				  JOIN chains AS chain ON chain.id = blockchain.chain_id
				 WHERE blockchain.id = ?
				 LIMIT 1
			), false) AS healthy
		),
		balance_assets AS (
			SELECT requested.chain_asset_id
			  FROM deposit_wallet_requested_assets requested
			  JOIN deposit_wallets wallet
			    ON wallet.id = requested.deposit_wallet_id
			 WHERE wallet.project_id = ?
			   AND requested.blockchain_id = ?
			UNION
			SELECT account.chain_asset_id
			  FROM project_asset_accounts account
			 WHERE account.project_id = ?
			   AND account.blockchain_id = ?
		),
		posting_totals AS (
			SELECT posting.project_asset_account_id,
			       SUM(CASE
			             WHEN posting.direction = 'credit' THEN posting.amount
			             ELSE -posting.amount
			           END) AS confirmed
			  FROM project_asset_postings posting
			 WHERE posting.project_id = ?
			   AND posting.blockchain_id = ?
			 GROUP BY posting.project_asset_account_id
		),
		active_hold_totals AS (
			SELECT hold.project_asset_account_id,
			       SUM(hold.amount) AS held
			  FROM active_project_asset_holds hold
			 WHERE hold.project_id = ?
			   AND hold.blockchain_id = ?
			 GROUP BY hold.project_asset_account_id
		),
		unresolved_reorg_fences AS (
			SELECT DISTINCT fence.project_asset_account_id
			  FROM outbound_canonical_reorg_account_fences fence
			  JOIN outbound_canonical_reorg_cases reorg_case
			    ON reorg_case.id = fence.case_id
			 WHERE fence.project_id = ?
			   AND fence.blockchain_id = ?
			   AND reorg_case.status <> 'resolved'
		)
		SELECT ?::uuid AS network_id,
		       balance_assets.chain_asset_id,
		       COALESCE(posting_totals.confirmed, 0) AS confirmed,
		       COALESCE(active_hold_totals.held, 0) AS held,
		       CASE
			           WHEN canonical_network_health.healthy IS NOT TRUE OR
			                account.status IS DISTINCT FROM 'active' OR
			                COALESCE(posting_totals.confirmed, 0) <
			                COALESCE(active_hold_totals.held, 0) OR
		                unresolved_reorg_fences.project_asset_account_id IS NOT NULL
		           THEN 0
		           ELSE COALESCE(posting_totals.confirmed, 0) -
		                COALESCE(active_hold_totals.held, 0)
		       END AS available,
		       NOT (
			           canonical_network_health.healthy IS NOT TRUE OR
			           account.status IS DISTINCT FROM 'active' OR
			           COALESCE(posting_totals.confirmed, 0) <
			           COALESCE(active_hold_totals.held, 0) OR
		           unresolved_reorg_fences.project_asset_account_id IS NOT NULL
		       ) AS spendable
		  FROM balance_assets
		 CROSS JOIN canonical_network_health
		  LEFT JOIN project_asset_accounts account
		    ON account.project_id = ?
		   AND account.blockchain_id = ?
		   AND account.chain_asset_id = balance_assets.chain_asset_id
		  LEFT JOIN posting_totals
		    ON posting_totals.project_asset_account_id = account.id
		  LEFT JOIN active_hold_totals
		    ON active_hold_totals.project_asset_account_id = account.id
		  LEFT JOIN unresolved_reorg_fences
		    ON unresolved_reorg_fences.project_asset_account_id = account.id
		 ORDER BY balance_assets.chain_asset_id ASC
	`,
		networkID,
		projectID, networkID,
		projectID, networkID,
		projectID, networkID,
		projectID, networkID,
		projectID, networkID,
		networkID,
		projectID, networkID,
	).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("get project balances: %w", err)
	}
	if records == nil {
		records = make([]ExternalProjectBalanceRecord, 0)
	}
	return records, nil
}

func (s *SQLExternalAPIStore) ListTransactions(ctx context.Context, projectID uuid.UUID, query TransactionListQuery) ([]ExternalTransactionRecord, error) {
	if err := validatePageQuery(query.Cursor, query.Limit); err != nil {
		return nil, err
	}
	if query.State != nil && !query.State.Valid() {
		return nil, fmt.Errorf("%w: invalid transaction state", ErrExternalAPIInvalid)
	}
	if query.ConfirmationMode != nil && !query.ConfirmationMode.Valid() {
		return nil, fmt.Errorf("%w: invalid confirmation mode", ErrExternalAPIInvalid)
	}
	if query.Source != "" && query.Source != "deposit" && query.Source != "withdrawal" &&
		query.Source != "sweep" && query.Source != "manual" {
		return nil, fmt.Errorf("%w: invalid transaction source", ErrExternalAPIInvalid)
	}
	if query.CreatedFrom != nil && query.CreatedTo != nil && query.CreatedFrom.After(*query.CreatedTo) {
		return nil, fmt.Errorf("%w: created_from is after created_to", ErrExternalAPIInvalid)
	}
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	if query.WalletID != nil {
		var owned bool
		if err := s.db.WithContext(ctx).Raw(`
			SELECT EXISTS (
				SELECT 1 FROM deposit_wallets
				WHERE id = ? AND project_id = ?
			)`, *query.WalletID, projectID).Scan(&owned).Error; err != nil {
			return nil, fmt.Errorf("validate transaction wallet filter: %w", err)
		}
		if !owned {
			return nil, fmt.Errorf("%w: deposit wallet", ErrExternalAPINotFound)
		}
	}

	dbQuery := externalTransactionQuery(s.db.WithContext(ctx), projectID).
		Where(`EXISTS (
			SELECT 1
			FROM project_chain_transaction_roles AS project_visibility
			WHERE project_visibility.project_id = ?
			  AND project_visibility.chain_transaction_id = chain_tx.id
			  AND project_visibility.blockchain_id = chain_tx.blockchain_id
		)`, projectID)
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
			  AND filtered_wallet.project_id = ?
			  AND filtered_effect.wallet_id = filtered_wallet.wallet_id
		)`, *query.WalletID, projectID)
	}
	if query.AssetID != nil {
		dbQuery = dbQuery.Where(`EXISTS (
			SELECT 1
			FROM chain_events filtered_event
			JOIN chain_effects filtered_effect
			  ON filtered_effect.event_id = filtered_event.id
			 AND filtered_effect.blockchain_id = filtered_event.blockchain_id
			WHERE filtered_event.chain_transaction_id = chain_tx.id
			  AND filtered_event.blockchain_id = chain_tx.blockchain_id
			  AND filtered_effect.chain_asset_id = ?
		)`, *query.AssetID)
	}
	if query.State != nil {
		dbQuery = dbQuery.Where("chain_tx.state = ?", *query.State)
	}
	if query.ConfirmationMode != nil {
		dbQuery = dbQuery.Where("chain_tx.confirmation_mode = ?", *query.ConfirmationMode)
	}
	if query.ScannerStale != nil {
		dbQuery = dbQuery.Where("chain_tx.scanner_stale = ?", *query.ScannerStale)
	}
	if query.TxHash != "" {
		dbQuery = dbQuery.Where("chain_tx.tx_hash = ?", query.TxHash)
	}
	if query.Source != "" {
		dbQuery = dbQuery.Where(`EXISTS (
			SELECT 1
			FROM project_chain_transaction_roles AS source_visibility
			WHERE source_visibility.project_id = ?
			  AND source_visibility.chain_transaction_id = chain_tx.id
			  AND source_visibility.blockchain_id = chain_tx.blockchain_id
			  AND source_visibility.role = ?
		)`, projectID, query.Source)
	}
	if query.CreatedFrom != nil {
		dbQuery = dbQuery.Where("chain_tx.created_at >= ?", *query.CreatedFrom)
	}
	if query.CreatedTo != nil {
		dbQuery = dbQuery.Where("chain_tx.created_at <= ?", *query.CreatedTo)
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
	if err := s.loadTransactionAmounts(ctx, projectID, pointers); err != nil {
		return nil, fmt.Errorf("list external transactions: %w", err)
	}
	return records, nil
}

// loadTransactionAmounts answers "what did this transaction move for this
// project", signed: credits positive, debits negative.
//
// The chain arms are deliberately the same ownership union
// confirmationworker.ownedConfirmedEffectsQuery materialises the ledger from,
// because these two numbers are compared by merchants: what /transactions says
// moved must be what /balances says it holds. Any effect one of them attributes
// and the other does not is a reconciliation the merchant cannot close.
//
// It differs from that query in exactly two documented ways, and no others.
// This one reports from detection onward rather than only from confirmation,
// which is a timing difference the ledger closes on its own; and it drops fee
// effects, which the ledger posts and this column reports as `fee` instead.
//
//   - deposit-wallet custody. Ownership is the wallet link, which exists from
//     detection onward, so a pending deposit already reports its amount.
//     Orphaned events are excluded because a reorg unmakes the movement, not
//     just its confirmation. `chain_effects.amount` is already a signed delta,
//     so a spend out of a deposit wallet is negative here without any help.
//
//   - the sweep counterparty, EVM-shaped and Bitcoin-shaped. A sweep moves the
//     project's own money from its own deposit wallet into its own treasury,
//     and the treasury is a signer address that owns no deposit wallet — so the
//     first arm sees the debit and nothing sees the credit. Summing the arm
//     alone reported a sweep as a LOSS of its whole principal, which /balances
//     (correctly) did not agree with. The settlement links are the authority for
//     the credit, exactly as they are for the ledger.
//
//   - the treasury as a withdrawal payer. An ordinary withdrawal spends it, so
//     joining deposit wallets alone reported an EMPTY amount list for every
//     ordinary withdrawal — the merchant was handed a transaction that moved
//     their money and told nothing moved. The durable intent is the authority
//     for that leg: it is the exact amount the project asked to send and the
//     exact principal the ledger debits.
//
// All arms are summed together, so an internal transfer nets to zero rather
// than being double counted as a credit and a debit — a sweep, and equally a
// payout from the project's own treasury into its own deposit wallet. On a UTXO
// chain it nets to MINUS the miner fee, not to zero: Bitcoin's decoder emits no
// 'fee' effect because the fee is inputs minus outputs, already implicit in the
// balance_delta effects this sums. That is the ledger-accurate answer — the
// ledger sums the same rows — so the two still agree.
//
// `effect.kind <> 'fee'` and not `= 'balance_delta'`: an allowlist would
// silently drop the kinds only some chains emit. The network fee is reported
// separately as the transaction's `fee`, and it is the ONE thing the ledger
// counts that this column does not — the ledger posts a fee effect under its
// own posting role.
//
// Excluded from the withdrawal arm: `failed`, whose principal is released and
// never leaves, and any transaction the canonical scanner reverted — the same
// rule the chain arms apply to orphaned events.
func (s *SQLExternalAPIStore) loadTransactionAmounts(
	ctx context.Context,
	projectID uuid.UUID,
	records []*ExternalTransactionRecord,
) error {
	if len(records) == 0 {
		return nil
	}
	transactionIDs := make([]uuid.UUID, 0, len(records))
	for _, record := range records {
		transactionIDs = append(transactionIDs, record.ID)
	}
	var rows []ExternalTransactionAmountRecord
	if err := s.db.WithContext(ctx).Raw(`
		WITH project_movement AS (
			SELECT event.chain_transaction_id AS chain_transaction_id,
			       effect.chain_asset_id AS chain_asset_id,
			       effect.amount AS amount
			  FROM chain_effects effect
			  JOIN chain_events event
			    ON event.id = effect.event_id
			   AND event.blockchain_id = effect.blockchain_id
			  JOIN deposit_wallets wallet
			    ON wallet.wallet_id = effect.wallet_id
			   AND wallet.blockchain_id = effect.blockchain_id
			 WHERE event.chain_transaction_id IN ?
			   AND wallet.project_id = ?
			   AND wallet.status = 'active'
			   AND event.status <> 'orphaned'
			   AND effect.kind <> 'fee'
			UNION ALL
			SELECT event.chain_transaction_id,
			       effect.chain_asset_id,
			       effect.amount
			  FROM chain_effects effect
			  JOIN chain_events event
			    ON event.id = effect.event_id
			   AND event.blockchain_id = effect.blockchain_id
			  JOIN evm_sweep_transaction_links link
			    ON link.chain_transaction_id = event.chain_transaction_id
			   AND link.blockchain_id = event.blockchain_id
			 WHERE event.chain_transaction_id IN ?
			   AND link.project_id = ?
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
			       effect.amount
			  FROM chain_effects effect
			  JOIN chain_events event
			    ON event.id = effect.event_id
			   AND event.blockchain_id = effect.blockchain_id
			  JOIN bitcoin_sweep_transaction_links bitcoin_link
			    ON bitcoin_link.chain_transaction_id = event.chain_transaction_id
			   AND bitcoin_link.blockchain_id = effect.blockchain_id
			   -- A consolidation links one row per address it controls; only the
			   -- treasury row is the credit. The source rows are deposit wallets
			   -- and are the first arm's already.
			   AND bitcoin_link.is_treasury
			 WHERE event.chain_transaction_id IN ?
			   AND bitcoin_link.project_id = ?
			   AND event.status <> 'orphaned'
			   AND effect.kind <> 'fee'
			   AND effect.wallet_id IS NULL
			   AND btrim(effect.address) = bitcoin_link.address
			UNION ALL
			SELECT withdrawal.chain_transaction_id,
			       withdrawal.chain_asset_id,
			       -withdrawal.amount
			  FROM withdrawals withdrawal
			  JOIN chain_transactions chain_tx
			    ON chain_tx.id = withdrawal.chain_transaction_id
			   AND chain_tx.blockchain_id = withdrawal.blockchain_id
			 WHERE withdrawal.chain_transaction_id IN ?
			   AND withdrawal.project_id = ?
			   AND withdrawal.status <> 'failed'
			   AND chain_tx.state <> 'reverted'
		)
		SELECT chain_transaction_id,
		       chain_asset_id,
		       SUM(amount) AS amount
		  FROM project_movement
		 GROUP BY chain_transaction_id, chain_asset_id
		 ORDER BY chain_transaction_id, chain_asset_id
	`, transactionIDs, projectID, transactionIDs, projectID,
		transactionIDs, projectID, transactionIDs, projectID).Scan(&rows).Error; err != nil {
		return fmt.Errorf("load external transaction amounts: %w", err)
	}
	byTransaction := make(map[uuid.UUID][]ExternalTransactionAmountRecord, len(rows))
	for _, row := range rows {
		byTransaction[row.ChainTransactionID] = append(byTransaction[row.ChainTransactionID], row)
	}
	for _, record := range records {
		amounts := byTransaction[record.ID]
		if amounts == nil {
			amounts = make([]ExternalTransactionAmountRecord, 0)
		}
		record.Amounts = amounts
	}
	return nil
}

func (s *SQLExternalAPIStore) GetTransaction(ctx context.Context, projectID, id uuid.UUID) (*ExternalTransactionRecord, error) {
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	var record ExternalTransactionRecord
	result := externalTransactionQuery(s.db.WithContext(ctx), projectID).
		Where(`chain_tx.id = ? AND EXISTS (
			SELECT 1
			FROM project_chain_transaction_roles AS project_visibility
			WHERE project_visibility.project_id = ?
			  AND project_visibility.chain_transaction_id = chain_tx.id
			  AND project_visibility.blockchain_id = chain_tx.blockchain_id
		)`, id, projectID).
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
	if err := s.loadTransactionAmounts(ctx, projectID, []*ExternalTransactionRecord{&record}); err != nil {
		return nil, fmt.Errorf("get external transaction: %w", err)
	}
	return &record, nil
}

func (s *SQLExternalAPIStore) GetWithdrawal(ctx context.Context, projectID, id uuid.UUID) (*WithdrawalRecord, error) {
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	var record WithdrawalRecord
	result := s.db.WithContext(ctx).Table("withdrawals AS withdrawal").
		Select(`
			withdrawal.id,
			withdrawal.project_id,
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
			withdrawal.status,
			withdrawal.status AS last_settled_status,
			COALESCE((
				SELECT CASE
					WHEN reorg_case.status = 'operator_attention' THEN 'operator_attention'
					ELSE 'reconciliation_required'
				END
				  FROM outbound_canonical_reorg_cases reorg_case
				 WHERE reorg_case.withdrawal_id = withdrawal.id
				   AND reorg_case.project_id = withdrawal.project_id
				   AND reorg_case.blockchain_id = withdrawal.blockchain_id
				   AND reorg_case.chain_asset_id = withdrawal.chain_asset_id
				   AND reorg_case.status <> 'resolved'
				 ORDER BY reorg_case.generation DESC,
				          reorg_case.created_at DESC,
				          reorg_case.id DESC
				 LIMIT 1
			), withdrawal.status) AS effective_status,
			COALESCE((
				SELECT reorg_case.chain_transaction_id
				  FROM outbound_canonical_reorg_cases reorg_case
				 WHERE reorg_case.withdrawal_id = withdrawal.id
				   AND reorg_case.project_id = withdrawal.project_id
				   AND reorg_case.blockchain_id = withdrawal.blockchain_id
				   AND reorg_case.chain_asset_id = withdrawal.chain_asset_id
				 ORDER BY reorg_case.generation DESC,
				          reorg_case.created_at DESC,
				          reorg_case.id DESC
				 LIMIT 1
			), withdrawal.chain_transaction_id) AS chain_transaction_id,
			COALESCE((
				SELECT reorg_case.tx_hash
				  FROM outbound_canonical_reorg_cases reorg_case
				 WHERE reorg_case.withdrawal_id = withdrawal.id
				   AND reorg_case.project_id = withdrawal.project_id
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
			withdrawal.completed_at,
			withdrawal.created_at,
			withdrawal.updated_at
		`).Where("withdrawal.project_id = ? AND withdrawal.id = ?", projectID, id).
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
		transaction, err := s.GetTransaction(ctx, projectID, *record.ChainTransactionID)
		if err != nil {
			return nil, fmt.Errorf("load withdrawal transaction: %w", err)
		}
		record.Transaction = transaction
	}
	return &record, nil
}

func (s *SQLExternalAPIStore) GetWithdrawalDestinationDescriptor(ctx context.Context, projectID, assetID uuid.UUID) (WithdrawalDestinationDescriptor, error) {
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return WithdrawalDestinationDescriptor{}, err
	}
	if assetID == uuid.Nil {
		return WithdrawalDestinationDescriptor{}, fmt.Errorf("%w: asset id is required", ErrExternalAPIInvalid)
	}
	var descriptor WithdrawalDestinationDescriptor
	result := s.db.WithContext(ctx).Table("chain_assets AS asset").
		Select("chain.code AS chain_code, blockchain.network, asset.standard AS asset_standard").
		Joins("JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Where("asset.id = ?", assetID).
		Limit(1).Scan(&descriptor)
	if result.Error != nil {
		return WithdrawalDestinationDescriptor{}, fmt.Errorf("get withdrawal destination descriptor: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return WithdrawalDestinationDescriptor{}, fmt.Errorf("%w: withdrawal asset", ErrExternalAPINotFound)
	}
	return descriptor, nil
}

func (s *SQLExternalAPIStore) CreateQueuedDepositWallet(ctx context.Context, projectID uuid.UUID, claim IdempotencyClaim, params CreateDepositWalletParams) (StoredCommandResponse, error) {
	if err := validateIdempotencyClaim(claim); err != nil {
		return StoredCommandResponse{}, err
	}
	params.ExternalID = strings.TrimSpace(params.ExternalID)
	params.AddressType = strings.TrimSpace(params.AddressType)
	params.RequestedBy = strings.TrimSpace(params.RequestedBy)
	if params.NetworkID == uuid.Nil || params.ExternalID == "" || params.RequestedBy == "" {
		return StoredCommandResponse{}, fmt.Errorf("%w: wallet fields are required", ErrExternalAPIInvalid)
	}
	if len(params.ExternalID) > 255 || len(params.AddressType) > 32 || len(params.RequestedBy) > 255 {
		return StoredCommandResponse{}, fmt.Errorf("%w: wallet field exceeds maximum length", ErrExternalAPIInvalid)
	}
	assetIDs, err := uniqueUUIDs(params.AssetIDs)
	if err != nil {
		return StoredCommandResponse{}, err
	}
	params.AssetIDs = assetIDs

	response, err := s.createQueuedDepositWallet(ctx, projectID, claim, params)
	if isConstraint(err, "uq_idempotency_keys_project_key") {
		return s.replayIdempotency(ctx, projectID, claim)
	}
	return response, classifyExternalWriteError(err)
}

func (s *SQLExternalAPIStore) createQueuedDepositWallet(ctx context.Context, projectID uuid.UUID, claim IdempotencyClaim, params CreateDepositWalletParams) (StoredCommandResponse, error) {
	var response StoredCommandResponse
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ensureActiveProject(ctx, tx, projectID); err != nil {
			return err
		}
		if replay, found, err := loadIdempotency(tx, projectID, claim, true); err != nil {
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
		if err := createProcessingClaim(tx, projectID, claim); err != nil {
			return err
		}

		now := time.Now().UTC().Truncate(time.Microsecond)
		resourceID := uuid.New()
		wallet := models.DepositWallet{
			ID:                   resourceID,
			ProjectID:            projectID,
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
			ProjectID:            projectID,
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

		payload, err := json.Marshal(map[string]any{
			"wallet_id": resourceID, "network_id": params.NetworkID,
			"external_id": params.ExternalID, "asset_ids": params.AssetIDs,
		})
		if err != nil {
			return err
		}
		if err := createOutboxEvent(tx, projectID, "wallet.allocation.requested", "deposit_wallet", resourceID, payload, now); err != nil {
			return err
		}
		return completeClaim(tx, projectID, claim.Key, "deposit_wallet", response)
	})
	return response, err
}

func (s *SQLExternalAPIStore) CreateQueuedWithdrawal(ctx context.Context, projectID uuid.UUID, claim IdempotencyClaim, params CreateWithdrawalParams) (StoredCommandResponse, error) {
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

	response, err := s.createQueuedWithdrawal(ctx, projectID, claim, params)
	if isConstraint(err, "uq_idempotency_keys_project_key") {
		return s.replayIdempotency(ctx, projectID, claim)
	}
	return response, classifyExternalWriteError(err)
}

func (s *SQLExternalAPIStore) createQueuedWithdrawal(ctx context.Context, projectID uuid.UUID, claim IdempotencyClaim, params CreateWithdrawalParams) (StoredCommandResponse, error) {
	var response StoredCommandResponse
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ensureActiveProject(ctx, tx, projectID); err != nil {
			return err
		}
		if replay, found, err := loadIdempotency(tx, projectID, claim, true); err != nil {
			return err
		} else if found {
			response = replay
			return nil
		}
		asset, err := loadWithdrawalAsset(tx, params.AssetID, s.enabledNetworkIDs, s.runtimeAssetCapabilities)
		if err != nil {
			return err
		}
		if err := validateAssetAmount(params.Amount, asset.AmountModel, asset.Decimals); err != nil {
			return err
		}
		validatedDestination, err := validateWithdrawalDestination(asset, params)
		if err != nil {
			return err
		}
		params.DestinationAddress = validatedDestination.CanonicalAddress
		params.DestinationTag = validatedDestination.Tag
		params.DestinationMemo = validatedDestination.Memo
		if err := createProcessingClaim(tx, projectID, claim); err != nil {
			return err
		}

		now := time.Now().UTC().Truncate(time.Microsecond)
		resourceID := uuid.New()
		canonicalAmount := params.Amount.String()
		withdrawal := models.Withdrawal{
			ID:                 resourceID,
			ProjectID:          projectID,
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
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		if err := tx.Omit(clause.Associations).Create(&withdrawal).Error; err != nil {
			return err
		}

		body, err := marshalWithdrawalRecord(WithdrawalRecord{
			ID:                 resourceID,
			ProjectID:          projectID,
			NetworkID:          asset.NetworkID,
			AssetID:            params.AssetID,
			Amount:             params.Amount,
			RawAmount:          canonicalAmount,
			Source:             "treasury",
			DestinationAddress: params.DestinationAddress,
			DestinationType:    params.DestinationType,
			DestinationTag:     params.DestinationTag,
			DestinationMemo:    params.DestinationMemo,
			FeePolicy:          params.FeePolicy,
			RequestedBy:        params.RequestedBy,
			Status:             models.WithdrawalStatusQueued,
			CreatedAt:          now,
			UpdatedAt:          now,
		})
		if err != nil {
			return err
		}
		response = newStoredResponse(resourceID, "/api/v1/withdrawals/"+resourceID.String(), body)
		// `withdrawal.queued` is written by the migration-98 trigger on
		// `withdrawals`, in this same transaction — the one writer that also
		// covers every later transition on every chain. Emitting it here as well
		// would give the queued event a different payload shape from its own
		// lifecycle siblings.
		return completeClaim(tx, projectID, claim.Key, "withdrawal", response)
	})
	return response, err
}

func (s *SQLExternalAPIStore) replayIdempotency(ctx context.Context, projectID uuid.UUID, claim IdempotencyClaim) (StoredCommandResponse, error) {
	var response StoredCommandResponse
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ensureActiveProject(ctx, tx, projectID); err != nil {
			return err
		}
		loaded, found, err := loadIdempotency(tx, projectID, claim, true)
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

func (s *SQLExternalAPIStore) ensureActiveProject(ctx context.Context, db *gorm.DB, projectID uuid.UUID) error {
	if s == nil || s.db == nil || db == nil {
		return errors.New("external API store is not initialized")
	}
	if projectID == uuid.Nil {
		return fmt.Errorf("%w: project id is required", ErrExternalAPIInvalid)
	}
	var exists bool
	if err := db.WithContext(ctx).Raw(
		"SELECT EXISTS (SELECT 1 FROM projects WHERE id = ? AND status = 'active')", projectID,
	).Scan(&exists).Error; err != nil {
		return fmt.Errorf("check active project: %w", err)
	}
	if !exists {
		return fmt.Errorf("%w: active project", ErrExternalAPINotFound)
	}
	return nil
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
		return "", fmt.Errorf("%w: active network", ErrExternalAPINotFound)
	}
	return chainCode, nil
}

func normalizeAddressType(chainCode, requested string) (string, error) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	switch {
	case chainCode == "bitcoin":
		if requested == "" {
			return "p2tr", nil
		}
		if requested == "p2wpkh" {
			return "bech32", nil
		}
		switch requested {
		case "p2pkh", "p2sh", "bech32", "p2tr":
			return requested, nil
		default:
			return "", fmt.Errorf("%w: unsupported Bitcoin address type", ErrExternalAPIInvalid)
		}
	case chainCode == "ethereum" || chainCode == "bsc" || strings.HasPrefix(chainCode, "evm-"):
		return fixedAddressType(requested, "evm_hex")
	case chainCode == "tron":
		return fixedAddressType(requested, "tron_base58check")
	case chainCode == "solana":
		return fixedAddressType(requested, "solana_base58")
	case chainCode == "xrpl":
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
		return nil, fmt.Errorf("%w: one or more deposit assets", ErrAssetUnavailable)
	}
	for _, row := range rows {
		capability := runtimeCapabilities[runtimeAssetCapabilityKey{
			networkID: networkID,
			standard:  row.Standard,
		}]
		if !capability.DepositEnabled {
			return nil, fmt.Errorf("%w: deposit asset runtime", ErrAssetUnavailable)
		}
		// Asset-exact, not standard-exact. An asset admitted since this process
		// composed carries the superseding revision, and none of this process's
		// decoders can see it — the deposit address would be handed out and
		// every payment to it ignored. Enablement waits for the restart that
		// pins the new revision.
		if row.AllowlistRevision != capability.AllowlistRevision {
			return nil, fmt.Errorf(
				"%w: deposit asset runtime is pinned to allowlist revision %d, asset is at %d",
				ErrAssetUnavailable, capability.AllowlistRevision, row.AllowlistRevision)
		}
		revisions[row.ID] = row.AllowlistRevision
	}
	return revisions, nil
}

type withdrawalAsset struct {
	NetworkID         uuid.UUID
	ChainCode         string
	Network           models.BlockchainNetwork
	Standard          models.AssetStandard
	AmountModel       ledger.AmountModel
	Decimals          *int
	AllowlistRevision int64
}

func loadWithdrawalAsset(tx *gorm.DB, assetID uuid.UUID, enabledNetworkIDs []uuid.UUID, runtimeCapabilities map[runtimeAssetCapabilityKey]RuntimeAssetCapability) (withdrawalAsset, error) {
	var asset withdrawalAsset
	result := tx.Table("chain_assets AS asset").
		Select(`asset.blockchain_id AS network_id, chain.code AS chain_code,
			blockchain.network, asset.standard, asset.amount_model, asset.decimals,
			state.allowlist_revision`).
		Joins(`JOIN chain_asset_states AS state
			ON state.chain_asset_id = asset.id
			AND state.blockchain_id = asset.blockchain_id`).
		Joins("JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id").
		Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
		Where(`asset.id = ? AND asset.blockchain_id IN ? AND chain.is_active
			AND state.state = 'active' AND state.withdraw_enabled`, assetID, enabledNetworkIDs).
		Limit(1).Scan(&asset)
	if result.Error != nil {
		return withdrawalAsset{}, result.Error
	}
	if result.RowsAffected == 0 {
		return withdrawalAsset{}, fmt.Errorf("%w: withdrawal asset", ErrAssetUnavailable)
	}
	capability := runtimeCapabilities[runtimeAssetCapabilityKey{
		networkID: asset.NetworkID,
		standard:  asset.Standard,
	}]
	if !capability.WithdrawalEnabled {
		return withdrawalAsset{}, fmt.Errorf("%w: withdrawal asset runtime", ErrAssetUnavailable)
	}
	// The outbound selectors require a withdrawal's revision to equal the newest
	// activated one AND the network checkpoint's. A withdrawal created at a
	// revision this process is not pinned to is one no worker of this process can
	// ever claim: it would sit queued, holding a reservation, indefinitely.
	if asset.AllowlistRevision != capability.AllowlistRevision {
		return withdrawalAsset{}, fmt.Errorf(
			"%w: withdrawal asset runtime is pinned to allowlist revision %d, asset is at %d",
			ErrAssetUnavailable, capability.AllowlistRevision, asset.AllowlistRevision)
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

func validateAssetAmount(amount ledger.ExactAmount, model ledger.AmountModel, decimals *int) error {
	switch model {
	case ledger.AmountModelAtomicInteger:
		if decimals == nil || *decimals < 0 {
			return fmt.Errorf("%w: missing atomic decimals", ErrAmountPrecision)
		}
		if _, err := amount.AtomicUnits(uint32(*decimals)); err != nil {
			return fmt.Errorf("%w: %v", ErrAmountPrecision, err)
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

// createProcessingClaim leaves every timestamp to the database clock:
// created_at and updated_at take their defaults, expires_at is stamped in SQL,
// so the row's CHECKs and the reap in loadIdempotency compare like with like.
func createProcessingClaim(tx *gorm.DB, projectID uuid.UUID, claim IdempotencyClaim) error {
	return tx.Model(&models.IdempotencyKey{}).Create(map[string]any{
		"id":                     uuid.New(),
		"project_id":             projectID,
		"api_key_id":             claim.APIKeyID,
		"idempotency_key":        claim.Key,
		"operation":              claim.Operation,
		"request_hash":           claim.RequestHash[:],
		"request_hash_algorithm": "sha256",
		"status":                 models.IdempotencyStatusProcessing,
		"expires_at":             gorm.Expr("clock_timestamp() + make_interval(secs => ?)", idempotencyTTL.Seconds()),
	}).Error
}

func loadIdempotency(tx *gorm.DB, projectID uuid.UUID, claim IdempotencyClaim, lock bool) (StoredCommandResponse, bool, error) {
	query := tx.Where("project_id = ? AND idempotency_key = ?", projectID, claim.Key)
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
	if row.Operation != claim.Operation || !bytes.Equal(row.RequestHash, claim.RequestHash[:]) {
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

func completeClaim(tx *gorm.DB, projectID uuid.UUID, key, resourceType string, response StoredCommandResponse) error {
	headers, err := json.Marshal(response.Headers)
	if err != nil {
		return err
	}
	status := response.StatusCode
	result := tx.Model(&models.IdempotencyKey{}).
		Where("project_id = ? AND idempotency_key = ? AND status = ?", projectID, key, models.IdempotencyStatusProcessing).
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
		FeePolicy          string                     `json:"fee_policy"`
		Status             string                     `json:"status"`
		LastSettledStatus  models.WithdrawalStatus    `json:"last_settled_status"`
		ChainTransactionID *uuid.UUID                 `json:"chain_transaction_id"`
		TxHash             *string                    `json:"tx_hash"`
		Failure            *ExternalFailure           `json:"failure"`
		Transaction        *ExternalTransactionRecord `json:"transaction"`
		CompletedAt        *time.Time                 `json:"completed_at"`
		CreatedAt          time.Time                  `json:"created_at"`
		UpdatedAt          time.Time                  `json:"updated_at"`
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
		FeePolicy: record.FeePolicy, Status: effectiveStatus, LastSettledStatus: lastSettledStatus,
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

func createOutboxEvent(tx *gorm.DB, projectID uuid.UUID, eventType, aggregateType string, aggregateID uuid.UUID, payload []byte, occurredAt time.Time) error {
	deduplicationKey := aggregateType + ":" + aggregateID.String() + ":" + eventType
	row := models.OutboxEvent{
		ID:               uuid.New(),
		ProjectID:        &projectID,
		DeduplicationKey: deduplicationKey,
		EventType:        eventType,
		AggregateType:    aggregateType,
		AggregateID:      aggregateID.String(),
		SchemaVersion:    1,
		Payload:          datatypes.JSON(payload),
		OccurredAt:       occurredAt,
		AvailableAt:      occurredAt,
		CreatedAt:        occurredAt,
	}
	return tx.Omit(clause.Associations).Create(&row).Error
}

func externalTransactionQuery(db *gorm.DB, projectID uuid.UUID) *gorm.DB {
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
			  AND role_visibility.project_id = ?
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
	`, projectID)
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

func (s *SQLExternalAPIStore) listDepositWalletsUnpaginated(ctx context.Context, projectID, id uuid.UUID) ([]DepositWalletRecord, error) {
	if err := s.ensureActiveProject(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	var records []DepositWalletRecord
	if err := s.db.WithContext(ctx).Table("deposit_wallets AS wallet").
		Select(`
			wallet.id, wallet.project_id, wallet.blockchain_id AS network_id,
			wallet.wallet_id, wallet.external_id, wallet.requested_address_type,
			wallet.address, wallet.actual_address_type,
			wallet.routing_tag::text AS routing_tag, wallet.status,
			wallet.history_sync_status, wallet.history_sync_failure_code,
			wallet.history_sync_failure_message, wallet.history_sync_failure_retryable,
			wallet.history_sync_completed_at, wallet.failure_code,
			wallet.failure_message, wallet.failure_retryable,
			wallet.created_at, wallet.updated_at
		`).Where("wallet.project_id = ? AND wallet.id = ?", projectID, id).
		Limit(1).Scan(&records).Error; err != nil {
		return nil, fmt.Errorf("get deposit wallet: %w", err)
	}
	if err := s.loadDepositAssetIDs(ctx, projectID, records); err != nil {
		return nil, err
	}
	hydrateDepositFailures(records)
	return records, nil
}

func (s *SQLExternalAPIStore) loadDepositAssetIDs(ctx context.Context, projectID uuid.UUID, records []DepositWalletRecord) error {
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
		Where("wallet.project_id = ? AND requested.deposit_wallet_id IN ?", projectID, ids).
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
		errors.Is(err, ErrAssetUnavailable) || errors.Is(err, ErrAmountPrecision) {
		return err
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
		return fmt.Errorf("%w: %s", ErrExternalAPIConflict, pgErr.ConstraintName)
	}
	return err
}
