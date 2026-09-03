package repositories_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var defaultExternalProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

const externalBitcoinSignetP2WPKH = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"

type externalAssetFixture struct {
	NetworkID uuid.UUID
	AssetID   uuid.UUID
	CoinID    uuid.UUID
}

func seedExternalAssetFixture(t *testing.T, db *gorm.DB, chainCode string, decimals *int, amountModel ledger.AmountModel) externalAssetFixture {
	t.Helper()

	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "external-" + uuid.NewString(), Name: "External asset", Symbol: "EXT", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed external coin: %v", err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: chainCode, Name: chainCode, Symbol: "EXT", NativeCoinID: &coinID, IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed external chain: %v", err)
	}
	networkID := uuid.New()
	network := models.BlockchainNetwork("EXTERNAL_TEST")
	switch chainCode {
	case "bitcoin":
		network = models.BlockchainNetwork(models.BitcoinSignet)
	case "ethereum":
		network = models.BlockchainNetwork(models.EthereumTestnetSepolia)
	case "bsc":
		network = models.BlockchainNetwork(models.BSCTestnet)
	case "tron":
		network = models.BlockchainNetwork(models.TronTestnetNile)
	case "solana":
		network = models.BlockchainNetwork(models.SolanaDevnet)
	case "xrpl":
		network = models.BlockchainNetwork(models.XRPLTestnet)
	}
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: networkID, ChainID: chainID, Name: chainCode + " test", Symbol: "EXT", Network: network,
	}).Error; err != nil {
		t.Fatalf("seed external network: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: networkID,
		Revision:     1,
		Manifest:     datatypes.JSON([]byte(`[]`)),
		AssetCount:   0,
		ContentHash:  "sha256:external-" + networkID.String(),
		CreatedBy:    "external-api-test",
		ActivatedAt:  time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("seed external allowlist: %v", err)
	}
	assetID := uuid.New()
	assetKey := "native"
	standard := models.AssetStandardNative
	identity := datatypes.JSON([]byte(`{"kind":"native"}`))
	if amountModel == ledger.AmountModelXRPLDecimal {
		assetKey = "xrpl:USD:rExternalIssuer"
		standard = models.AssetStandardXRPLIssued
		identity = datatypes.JSON([]byte(`{"currency":"USD","issuer":"rExternalIssuer"}`))
	}
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: networkID, AssetKey: assetKey,
		Standard: standard, AmountModel: amountModel, Decimals: decimals,
		Identity: identity, RegisteredRevision: 1,
	}).Error; err != nil {
		t.Fatalf("seed external canonical asset: %v", err)
	}
	verifiedPosition := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: networkID,
		State: models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true, SweepEnabled: true,
		AllowlistRevision: 1, VerifiedPosition: &verifiedPosition,
		Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed external asset state: %v", err)
	}
	return externalAssetFixture{NetworkID: networkID, AssetID: assetID, CoinID: coinID}
}

func newExternalStore(t *testing.T, db *gorm.DB, enabledNetworkIDs ...uuid.UUID) *repositories.SQLExternalAPIStore {
	t.Helper()
	capabilities := make(map[uuid.UUID]string, len(enabledNetworkIDs))
	for _, networkID := range enabledNetworkIDs {
		var chainCode string
		if err := db.Table("blockchains AS blockchain").
			Select("chain.code").
			Joins("JOIN chains AS chain ON chain.id = blockchain.chain_id").
			Where("blockchain.id = ?", networkID).
			Scan(&chainCode).Error; err != nil {
			t.Fatalf("resolve test wallet capability: %v", err)
		}
		switch chainCode {
		case "bitcoin":
			capabilities[networkID] = "p2tr"
		case "ethereum", "bsc":
			capabilities[networkID] = "evm_hex"
		case "tron":
			capabilities[networkID] = "tron_base58check"
		case "solana":
			capabilities[networkID] = "solana_base58"
		case "xrpl":
			capabilities[networkID] = "xrpl_classic"
		default:
			if strings.HasPrefix(chainCode, "evm-") {
				capabilities[networkID] = "evm_hex"
			} else {
				t.Fatalf("no test wallet capability for chain %q", chainCode)
			}
		}
	}
	store, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(db), enabledNetworkIDs, capabilities,
		testRuntimeAssetCapabilities(t, db, enabledNetworkIDs),
	)
	if err != nil {
		t.Fatalf("construct external API store: %v", err)
	}
	return store
}

func newExternalStoreWithCapabilities(t *testing.T, db *gorm.DB, capabilities map[uuid.UUID]string, enabledNetworkIDs ...uuid.UUID) *repositories.SQLExternalAPIStore {
	t.Helper()
	store, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(db), enabledNetworkIDs, capabilities,
		testRuntimeAssetCapabilities(t, db, enabledNetworkIDs),
	)
	if err != nil {
		t.Fatalf("construct external API store with capabilities: %v", err)
	}
	return store
}

func testRuntimeAssetCapabilities(t *testing.T, db *gorm.DB, networkIDs []uuid.UUID) []repositories.RuntimeAssetCapability {
	t.Helper()
	if len(networkIDs) == 0 {
		return nil
	}
	var assets []struct {
		NetworkID uuid.UUID
		Standard  models.AssetStandard
		// One capability covers a whole (network, standard), but the sweep half of
		// it is asset-exact, so the keys have to be carried per group rather than
		// per row.
		AssetKeys string
	}
	if err := db.Table("chain_assets").
		Select("blockchain_id AS network_id, standard, string_agg(asset_key, ',') AS asset_keys").
		Where("blockchain_id IN ?", networkIDs).
		Group("blockchain_id, standard").
		Scan(&assets).Error; err != nil {
		t.Fatalf("resolve test runtime asset capabilities: %v", err)
	}
	capabilities := make([]repositories.RuntimeAssetCapability, 0, len(assets))
	for _, asset := range assets {
		capabilities = append(capabilities, repositories.RuntimeAssetCapability{
			NetworkID:         asset.NetworkID,
			Standard:          asset.Standard,
			AllowlistRevision: testPinnedAllowlistRevision(t, db, asset.NetworkID),
			DepositEnabled:    true,
			WithdrawalEnabled: true,
			SweepEnabled:      true,
			// The sweep capability is asset-exact, so a fixture that advertises it
			// must name the asset it advertises it FOR. Naming this asset's own key
			// keeps these tests studying what they were written to study; the tests
			// that exercise the exactness itself are in
			// external_api_runtime_capability_test.go.
			SweepAssetKeys: strings.Split(asset.AssetKeys, ","),
		})
	}
	return capabilities
}

// testPinnedAllowlistRevision stands in for the revision a chain module pins at
// Provision: the one its assets are actually at. A store built with any other
// number refuses every command on the network, which is the gate working — see
// TestExternalAPIRefusesAnAssetPastThePinnedAllowlistRevision.
func testPinnedAllowlistRevision(t *testing.T, db *gorm.DB, networkID uuid.UUID) int64 {
	t.Helper()
	var revision int64
	if err := db.Raw(`
		SELECT COALESCE(max(allowlist_revision), 0)
		  FROM chain_asset_states WHERE blockchain_id = ?
	`, networkID).Scan(&revision).Error; err != nil {
		t.Fatalf("read the pinned allowlist revision: %v", err)
	}
	if revision <= 0 {
		// A fixture with no asset state has no asset to admit either, so any
		// positive revision serves; 1 is what canonical provisioning seeds.
		return 1
	}
	return revision
}

func externalClaim(label string) repositories.IdempotencyClaim {
	hash := sha256.Sum256([]byte(label))
	return repositories.IdempotencyClaim{
		Key: label, Operation: "POST /api/v1/test", RequestHash: hash,
		ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}
}

func seedBalanceWallet(
	t *testing.T,
	db *gorm.DB,
	projectID, networkID uuid.UUID,
	assetIDs ...uuid.UUID,
) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	walletID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, ProjectID: projectID, BlockchainID: networkID,
		ExternalID: "balance-" + walletID.String(), RequestedAddressType: "evm_hex",
		Status: models.DepositWalletStatusQueued, HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "external-balance-test",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed balance wallet: %v", err)
	}
	for _, assetID := range assetIDs {
		if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
			DepositWalletID: walletID, BlockchainID: networkID,
			ChainAssetID: assetID, AllowlistRevision: 1, CreatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed balance wallet asset %s: %v", assetID, err)
		}
	}
	return walletID
}

func debitOutboundAdjustment(
	t *testing.T,
	db *gorm.DB,
	account models.ProjectAssetAccount,
	amount string,
) models.ProjectAssetPosting {
	t.Helper()
	now := time.Now().UTC()
	exact := ledger.MustParseExactAmount(amount)
	auditID := createOutboundAudit(t, db, "outbound.balance.debit")
	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		ProjectID: account.ProjectID, BlockchainID: account.BlockchainID,
		ChainAssetID: account.ChainAssetID,
		Direction:    models.ProjectAssetPostingDirectionDebit,
		Amount:       exact, RawAmount: exact.String(),
		Role:         models.ProjectAssetPostingRoleAdjustment,
		SourceType:   models.ProjectAssetPostingSourceOperatorAdjustment,
		AuditEventID: &auditID, CreatedBy: "external-balance-test", EffectiveAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&posting).Error; err != nil {
		t.Fatalf("debit outbound account: %v", err)
	}
	return posting
}

func consumeBalanceReservation(
	t *testing.T,
	db *gorm.DB,
	fixture outboundAssetFixture,
	account models.ProjectAssetAccount,
	amount string,
) {
	t.Helper()
	const owner = "external-balance-worker"
	withdrawal := createOutboundWithdrawal(t, db, fixture, account.ChainAssetID, amount)
	fence := claimOutboundWithdrawal(t, db, withdrawal.ID, owner)
	reservation := newOutboundReservation(
		account, withdrawal, models.WithdrawalReservationPurposePrincipal, amount, fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&reservation).Error; err != nil {
		t.Fatalf("create reservation to consume: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	exact := ledger.MustParseExactAmount(amount)
	if err := db.Omit(clause.Associations).Create(&models.ChainSignerBinding{
		BlockchainID: fixture.BlockchainID, SignerProfile: "external-balance-test",
		DerivationScheme: "bip44", CoinType: 60, MainAddress: outboundSettlementSigner,
		MainDerivationPath: "m/44'/60'/0'/0/0", ActivatedAt: now,
		CreatedBy: "external-balance-test", ChangeReason: "settlement fixture", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create balance settlement signer binding: %v", err)
	}
	txHash := "0x" + strings.Repeat("c", 64)
	if err := db.Model(&models.OutboundWithdrawalLease{}).Where("id = ?", withdrawal.ID).Updates(map[string]any{
		"status":            models.WithdrawalStatusBroadcast,
		"tx_hash":           txHash,
		"broadcast_at":      now,
		"lease_owner":       nil,
		"lease_acquired_at": nil,
		"lease_expires_at":  nil,
		"updated_at":        now,
	}).Error; err != nil {
		t.Fatalf("mark consumed-reservation withdrawal broadcast: %v", err)
	}

	policyID := uuid.New()
	required := int64(1)
	createConfirmationPolicy(
		t, db, policyID, fixture.BlockchainID, 1,
		models.ConfirmationPolicyModeCount, &required, nil,
	)
	inclusion := int64(1)
	progress := int16(100)
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID, Position: inclusion,
		BlockHash: &txHash, Status: models.ChainBlockStatusCanonical,
		Finality: models.ChainFinalityConfirmed, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&block).Error; err != nil {
		t.Fatalf("create consumed-reservation block: %v", err)
	}
	succeeded := true
	sender := outboundSettlementSigner
	transaction := models.ChainTransaction{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID, TxHash: txHash,
		InclusionBlockID: &block.ID, InclusionPosition: &inclusion, InclusionBlockHash: &txHash,
		State: models.ChainTransactionStateConfirmed, Succeeded: &succeeded, SenderAddress: &sender,
		EffectivePolicyID: policyID, EffectivePolicyVersion: 1,
		ConfirmationMode:          models.ConfirmationPolicyModeCount,
		RequiredConfirmationCount: &required, CurrentConfirmationCount: &required,
		RemainingConfirmationCount: externalPtr(int64(0)), ProgressPercent: &progress,
		RequiredPosition: &inclusion, ProcessedPosition: &inclusion,
		ConfirmationCalculatedAt: now, ScannerStale: false,
		ConfirmedAt: &now, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
		t.Fatalf("create consumed-reservation transaction: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransaction{
		ProjectID: defaultExternalProjectID, ChainTransactionID: transaction.ID,
		BlockchainID: fixture.BlockchainID, Source: models.ProjectTransactionSourceWithdrawal,
		CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create consumed-reservation project visibility: %v", err)
	}
	var decimals int
	if err := db.Raw("SELECT decimals FROM chain_assets WHERE id = ?", account.ChainAssetID).
		Scan(&decimals).Error; err != nil {
		t.Fatalf("load balance settlement asset decimals: %v", err)
	}
	atomic, err := exact.AtomicUnits(uint32(decimals))
	if err != nil {
		t.Fatalf("convert balance settlement amount: %v", err)
	}
	event := models.ChainEvent{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID,
		ChainTransactionID: &transaction.ID, BlockID: &block.ID,
		BlockPosition: &inclusion, BlockHash: &txHash,
		EventKey: "evm:" + txHash + ":transfer", TxID: txHash,
		EventKind: "evm_erc20_transfer", Source: models.ChainEventSourceNode,
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityConfirmed,
		AllowlistRevision: 1, EventTime: &now, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&event).Error; err != nil {
		t.Fatalf("create consumed-reservation transfer event: %v", err)
	}
	effects := []models.ChainEffect{
		{
			ID: uuid.New(), BlockchainID: fixture.BlockchainID, EventID: event.ID,
			EffectKey: "from:" + outboundSettlementSigner, EffectIndex: 0,
			ChainAssetID: account.ChainAssetID, Address: outboundSettlementSigner,
			Amount: exact.Neg(), RawAmount: "-" + atomic.String(),
			Kind: models.ChainEffectKindBalanceDelta, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
		},
		{
			ID: uuid.New(), BlockchainID: fixture.BlockchainID, EventID: event.ID,
			EffectKey: "to:" + strings.ToLower(withdrawal.DestinationAddress), EffectIndex: 1,
			ChainAssetID: account.ChainAssetID, Address: strings.ToLower(withdrawal.DestinationAddress),
			Amount: exact, RawAmount: atomic.String(),
			Kind: models.ChainEffectKindBalanceDelta, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
		},
	}
	if err := db.Omit(clause.Associations).Create(&effects).Error; err != nil {
		t.Fatalf("create consumed-reservation transfer effects: %v", err)
	}
	if err := db.Model(&models.OutboundWithdrawalLease{}).Where("id = ?", withdrawal.ID).Updates(map[string]any{
		"status":               models.WithdrawalStatusConfirmed,
		"chain_transaction_id": transaction.ID,
		"completed_at":         now,
		"updated_at":           now,
	}).Error; err != nil {
		t.Fatalf("confirm consumed-reservation withdrawal: %v", err)
	}

	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		ProjectID: account.ProjectID, BlockchainID: account.BlockchainID,
		ChainAssetID: account.ChainAssetID,
		Direction:    models.ProjectAssetPostingDirectionDebit,
		Amount:       exact, RawAmount: exact.String(),
		Role:         models.ProjectAssetPostingRolePrincipal,
		SourceType:   models.ProjectAssetPostingSourceWithdrawalSettlement,
		WithdrawalID: &withdrawal.ID, CreatedBy: owner, EffectiveAt: now, CreatedAt: now,
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Omit(clause.Associations).Create(&posting).Error; err != nil {
			return err
		}
		return tx.Model(&models.WithdrawalReservation{}).Where("id = ?", reservation.ID).Updates(map[string]any{
			"status":                models.WithdrawalReservationStatusConsumed,
			"settlement_posting_id": posting.ID,
			"terminal_at":           now,
			"updated_at":            now,
		}).Error
	}); err != nil {
		t.Fatalf("settle and consume balance reservation: %v", err)
	}
}

func externalPtr[T any](value T) *T { return &value }

// TestTheExternalAPISchemaAndDefaultProjectAreInstalled.
//
// V1 is deliberately single-tenant, and the deterministic default project is what
// keeps bootstrap API keys project-scoped instead of hiding an implicit tenant in
// application code. It is seeded by a migration, so it must exist on a fresh install
// with no application having run.
//
// The provenance marker names the migration that CREATED the row, and its only
// consumer is that migration's own rollback, which uses it to delete just its own
// row. G0 moved the seed from migration 6 to baseline version 8, so the marker moved
// with it — a marker naming a migration that no longer exists would make that
// rollback guarantee unmatchable. This was the one declared data difference
// between the audited stream and the compact baseline.
func TestTheExternalAPISchemaAndDefaultProjectAreInstalled(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	var project models.Project
	if err := db.First(&project, "id = ?", defaultExternalProjectID).Error; err != nil {
		t.Fatalf("load deterministic default project: %v", err)
	}
	if project.Slug != "default" || project.Status != models.ProjectStatusActive ||
		!bytes.Contains(project.Metadata,
			[]byte("migration:8_functions_triggers_views_constraints_grants")) {
		t.Fatalf("default project = %#v", project)
	}
}

func TestExternalAPIWalletIdempotencyConcurrencyAndProjectIsolation(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := newExternalStore(t, db, fixture.NetworkID)
	claim := externalClaim("wallet-concurrent-" + uuid.NewString())
	params := repositories.CreateDepositWalletParams{
		NetworkID: fixture.NetworkID, ExternalID: "order-48291", AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "bootstrap-key",
	}

	const callers = 12
	responses := make(chan repositories.StoredCommandResponse, callers)
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			response, err := store.CreateQueuedDepositWallet(context.Background(), defaultExternalProjectID, claim, params)
			responses <- response
			errs <- err
		}()
	}
	wg.Wait()
	close(responses)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent wallet command: %v", err)
		}
	}

	var resourceID uuid.UUID
	fresh := 0
	for response := range responses {
		if response.StatusCode != 202 || response.Headers["Location"] == "" {
			t.Fatalf("wallet response = %#v", response)
		}
		if resourceID == uuid.Nil {
			resourceID = response.ResourceID
		} else if response.ResourceID != resourceID {
			t.Fatalf("idempotency allocated %s and %s", resourceID, response.ResourceID)
		}
		if !response.Replayed {
			fresh++
		}
		var body struct {
			AddressType string      `json:"address_type"`
			AssetIDs    []uuid.UUID `json:"asset_ids"`
		}
		if err := json.Unmarshal(response.Body, &body); err != nil {
			t.Fatalf("decode wallet response: %v", err)
		}
		if body.AddressType != "p2tr" || len(body.AssetIDs) != 1 || body.AssetIDs[0] != fixture.AssetID {
			t.Fatalf("wallet response body = %#v", body)
		}
	}
	if fresh != 1 {
		t.Fatalf("fresh idempotency responses = %d, want 1", fresh)
	}

	for table, want := range map[string]int64{
		"deposit_wallets":                 1,
		"deposit_wallet_requested_assets": 1,
		"idempotency_keys":                1,
		"outbox_events":                   1,
	} {
		var got int64
		if err := db.Table(table).Count(&got).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if got != want {
			t.Fatalf("%s rows = %d, want %d", table, got, want)
		}
	}

	wallet, err := store.GetDepositWallet(context.Background(), defaultExternalProjectID, resourceID)
	if err != nil {
		t.Fatalf("get queued wallet: %v", err)
	}
	if wallet.RequestedAddressType != "p2tr" || len(wallet.AssetIDs) != 1 {
		t.Fatalf("queued wallet = %#v", wallet)
	}
	transactions, err := store.ListTransactions(
		context.Background(), defaultExternalProjectID,
		repositories.TransactionListQuery{WalletID: &resourceID, Limit: 10},
	)
	if err != nil || len(transactions) != 0 {
		t.Fatalf("queued wallet transaction page = %#v, %v", transactions, err)
	}
	otherProject := seedDurableProject(t, db, "external-wallet-isolation")
	if _, err := store.GetDepositWallet(context.Background(), otherProject.ID, resourceID); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("cross-project wallet error = %v", err)
	}
	if _, err := store.ListTransactions(
		context.Background(), otherProject.ID,
		repositories.TransactionListQuery{WalletID: &resourceID, Limit: 10},
	); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("cross-project wallet transaction filter error = %v", err)
	}

	conflicting := claim
	conflicting.RequestHash = sha256.Sum256([]byte("different wallet payload"))
	if _, err := store.CreateQueuedDepositWallet(context.Background(), defaultExternalProjectID, conflicting, params); !errors.Is(err, repositories.ErrIdempotencyConflict) {
		t.Fatalf("different idempotency payload error = %v", err)
	}

	wrongAddressClaim := externalClaim("wallet-wrong-address-" + uuid.NewString())
	wrongAddress := params
	wrongAddress.ExternalID = "wrong-address-family"
	wrongAddress.AddressType = "tron_base58check"
	if _, err := store.CreateQueuedDepositWallet(context.Background(), defaultExternalProjectID, wrongAddressClaim, wrongAddress); !errors.Is(err, repositories.ErrExternalAPIInvalid) {
		t.Fatalf("cross-family address type error = %v", err)
	}
}

// TestExternalAPIProjectBalancesUseExactProjectLedgerAndOnlyActiveHolds.
//
// The resource is selected by network and every number in it is the project's.
// The wallet-scoped v1 contract was removed rather than reinterpreted: holds
// name the project account, never a deposit wallet, so a per-wallet confirmed
// against a project-wide held would misreport in both directions.
func TestExternalAPIProjectBalancesUseExactProjectLedgerAndOnlyActiveHolds(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	store := newExternalStore(t, db, fixture.BlockchainID)
	seedBalanceWallet(
		t, db, defaultExternalProjectID, fixture.BlockchainID,
		fixture.NativeAssetID, fixture.TokenAssetID,
	)

	tokenAccount := createOutboundAccount(t, db, fixture, fixture.TokenAssetID)
	creditOutboundAccount(t, db, tokenAccount, ledger.MustParseExactAmount("100.123456"))
	debitOutboundAdjustment(t, db, tokenAccount, "10")

	const activeOwner = "external-balance-active"
	activeWithdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "25.123456")
	activeFence := claimOutboundWithdrawal(t, db, activeWithdrawal.ID, activeOwner)
	active := newOutboundReservation(
		tokenAccount, activeWithdrawal, models.WithdrawalReservationPurposePrincipal,
		"25.123456", activeFence, activeOwner,
	)
	if err := db.Omit(clause.Associations).Create(&active).Error; err != nil {
		t.Fatalf("create active balance hold: %v", err)
	}

	const releasedOwner = "external-balance-released"
	releasedWithdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "5")
	releasedFence := claimOutboundWithdrawal(t, db, releasedWithdrawal.ID, releasedOwner)
	released := newOutboundReservation(
		tokenAccount, releasedWithdrawal, models.WithdrawalReservationPurposePrincipal,
		"5", releasedFence, releasedOwner,
	)
	if err := db.Omit(clause.Associations).Create(&released).Error; err != nil {
		t.Fatalf("create balance hold to release: %v", err)
	}
	releasedAt := time.Now().UTC()
	if err := db.Model(&models.WithdrawalReservation{}).Where("id = ?", released.ID).Updates(map[string]any{
		"status":              models.WithdrawalReservationStatusReleased,
		"release_reason_code": "request_cancelled",
		"released_by":         releasedOwner,
		"terminal_at":         releasedAt,
		"updated_at":          releasedAt,
	}).Error; err != nil {
		t.Fatalf("release balance hold: %v", err)
	}

	consumeBalanceReservation(t, db, fixture, tokenAccount, "4")

	records, err := store.GetProjectBalances(
		context.Background(), defaultExternalProjectID, fixture.BlockchainID,
	)
	if err != nil {
		t.Fatalf("read exact project balances: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("balance rows = %#v, want requested native zero plus token", records)
	}
	if records[0].ChainAssetID.String() > records[1].ChainAssetID.String() {
		t.Fatalf("balance rows are not ordered by asset UUID: %#v", records)
	}
	byAsset := make(map[uuid.UUID]repositories.ExternalProjectBalanceRecord, len(records))
	for _, record := range records {
		if record.NetworkID != fixture.BlockchainID {
			t.Fatalf("balance network = %s, want %s", record.NetworkID, fixture.BlockchainID)
		}
		byAsset[record.ChainAssetID] = record
	}
	native := byAsset[fixture.NativeAssetID]
	if native.Confirmed.String() != "0" || native.Held.String() != "0" || native.Available.String() != "0" {
		t.Fatalf("requested zero native balance = %#v", native)
	}
	token := byAsset[fixture.TokenAssetID]
	if token.Confirmed.String() != "86.123456" || token.Held.String() != "25.123456" ||
		token.Available.String() != "61" {
		t.Fatalf("token confirmed/held/available = %s/%s/%s, want 86.123456/25.123456/61",
			token.Confirmed.String(), token.Held.String(), token.Available.String())
	}

	// A network the project has never touched answers with zeroes for nothing,
	// not with another network's numbers.
	otherNetwork := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	emptyRecords, err := store.GetProjectBalances(
		context.Background(), defaultExternalProjectID, otherNetwork.NetworkID,
	)
	if err != nil || len(emptyRecords) != 0 {
		t.Fatalf("unused network balances = %#v, err=%v", emptyRecords, err)
	}

	// An unknown network is a 404, so a typo cannot silently read as "you hold
	// nothing here".
	if _, err := store.GetProjectBalances(
		context.Background(), defaultExternalProjectID, uuid.New(),
	); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("unknown network balance error = %v", err)
	}

	otherProject := seedDurableProject(t, db, "external-balance-isolation")
	otherRecords, err := store.GetProjectBalances(
		context.Background(), otherProject.ID, fixture.BlockchainID,
	)
	if err != nil {
		t.Fatalf("read other project balances: %v", err)
	}
	for _, record := range otherRecords {
		if record.Confirmed.String() != "0" || record.Held.String() != "0" {
			t.Fatalf("another project observed this project's custody: %#v", record)
		}
	}
}

func TestExternalAPIWithdrawalDerivesNetworkAndPreservesExactAmount(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := newExternalStore(t, db, fixture.NetworkID)
	amount := ledger.MustParseExactAmount("1.23000000")
	claim := externalClaim("withdrawal-" + uuid.NewString())

	response, err := store.CreateQueuedWithdrawal(context.Background(), defaultExternalProjectID, claim, repositories.CreateWithdrawalParams{
		AssetID: fixture.AssetID, Amount: amount,
		DestinationAddress: strings.ToUpper(externalBitcoinSignetP2WPKH), DestinationType: "address",
		FeePolicy: "normal", RequestedBy: "bootstrap-key",
	})
	if err != nil {
		t.Fatalf("create queued withdrawal: %v", err)
	}
	if response.StatusCode != 202 || response.Headers["Location"] != "/api/v1/withdrawals/"+response.ResourceID.String() {
		t.Fatalf("withdrawal response = %#v", response)
	}
	var body struct {
		NetworkID uuid.UUID `json:"network_id"`
		Amount    string    `json:"amount"`
	}
	if err := json.Unmarshal(response.Body, &body); err != nil {
		t.Fatalf("decode withdrawal response: %v", err)
	}
	if body.NetworkID != fixture.NetworkID || body.Amount != "1.23" {
		t.Fatalf("withdrawal body = %#v", body)
	}

	withdrawal, err := store.GetWithdrawal(context.Background(), defaultExternalProjectID, response.ResourceID)
	if err != nil {
		t.Fatalf("get withdrawal: %v", err)
	}
	if withdrawal.NetworkID != fixture.NetworkID || withdrawal.Amount.String() != "1.23" ||
		withdrawal.DestinationAddress != externalBitcoinSignetP2WPKH || withdrawal.Transaction != nil {
		t.Fatalf("stored withdrawal = %#v", withdrawal)
	}
	otherProject := seedDurableProject(t, db, "external-withdrawal-isolation")
	if _, err := store.GetWithdrawal(context.Background(), otherProject.ID, response.ResourceID); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("cross-project withdrawal error = %v", err)
	}

	precisionClaim := externalClaim("withdrawal-precision-" + uuid.NewString())
	if _, err := store.CreateQueuedWithdrawal(context.Background(), defaultExternalProjectID, precisionClaim, repositories.CreateWithdrawalParams{
		AssetID: fixture.AssetID, Amount: ledger.MustParseExactAmount("0.000000001"),
		DestinationAddress: externalBitcoinSignetP2WPKH, DestinationType: "address",
		FeePolicy: "normal", RequestedBy: "bootstrap-key",
	}); !errors.Is(err, repositories.ErrAmountPrecision) {
		t.Fatalf("excess precision error = %v", err)
	}
}

func TestExternalAPIInvalidDestinationCreatesNoDurableCommandArtifacts(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := newExternalStore(t, db, fixture.NetworkID)

	tables := []string{"withdrawals", "idempotency_keys", "outbox_events"}
	before := make(map[string]int64, len(tables))
	for _, table := range tables {
		var count int64
		if err := db.Table(table).Count(&count).Error; err != nil {
			t.Fatalf("count %s before invalid withdrawal: %v", table, err)
		}
		before[table] = count
	}

	_, err := store.CreateQueuedWithdrawal(
		context.Background(),
		defaultExternalProjectID,
		externalClaim("invalid-destination-"+uuid.NewString()),
		repositories.CreateWithdrawalParams{
			AssetID: fixture.AssetID, Amount: ledger.MustParseExactAmount("1"),
			DestinationAddress: "bc1p-not-a-valid-address", DestinationType: "address",
			FeePolicy: "normal", RequestedBy: "bootstrap-key",
		},
	)
	if !errors.Is(err, repositories.ErrExternalAPIInvalid) {
		t.Fatalf("invalid destination error = %v", err)
	}
	for _, table := range tables {
		var after int64
		if err := db.Table(table).Count(&after).Error; err != nil {
			t.Fatalf("count %s after invalid withdrawal: %v", table, err)
		}
		if after != before[table] {
			t.Fatalf("%s rows changed from %d to %d", table, before[table], after)
		}
	}
}

func TestExternalAPIFailureProjectionUsesOnlySafeStructuredFields(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := newExternalStore(t, db, fixture.NetworkID)
	now := time.Now().UTC().Truncate(time.Microsecond)
	rawError := "rpc response contained secret provider credentials"
	allocationCode := "wallet_allocation_failed"
	allocationMessage := "wallet allocation failed"
	historyCode := "wallet_history_sync_failed"
	historyMessage := "wallet history synchronization failed"
	withdrawalCode := "withdrawal_signing_failed"
	withdrawalMessage := "withdrawal could not be signed"
	retryable := true

	failedWallet := models.DepositWallet{
		ID: uuid.New(), ProjectID: defaultExternalProjectID, BlockchainID: fixture.NetworkID,
		ExternalID: "safe-failure-wallet", RequestedAddressType: "p2tr",
		Status: models.DepositWalletStatusFailed, HistorySyncStatus: models.DepositHistorySyncStatusFailed,
		HistorySyncFailureCode: &historyCode, HistorySyncFailureMessage: &historyMessage,
		HistorySyncFailureRetryable: &retryable,
		MaxAttempts:                 10, LastError: &rawError, LastErrorAt: &now,
		FailureCode: &allocationCode, FailureMessage: &allocationMessage, FailureRetryable: &retryable,
		CompletedAt: &now, RequestedBy: "safe-failure-test", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&failedWallet).Error; err != nil {
		t.Fatalf("create failed wallet: %v", err)
	}
	wallet, err := store.GetDepositWallet(context.Background(), defaultExternalProjectID, failedWallet.ID)
	if err != nil {
		t.Fatalf("get failed wallet: %v", err)
	}
	if wallet.Failure == nil || wallet.Failure.Code != allocationCode ||
		wallet.Failure.Message != allocationMessage || !wallet.Failure.Retryable ||
		wallet.HistorySyncFailure == nil || wallet.HistorySyncFailure.Code != historyCode ||
		wallet.HistorySyncFailure.Message != historyMessage || !wallet.HistorySyncFailure.Retryable {
		t.Fatalf("safe wallet failure projection = %#v", wallet)
	}

	failedWithdrawal := models.Withdrawal{
		ID: uuid.New(), ProjectID: defaultExternalProjectID, BlockchainID: fixture.NetworkID,
		ChainAssetID: fixture.AssetID, AllowlistRevision: 1, Source: "treasury",
		Amount: ledger.MustParseExactAmount("1"), RawAmount: "1",
		DestinationType: models.WithdrawalDestinationAddress, DestinationAddress: "bc1psafefailure",
		FeePolicy: models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusFailed,
		MaxAttempts: 10, LastError: &rawError, LastErrorAt: &now,
		FailureCode: &withdrawalCode, FailureMessage: &withdrawalMessage, FailureRetryable: &retryable,
		RequestedBy: "safe-failure-test", CompletedAt: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&failedWithdrawal).Error; err != nil {
		t.Fatalf("create failed withdrawal: %v", err)
	}
	withdrawal, err := store.GetWithdrawal(context.Background(), defaultExternalProjectID, failedWithdrawal.ID)
	if err != nil {
		t.Fatalf("get failed withdrawal: %v", err)
	}
	if withdrawal.Failure == nil || withdrawal.Failure.Code != withdrawalCode ||
		withdrawal.Failure.Message != withdrawalMessage || !withdrawal.Failure.Retryable {
		t.Fatalf("safe withdrawal failure projection = %#v", withdrawal)
	}
}

func TestExternalAPIDatabaseGuardsAssetStateAndWithdrawalLink(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	now := time.Now().UTC().Truncate(time.Microsecond)

	queuedWallet := models.DepositWallet{
		ID: uuid.New(), ProjectID: defaultExternalProjectID, BlockchainID: fixture.NetworkID,
		ExternalID: "guard-wallet", RequestedAddressType: "p2tr",
		Status: models.DepositWalletStatusQueued, HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "guard-test", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&queuedWallet).Error; err != nil {
		t.Fatalf("create guard wallet: %v", err)
	}
	leaseOwner := "invalid-queued-lease"
	leaseAcquiredAt := now
	leaseExpiresAt := now.Add(time.Minute)
	invalidLease := queuedWallet
	invalidLease.ID = uuid.New()
	invalidLease.ExternalID = "guard-wallet-invalid-lease"
	invalidLease.LeaseOwner = &leaseOwner
	invalidLease.LeaseAcquiredAt = &leaseAcquiredAt
	invalidLease.LeaseExpiresAt = &leaseExpiresAt
	if err := db.Omit(clause.Associations).Create(&invalidLease).Error; err == nil {
		t.Fatal("queued deposit wallet with an allocation lease unexpectedly succeeded")
	}
	if err := db.Model(&models.ChainAssetState{}).Where("chain_asset_id = ?", fixture.AssetID).Updates(map[string]any{
		"state": models.ChainAssetStateQuarantined, "reason_code": "test_quarantine",
		"deposit_enabled": false, "withdraw_enabled": false, "sweep_enabled": false,
	}).Error; err != nil {
		t.Fatalf("quarantine asset: %v", err)
	}
	requested := models.DepositWalletRequestedAsset{
		DepositWalletID: queuedWallet.ID, BlockchainID: fixture.NetworkID,
		ChainAssetID: fixture.AssetID, AllowlistRevision: 1,
	}
	if err := db.Omit(clause.Associations).Create(&requested).Error; err == nil {
		t.Fatal("quarantined deposit asset unexpectedly attached")
	}

	verifiedPosition := int64(2)
	if err := db.Model(&models.ChainAssetState{}).Where("chain_asset_id = ?", fixture.AssetID).Updates(map[string]any{
		"state": models.ChainAssetStateActive, "reason_code": nil,
		"deposit_enabled": true, "withdraw_enabled": true, "sweep_enabled": true,
		"verified_position": verifiedPosition,
	}).Error; err != nil {
		t.Fatalf("reactivate asset: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: fixture.NetworkID, Revision: 2,
		Manifest: datatypes.JSON([]byte(`[]`)), AssetCount: 0,
		ContentHash: "sha256:external-revision-2-" + fixture.NetworkID.String(),
		CreatedBy:   "external-api-stale-test", ActivatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create second allowlist revision: %v", err)
	}
	staleRequested := requested
	staleRequested.AllowlistRevision = 2
	if err := db.Omit(clause.Associations).Create(&staleRequested).Error; err == nil {
		t.Fatal("deposit asset with a stale allowlist revision unexpectedly attached")
	}

	otherNetwork := seedExternalAssetFixture(t, db, "tron", durablePtr(6), ledger.AmountModelAtomicInteger)
	crossChainRequested := requested
	crossChainRequested.BlockchainID = otherNetwork.NetworkID
	crossChainRequested.ChainAssetID = otherNetwork.AssetID
	if err := db.Omit(clause.Associations).Create(&crossChainRequested).Error; err == nil {
		t.Fatal("deposit asset from another blockchain unexpectedly attached")
	}
	invalidWithdrawalLease := models.Withdrawal{
		ID: uuid.New(), ProjectID: defaultExternalProjectID, BlockchainID: fixture.NetworkID,
		ChainAssetID: fixture.AssetID, AllowlistRevision: 1, Source: "treasury",
		Amount: ledger.MustParseExactAmount("1"), RawAmount: "1",
		DestinationType: models.WithdrawalDestinationAddress, DestinationAddress: "bc1pinvalidlease",
		FeePolicy: models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &now,
		LeaseOwner: &leaseOwner, LeaseAcquiredAt: &leaseAcquiredAt, LeaseExpiresAt: &leaseExpiresAt,
		RequestedBy: "guard-test", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&invalidWithdrawalLease).Error; err == nil {
		t.Fatal("queued withdrawal with a signing lease unexpectedly succeeded")
	}

	policyID := uuid.New()
	required := int64(2)
	createConfirmationPolicy(t, db, policyID, fixture.NetworkID, 1, models.ConfirmationPolicyModeCount, &required, nil)
	chainTransaction := newDetectedCountTransaction(fixture.NetworkID, policyID, 1, required, "guard-chain-hash")
	if err := db.Omit(clause.Associations).Create(&chainTransaction).Error; err != nil {
		t.Fatalf("create guard chain transaction: %v", err)
	}
	visibility := models.ProjectChainTransaction{
		ProjectID: defaultExternalProjectID, ChainTransactionID: chainTransaction.ID,
		BlockchainID: fixture.NetworkID, Source: models.ProjectTransactionSourceWithdrawal,
	}
	if err := db.Omit(clause.Associations).Create(&visibility).Error; err != nil {
		t.Fatalf("create guard visibility: %v", err)
	}
	broadcastAt := now
	valid := models.Withdrawal{
		ID: uuid.New(), ProjectID: defaultExternalProjectID, BlockchainID: fixture.NetworkID,
		ChainAssetID: fixture.AssetID, AllowlistRevision: 1, Source: "treasury",
		Amount: ledger.MustParseExactAmount("1"), RawAmount: "1",
		DestinationType: models.WithdrawalDestinationAddress, DestinationAddress: "bc1pguard",
		FeePolicy: models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusConfirming,
		ChainTransactionID: &chainTransaction.ID, TxHash: durablePtr(chainTransaction.TxHash),
		MaxAttempts: 10, RequestedBy: "guard-test", BroadcastAt: &broadcastAt,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&valid).Error; err != nil {
		t.Fatalf("create linked confirming withdrawal: %v", err)
	}

	wrongHash := valid
	wrongHash.ID = uuid.New()
	wrongHash.TxHash = durablePtr("different-chain-hash")
	if err := db.Omit(clause.Associations).Create(&wrongHash).Error; err == nil {
		t.Fatal("withdrawal linked to a different transaction hash unexpectedly succeeded")
	}

	otherProject := seedDurableProject(t, db, "external-link-isolation")
	crossProject := valid
	crossProject.ID = uuid.New()
	crossProject.ProjectID = otherProject.ID
	if err := db.Omit(clause.Associations).Create(&crossProject).Error; err == nil {
		t.Fatal("withdrawal linked to another project's transaction unexpectedly succeeded")
	}
}

func TestExternalAPIStablePaginationAndProjectTransactionReads(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := newExternalStore(t, db, fixture.NetworkID)

	policyID := uuid.New()
	required := int64(19)
	createConfirmationPolicy(t, db, policyID, fixture.NetworkID, 1, models.ConfirmationPolicyModeCount, &required, nil)
	createdAt := time.Now().UTC().Truncate(time.Microsecond)
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	for i, id := range ids {
		transaction := newDetectedCountTransaction(fixture.NetworkID, policyID, 1, required, fmt.Sprintf("page-hash-%d", i))
		transaction.ID = id
		transaction.CreatedAt = createdAt
		transaction.UpdatedAt = createdAt
		transaction.ConfirmationCalculatedAt = createdAt
		if err := db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
			t.Fatalf("create paged transaction: %v", err)
		}
		if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransaction{
			ProjectID: defaultExternalProjectID, ChainTransactionID: id,
			BlockchainID: fixture.NetworkID, Source: models.ProjectTransactionSourceDeposit,
			CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("create paged visibility: %v", err)
		}
	}

	first, err := store.ListTransactions(context.Background(), defaultExternalProjectID, repositories.TransactionListQuery{Limit: 2})
	if err != nil {
		t.Fatalf("list first transaction page: %v", err)
	}
	if len(first) != 2 || first[0].ID.String() < first[1].ID.String() {
		t.Fatalf("first transaction page order = %#v", first)
	}
	second, err := store.ListTransactions(context.Background(), defaultExternalProjectID, repositories.TransactionListQuery{
		Cursor: &repositories.PageCursor{CreatedAt: first[1].CreatedAt, ID: first[1].ID}, Limit: 2,
	})
	if err != nil {
		t.Fatalf("list second transaction page: %v", err)
	}
	if len(second) != 1 || second[0].ID == first[0].ID || second[0].ID == first[1].ID {
		t.Fatalf("second transaction page = %#v", second)
	}
	transaction, err := store.GetTransaction(context.Background(), defaultExternalProjectID, first[0].ID)
	if err != nil || transaction.RequiredConfirmationCount == nil || *transaction.RequiredConfirmationCount != 19 {
		t.Fatalf("get persisted confirmation snapshot = %#v, %v", transaction, err)
	}

	otherProject := seedDurableProject(t, db, "external-transaction-isolation")
	if _, err := store.GetTransaction(context.Background(), otherProject.ID, first[0].ID); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("cross-project transaction error = %v", err)
	}
}

func TestExternalAPITransactionRolesAreAdditiveProjectScopedAndDuplicateFree(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "evm-roles", durablePtr(18), ledger.AmountModelAtomicInteger)
	store := newExternalStore(t, db, fixture.NetworkID)

	policyID := uuid.New()
	required := int64(12)
	createConfirmationPolicy(t, db, policyID, fixture.NetworkID, 1, models.ConfirmationPolicyModeCount, &required, nil)
	transaction := newDetectedCountTransaction(fixture.NetworkID, policyID, 1, required, "multi-role-hash")
	if err := db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
		t.Fatalf("create multi-role transaction: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransaction{
		ProjectID: defaultExternalProjectID, ChainTransactionID: transaction.ID,
		BlockchainID: fixture.NetworkID, Source: models.ProjectTransactionSourceDeposit,
		CreatedAt: transaction.CreatedAt,
	}).Error; err != nil {
		t.Fatalf("create compatibility deposit visibility: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransactionRole{
		ProjectID: defaultExternalProjectID, ChainTransactionID: transaction.ID,
		BlockchainID: fixture.NetworkID, Role: models.ProjectTransactionSourceWithdrawal,
		CreatedAt: transaction.CreatedAt,
	}).Error; err != nil {
		t.Fatalf("add withdrawal role: %v", err)
	}
	otherProject := seedDurableProject(t, db, "external-role-isolation")
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransactionRole{
		ProjectID: otherProject.ID, ChainTransactionID: transaction.ID,
		BlockchainID: fixture.NetworkID, Role: models.ProjectTransactionSourceManual,
		CreatedAt: transaction.CreatedAt,
	}).Error; err != nil {
		t.Fatalf("add other-project role: %v", err)
	}

	records, err := store.ListTransactions(context.Background(), defaultExternalProjectID, repositories.TransactionListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list multi-role transaction: %v", err)
	}
	if len(records) != 1 || records[0].ID != transaction.ID {
		t.Fatalf("duplicate or missing transaction records = %#v", records)
	}
	wantSources := []models.ProjectTransactionSource{
		models.ProjectTransactionSourceDeposit,
		models.ProjectTransactionSourceWithdrawal,
	}
	if !reflect.DeepEqual(records[0].Sources, wantSources) {
		t.Fatalf("transaction sources = %#v, want %#v", records[0].Sources, wantSources)
	}
	loaded, err := store.GetTransaction(context.Background(), defaultExternalProjectID, transaction.ID)
	if err != nil {
		t.Fatalf("get multi-role transaction: %v", err)
	}
	if !reflect.DeepEqual(loaded.Sources, wantSources) {
		t.Fatalf("get transaction sources = %#v, want %#v", loaded.Sources, wantSources)
	}

	for _, source := range []string{"deposit", "withdrawal"} {
		filtered, filterErr := store.ListTransactions(context.Background(), defaultExternalProjectID, repositories.TransactionListQuery{
			Source: source, Limit: 10,
		})
		if filterErr != nil || len(filtered) != 1 || filtered[0].ID != transaction.ID {
			t.Fatalf("filter %q = %#v, %v", source, filtered, filterErr)
		}
	}
	manual, err := store.ListTransactions(context.Background(), defaultExternalProjectID, repositories.TransactionListQuery{
		Source: "manual", Limit: 10,
	})
	if err != nil || len(manual) != 0 {
		t.Fatalf("other-project manual role leaked = %#v, %v", manual, err)
	}
}

func TestExternalAPIEnabledNetworkBoundaryFailsClosed(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	enabled := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	disabled := seedExternalAssetFixture(t, db, "tron", durablePtr(6), ledger.AmountModelAtomicInteger)
	allEnabledStore := newExternalStore(t, db, enabled.NetworkID, disabled.NetworkID)
	existingDisabled, err := allEnabledStore.CreateQueuedDepositWallet(
		context.Background(), defaultExternalProjectID,
		externalClaim("pre-disable-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: disabled.NetworkID, ExternalID: "existing-disabled-wallet",
			AssetIDs: []uuid.UUID{disabled.AssetID}, RequestedBy: "boundary-test",
		},
	)
	if err != nil {
		t.Fatalf("create resource before runtime disable: %v", err)
	}
	store := newExternalStore(t, db, enabled.NetworkID)

	emptyStore, err := repositories.NewExternalAPIStore(repositories.NewSQLBlockchainRepository(db), nil, nil, nil)
	if err != nil {
		t.Fatalf("construct empty fail-closed external API store: %v", err)
	}
	emptyNetworks, err := emptyStore.ListNetworks(context.Background(), defaultExternalProjectID, repositories.NetworkListQuery{Limit: 10})
	if err != nil || len(emptyNetworks) != 0 {
		t.Fatalf("empty runtime network catalog = %#v, %v", emptyNetworks, err)
	}
	if _, err := emptyStore.CreateQueuedDepositWallet(
		context.Background(), defaultExternalProjectID,
		externalClaim("empty-runtime-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: enabled.NetworkID, ExternalID: "empty-runtime-wallet",
			AssetIDs: []uuid.UUID{enabled.AssetID}, RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("empty runtime wallet command error = %v", err)
	}
	networks, err := store.ListNetworks(context.Background(), defaultExternalProjectID, repositories.NetworkListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list enabled networks: %v", err)
	}
	if len(networks) != 1 || networks[0].ID != enabled.NetworkID {
		t.Fatalf("enabled network catalog = %#v", networks)
	}
	assets, err := store.ListAssets(context.Background(), defaultExternalProjectID, repositories.AssetListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list enabled assets: %v", err)
	}
	if len(assets) != 1 || assets[0].ID != enabled.AssetID {
		t.Fatalf("enabled asset catalog = %#v", assets)
	}

	if _, err := store.CreateQueuedDepositWallet(
		context.Background(), defaultExternalProjectID,
		externalClaim("disabled-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: disabled.NetworkID, ExternalID: "disabled-network-wallet",
			AssetIDs: []uuid.UUID{disabled.AssetID}, RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("disabled wallet command error = %v", err)
	}
	if _, err := store.CreateQueuedWithdrawal(
		context.Background(), defaultExternalProjectID,
		externalClaim("disabled-withdrawal-"+uuid.NewString()),
		repositories.CreateWithdrawalParams{
			AssetID: disabled.AssetID, Amount: ledger.MustParseExactAmount("1"),
			DestinationAddress: "TDisabledRuntimeAddress", DestinationType: "address",
			FeePolicy: "normal", RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrAssetUnavailable) {
		t.Fatalf("disabled withdrawal command error = %v", err)
	}

	// Existing project-owned resources remain readable after a runtime disable;
	// only catalogs and new command acceptance are gated.
	if _, err := store.GetDepositWallet(context.Background(), defaultExternalProjectID, existingDisabled.ResourceID); err != nil {
		t.Fatalf("read existing wallet after runtime disable: %v", err)
	}

	if err := db.Exec(`
		UPDATE chains
		SET is_active = false
		WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)
	`, enabled.NetworkID).Error; err != nil {
		t.Fatalf("deactivate enabled chain: %v", err)
	}
	assets, err = store.ListAssets(context.Background(), defaultExternalProjectID, repositories.AssetListQuery{Limit: 10})
	if err != nil || len(assets) != 0 {
		t.Fatalf("inactive-chain asset catalog = %#v, %v", assets, err)
	}
	if _, err := store.CreateQueuedDepositWallet(
		context.Background(), defaultExternalProjectID,
		externalClaim("inactive-chain-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: enabled.NetworkID, ExternalID: "inactive-chain-wallet",
			AssetIDs: []uuid.UUID{enabled.AssetID}, RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("inactive chain wallet command error = %v", err)
	}
}

func TestExternalAPIDepositWalletUsesOnlyRuntimeAddressCapability(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	addressTypes := []string{"p2pkh", "p2sh", "bech32", "p2tr"}
	for index, configured := range addressTypes {
		t.Run(configured, func(t *testing.T) {
			store := newExternalStoreWithCapabilities(
				t, db, map[uuid.UUID]string{fixture.NetworkID: configured}, fixture.NetworkID,
			)
			label := configured + "-" + uuid.NewString()
			created, err := store.CreateQueuedDepositWallet(
				context.Background(), defaultExternalProjectID,
				externalClaim("runtime-address-default-"+label),
				repositories.CreateDepositWalletParams{
					NetworkID: fixture.NetworkID, ExternalID: "runtime-address-default-" + label,
					AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "capability-test",
				},
			)
			if err != nil {
				t.Fatalf("create wallet with runtime default: %v", err)
			}
			var body struct {
				AddressType string `json:"address_type"`
			}
			if err := json.Unmarshal(created.Body, &body); err != nil {
				t.Fatalf("decode queued wallet: %v", err)
			}
			if body.AddressType != configured {
				t.Fatalf("default address type = %q, want configured %q", body.AddressType, configured)
			}

			var before int64
			if err := db.Model(&models.DepositWallet{}).Count(&before).Error; err != nil {
				t.Fatalf("count wallets before rejected capability: %v", err)
			}
			mismatch := addressTypes[(index+1)%len(addressTypes)]
			_, err = store.CreateQueuedDepositWallet(
				context.Background(), defaultExternalProjectID,
				externalClaim("runtime-address-mismatch-"+label),
				repositories.CreateDepositWalletParams{
					NetworkID: fixture.NetworkID, ExternalID: "runtime-address-mismatch-" + label,
					AddressType: mismatch, AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "capability-test",
				},
			)
			if !errors.Is(err, repositories.ErrExternalAPIInvalid) {
				t.Fatalf("mismatched address capability error = %v, want ErrExternalAPIInvalid", err)
			}
			var after int64
			if err := db.Model(&models.DepositWallet{}).Count(&after).Error; err != nil {
				t.Fatalf("count wallets after rejected capability: %v", err)
			}
			if after != before {
				t.Fatalf("rejected capability persisted wallet count %d -> %d", before, after)
			}
		})
	}

	noCapability := newExternalStoreWithCapabilities(t, db, nil, fixture.NetworkID)
	_, err := noCapability.CreateQueuedDepositWallet(
		context.Background(), defaultExternalProjectID,
		externalClaim("runtime-address-unavailable-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: fixture.NetworkID, ExternalID: "runtime-address-unavailable",
			AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "capability-test",
		},
	)
	if !errors.Is(err, repositories.ErrAssetUnavailable) {
		t.Fatalf("missing runtime capability error = %v, want ErrAssetUnavailable", err)
	}
}
