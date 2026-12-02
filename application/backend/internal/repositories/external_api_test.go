package repositories_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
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
		ID: coinID, Code: "external-" + uuid.NewString(), Name: "External asset", Symbol: "EXT",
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
		State: models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
		AllowlistRevision: 1, VerifiedPosition: &verifiedPosition,
		Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed external asset state: %v", err)
	}
	return externalAssetFixture{NetworkID: networkID, AssetID: assetID, CoinID: coinID}
}

// The count head provisioning writes before a network runs, without which listNetworks does not list it.
func seedCountHead(t *testing.T, db *gorm.DB, networkID uuid.UUID, required int64) {
	t.Helper()
	policyID := uuid.New()
	createConfirmationPolicy(t, db, policyID, networkID, 1, models.ConfirmationPolicyModeCount, &required, nil)
	now := time.Now().UTC()
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: networkID, PolicyID: policyID, PolicyVersion: 1, ActivatedBy: "external-api-test",
		ActivationReason: "a listed network", ActivatedAt: now, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create the confirmation head: %v", err)
	}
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
	return newExternalStoreWithCapabilities(t, db, capabilities, enabledNetworkIDs...)
}

// Each network in addressTypes issues addresses of its type through testutil.DepositAddresses.
func testAddressSources(addressTypes map[uuid.UUID]string) map[uuid.UUID]repositories.DepositAddressSource {
	sources := make(map[uuid.UUID]repositories.DepositAddressSource, len(addressTypes))
	for networkID, addressType := range addressTypes {
		sources[networkID] = repositories.DepositAddressSource{
			AddressType: addressType, Create: testutil.DepositAddresses(networkID, "test-"+addressType+"-"+networkID.String()[:8]+"-"),
		}
	}
	return sources
}

func newExternalStoreWithCapabilities(t *testing.T, db *gorm.DB, addressTypes map[uuid.UUID]string, enabledNetworkIDs ...uuid.UUID) *repositories.SQLExternalAPIStore {
	t.Helper()
	store, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(db), enabledNetworkIDs, testAddressSources(addressTypes),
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
			DepositEnabled:    true,
			WithdrawalEnabled: true,
			SweepEnabled:      true,
			SweepAssetKeys:    func() []string { return strings.Split(asset.AssetKeys, ",") },
		})
	}
	return capabilities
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
	networkID uuid.UUID,
	assetIDs ...uuid.UUID,
) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	walletID := testutil.SeedDepositWallet(t, db, networkID, "balance-"+uuid.NewString())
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
	exact := testutil.MustParseExactAmount(amount)
	auditID := createOutboundAudit(t, db, "outbound.balance.debit")
	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		BlockchainID: account.BlockchainID,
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
	exact := testutil.MustParseExactAmount(amount)
	if err := db.Omit(clause.Associations).Create(&models.ChainSignerBinding{
		BlockchainID: fixture.BlockchainID, SignerProfile: "external-balance-test",
		DerivationScheme: "bip44", CoinType: 60, MainAddress: outboundSettlementSigner,
		MainDerivationPath: "m/44'/60'/0'/0/0", ActivatedAt: now,
		CreatedBy: "external-balance-test", ChangeReason: "settlement fixture", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create balance settlement signer binding: %v", err)
	}
	txHash := "0x" + strings.Repeat("c", 64)
	if err := db.Model(&OutboundWithdrawalLease{}).Where("id = ?", withdrawal.ID).Updates(map[string]any{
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
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransactionRole{
		ChainTransactionID: transaction.ID,
		BlockchainID:       fixture.BlockchainID, Role: models.ProjectTransactionSourceWithdrawal,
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
	if err := db.Model(&OutboundWithdrawalLease{}).Where("id = ?", withdrawal.ID).Updates(map[string]any{
		"status":               models.WithdrawalStatusConfirmed,
		"chain_transaction_id": transaction.ID,
		"completed_at":         now,
		"updated_at":           now,
	}).Error; err != nil {
		t.Fatalf("confirm consumed-reservation withdrawal: %v", err)
	}

	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		BlockchainID: account.BlockchainID,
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
		return tx.Model(&WithdrawalReservation{}).Where("id = ?", reservation.ID).Updates(map[string]any{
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

func TestExternalAPIWalletIdempotencyConcurrency(t *testing.T) {
	t.Parallel()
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
			response, err := store.CreateDepositWallet(context.Background(), claim, params)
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
		if response.StatusCode != 201 || response.Headers["Location"] == "" {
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
			Address string   `json:"address"`
			Assets  []string `json:"assets"`
		}
		if err := json.Unmarshal(response.Body, &body); err != nil {
			t.Fatalf("decode wallet response: %v", err)
		}
		if body.Address == "" || len(body.Assets) != 1 || body.Assets[0] == "" {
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
		"outbox_events":                   0,
		// The custody root and the one address it issued: replays reserve no index.
		"wallets": 1,
	} {
		var got int64
		if err := db.Table(table).Count(&got).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if got != want {
			t.Fatalf("%s rows = %d, want %d", table, got, want)
		}
	}

	wallet, err := store.GetDepositWallet(context.Background(), resourceID)
	if err != nil {
		t.Fatalf("get the created wallet: %v", err)
	}
	if wallet.Address == "" || len(wallet.Assets) != 1 {
		t.Fatalf("created wallet = %#v", wallet)
	}
	transactions, err := store.ListTransactions(
		context.Background(),
		repositories.TransactionListQuery{WalletID: &resourceID, Limit: 10},
	)
	if err != nil || len(transactions) != 0 {
		t.Fatalf("new wallet transaction page = %#v, %v", transactions, err)
	}
	conflicting := claim
	conflicting.RequestHash = sha256.Sum256([]byte("different wallet payload"))
	if _, err := store.CreateDepositWallet(context.Background(), conflicting, params); !errors.Is(err, repositories.ErrIdempotencyConflict) {
		t.Fatalf("different idempotency payload error = %v", err)
	}
}

func TestExternalAPIProjectBalancesUseExactProjectLedgerAndOnlyActiveHolds(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	store := newExternalStore(t, db, fixture.BlockchainID)
	seedBalanceWallet(
		t, db, fixture.BlockchainID,
		fixture.NativeAssetID, fixture.TokenAssetID,
	)

	tokenAccount := createOutboundAccount(t, db, fixture, fixture.TokenAssetID)
	creditOutboundAccount(t, db, tokenAccount, testutil.MustParseExactAmount("100.123456"))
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
	if err := db.Model(&WithdrawalReservation{}).Where("id = ?", released.ID).Updates(map[string]any{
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
		context.Background(), fixture.BlockchainID,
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

	otherNetwork := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	emptyRecords, err := store.GetProjectBalances(
		context.Background(), otherNetwork.NetworkID,
	)
	if err != nil || len(emptyRecords) != 0 {
		t.Fatalf("unused network balances = %#v, err=%v", emptyRecords, err)
	}

	if _, err := store.GetProjectBalances(
		context.Background(), uuid.New(),
	); !errors.Is(err, repositories.ErrExternalAPIInvalid) {
		t.Fatalf("unknown network balance error = %v", err)
	}
}

func TestExternalAPIWithdrawalDerivesNetworkAndPreservesExactAmount(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := newExternalStore(t, db, fixture.NetworkID)
	amount := testutil.MustParseExactAmount("1.23000000")
	claim := externalClaim("withdrawal-" + uuid.NewString())

	response, err := store.CreateQueuedWithdrawal(context.Background(), claim, repositories.CreateWithdrawalParams{
		ExternalID: testutil.NewExternalID(),
		AssetID:    fixture.AssetID, Amount: amount,
		DestinationAddress: strings.ToUpper(externalBitcoinSignetP2WPKH),
		FeePolicy:          "normal", RequestedBy: "bootstrap-key",
	})
	if err != nil {
		t.Fatalf("create queued withdrawal: %v", err)
	}
	if response.StatusCode != 202 || response.Headers["Location"] != "/api/v1/payouts/"+response.ResourceID.String() {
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

	withdrawal, err := store.GetWithdrawal(context.Background(), response.ResourceID)
	if err != nil {
		t.Fatalf("get withdrawal: %v", err)
	}
	if withdrawal.NetworkID != fixture.NetworkID || withdrawal.Amount.String() != "1.23" ||
		withdrawal.DestinationAddress != externalBitcoinSignetP2WPKH || withdrawal.Transaction != nil {
		t.Fatalf("stored withdrawal = %#v", withdrawal)
	}
	precisionClaim := externalClaim("withdrawal-precision-" + uuid.NewString())
	if _, err := store.CreateQueuedWithdrawal(context.Background(), precisionClaim, repositories.CreateWithdrawalParams{
		ExternalID: testutil.NewExternalID(),
		AssetID:    fixture.AssetID, Amount: testutil.MustParseExactAmount("0.000000001"),
		DestinationAddress: externalBitcoinSignetP2WPKH,
		FeePolicy:          "normal", RequestedBy: "bootstrap-key",
	}); !errors.Is(err, repositories.ErrAmountPrecision) {
		t.Fatalf("excess precision error = %v", err)
	}
}

func TestExternalAPIInvalidDestinationCreatesNoDurableCommandArtifacts(t *testing.T) {
	t.Parallel()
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
		externalClaim("invalid-destination-"+uuid.NewString()),
		repositories.CreateWithdrawalParams{
			ExternalID: testutil.NewExternalID(),
			AssetID:    fixture.AssetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: "bc1p-not-a-valid-address",
			FeePolicy:          "normal", RequestedBy: "bootstrap-key",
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
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := newExternalStore(t, db, fixture.NetworkID)
	now := time.Now().UTC().Truncate(time.Microsecond)
	rawError := "rpc response contained secret provider credentials"
	withdrawalCode := "withdrawal_signing_failed"
	withdrawalMessage := "withdrawal could not be signed"
	retryable := true

	failedWithdrawal := models.Withdrawal{
		ExternalID: testutil.NewExternalID(),
		ID:         uuid.New(), BlockchainID: fixture.NetworkID,
		ChainAssetID: fixture.AssetID, AllowlistRevision: 1,
		Amount: testutil.MustParseExactAmount("1"), RawAmount: "1",
		DestinationType: models.WithdrawalDestinationAddress, DestinationAddress: "bc1psafefailure",
		FeePolicy: models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusFailed,
		MaxAttempts: 10, LastError: &rawError, LastErrorAt: &now,
		FailureCode: &withdrawalCode, FailureMessage: &withdrawalMessage, FailureRetryable: &retryable,
		RequestedBy: "safe-failure-test", CompletedAt: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&failedWithdrawal).Error; err != nil {
		t.Fatalf("create failed withdrawal: %v", err)
	}
	withdrawal, err := store.GetWithdrawal(context.Background(), failedWithdrawal.ID)
	if err != nil {
		t.Fatalf("get failed withdrawal: %v", err)
	}
	if withdrawal.Failure == nil || withdrawal.Failure.Code != withdrawalCode ||
		withdrawal.Failure.Message != withdrawalMessage {
		t.Fatalf("safe withdrawal failure projection = %#v", withdrawal)
	}
}

func TestExternalAPIDatabaseGuardsAssetStateAndWithdrawalLink(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	now := time.Now().UTC().Truncate(time.Microsecond)

	guardWalletID := testutil.SeedDepositWallet(t, db, fixture.NetworkID, "guard-wallet")
	leaseOwner := "invalid-queued-lease"
	leaseAcquiredAt := now
	leaseExpiresAt := now.Add(time.Minute)
	if err := db.Model(&models.ChainAssetState{}).Where("chain_asset_id = ?", fixture.AssetID).Updates(map[string]any{
		"state": models.ChainAssetStateQuarantined, "reason_code": "test_quarantine",
		"deposit_enabled": false, "withdraw_enabled": false,
	}).Error; err != nil {
		t.Fatalf("quarantine asset: %v", err)
	}
	requested := models.DepositWalletRequestedAsset{
		DepositWalletID: guardWalletID, BlockchainID: fixture.NetworkID,
		ChainAssetID: fixture.AssetID, AllowlistRevision: 1,
	}
	if err := db.Omit(clause.Associations).Create(&requested).Error; err == nil {
		t.Fatal("quarantined deposit asset unexpectedly attached")
	}

	verifiedPosition := int64(2)
	if err := db.Model(&models.ChainAssetState{}).Where("chain_asset_id = ?", fixture.AssetID).Updates(map[string]any{
		"state": models.ChainAssetStateActive, "reason_code": nil,
		"deposit_enabled": true, "withdraw_enabled": true,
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
		ExternalID: testutil.NewExternalID(),
		ID:         uuid.New(), BlockchainID: fixture.NetworkID,
		ChainAssetID: fixture.AssetID, AllowlistRevision: 1,
		Amount: testutil.MustParseExactAmount("1"), RawAmount: "1",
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
	visibility := models.ProjectChainTransactionRole{
		ChainTransactionID: chainTransaction.ID,
		BlockchainID:       fixture.NetworkID, Role: models.ProjectTransactionSourceWithdrawal,
	}
	if err := db.Omit(clause.Associations).Create(&visibility).Error; err != nil {
		t.Fatalf("create guard visibility: %v", err)
	}
	broadcastAt := now
	valid := models.Withdrawal{
		ExternalID: testutil.NewExternalID(),
		ID:         uuid.New(), BlockchainID: fixture.NetworkID,
		ChainAssetID: fixture.AssetID, AllowlistRevision: 1,
		Amount: testutil.MustParseExactAmount("1"), RawAmount: "1",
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
}

func TestExternalAPIStablePaginationAndProjectTransactionReads(t *testing.T) {
	t.Parallel()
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
		if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransactionRole{
			ChainTransactionID: id,
			BlockchainID:       fixture.NetworkID, Role: models.ProjectTransactionSourceDeposit,
			CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("create paged visibility: %v", err)
		}
	}

	first, err := store.ListTransactions(context.Background(), repositories.TransactionListQuery{Limit: 2})
	if err != nil {
		t.Fatalf("list first transaction page: %v", err)
	}
	if len(first) != 2 || first[0].ID.String() < first[1].ID.String() {
		t.Fatalf("first transaction page order = %#v", first)
	}
	second, err := store.ListTransactions(context.Background(), repositories.TransactionListQuery{
		Cursor: &repositories.PageCursor{CreatedAt: first[1].CreatedAt, ID: first[1].ID}, Limit: 2,
	})
	if err != nil {
		t.Fatalf("list second transaction page: %v", err)
	}
	if len(second) != 1 || second[0].ID == first[0].ID || second[0].ID == first[1].ID {
		t.Fatalf("second transaction page = %#v", second)
	}
	transaction, err := store.GetTransaction(context.Background(), first[0].ID)
	if err != nil || transaction.RequiredConfirmationCount == nil || *transaction.RequiredConfirmationCount != 19 {
		t.Fatalf("get persisted confirmation snapshot = %#v, %v", transaction, err)
	}
}

func TestExternalAPITransactionRolesAreAdditiveAndDuplicateFree(t *testing.T) {
	t.Parallel()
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
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransactionRole{
		ChainTransactionID: transaction.ID,
		BlockchainID:       fixture.NetworkID, Role: models.ProjectTransactionSourceDeposit,
		CreatedAt: transaction.CreatedAt,
	}).Error; err != nil {
		t.Fatalf("create deposit visibility: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransactionRole{
		ChainTransactionID: transaction.ID,
		BlockchainID:       fixture.NetworkID, Role: models.ProjectTransactionSourceWithdrawal,
		CreatedAt: transaction.CreatedAt,
	}).Error; err != nil {
		t.Fatalf("add withdrawal role: %v", err)
	}
	records, err := store.ListTransactions(context.Background(), repositories.TransactionListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list multi-role transaction: %v", err)
	}
	if len(records) != 1 || records[0].ID != transaction.ID {
		t.Fatalf("duplicate or missing transaction records = %#v", records)
	}
	// A deposit role alone is no type: only a transaction that pays a customer is a payment, and this one credits none.
	wantTypes := []string{"payout"}
	if !reflect.DeepEqual(records[0].Types, wantTypes) {
		t.Fatalf("transaction types = %#v, want %#v", records[0].Types, wantTypes)
	}
	loaded, err := store.GetTransaction(context.Background(), transaction.ID)
	if err != nil {
		t.Fatalf("get multi-role transaction: %v", err)
	}
	if !reflect.DeepEqual(loaded.Types, wantTypes) {
		t.Fatalf("get transaction types = %#v, want %#v", loaded.Types, wantTypes)
	}

	for kind, want := range map[string]int{"payout": 1, "payment": 0, "sweep": 0} {
		filtered, filterErr := store.ListTransactions(context.Background(), repositories.TransactionListQuery{
			Type: kind, Limit: 10,
		})
		if filterErr != nil || len(filtered) != want {
			t.Fatalf("filter %q = %#v, %v; want %d rows", kind, filtered, filterErr, want)
		}
	}
	// No writer ever wrote the role manual: no type names it, and the schema refuses it.
	if _, err := store.ListTransactions(context.Background(), repositories.TransactionListQuery{
		Type: "manual", Limit: 10,
	}); !errors.Is(err, repositories.ErrExternalAPIInvalid) {
		t.Fatalf("filter manual = %v, want it refused as invalid", err)
	}
	err = db.Omit(clause.Associations).Create(&models.ProjectChainTransactionRole{
		ChainTransactionID: transaction.ID, BlockchainID: fixture.NetworkID, Role: "manual", CreatedAt: transaction.CreatedAt,
	}).Error
	testutil.RequireRefusal(t, err, "23514", "project_chain_transaction_roles_role_check", "add the role manual")

	// Only an event that named a credit makes it a payment: an earlier release announced payouts too, naming none.
	for _, step := range []struct {
		credits string
		want    []string
	}{
		{`[]`, []string{"payout"}},
		{`[{"wallet_id": "a customer address", "amount": "1"}]`, []string{"payment", "payout"}},
	} {
		testutil.MustExec(t, db, `
			INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
			    payload, occurred_at, available_at, created_at)
			VALUES (gen_random_uuid(), 'test:' || gen_random_uuid(), 'transaction.confirmed', 'chain_transaction', ?, 1,
			        jsonb_build_object('fixture', true, 'credits', ?::jsonb), now(), now(), now())`,
			transaction.ID.String(), step.credits)
		loaded, err := store.GetTransaction(context.Background(), transaction.ID)
		payments, listErr := store.ListTransactions(context.Background(), repositories.TransactionListQuery{
			Type: "payment", Limit: 10,
		})
		if err != nil || listErr != nil || !reflect.DeepEqual(loaded.Types, step.want) ||
			len(payments) != map[bool]int{false: 0, true: 1}[slices.Contains(step.want, "payment")] {
			t.Fatalf("after an event naming %s: types %v and %d payments listed (err %v, %v), want %v",
				step.credits, loaded.Types, len(payments), err, listErr, step.want)
		}
	}
}

func TestExternalAPIEnabledNetworkBoundaryFailsClosed(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	enabled := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	disabled := seedExternalAssetFixture(t, db, "tron", durablePtr(6), ledger.AmountModelAtomicInteger)
	seedCountHead(t, db, enabled.NetworkID, 6)
	seedCountHead(t, db, disabled.NetworkID, 19)
	allEnabledStore := newExternalStore(t, db, enabled.NetworkID, disabled.NetworkID)
	existingDisabled, err := allEnabledStore.CreateDepositWallet(
		context.Background(),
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
	emptyNetworks, err := emptyStore.ListNetworks(context.Background(), repositories.NetworkListQuery{Limit: 10})
	if err != nil || len(emptyNetworks) != 0 {
		t.Fatalf("empty runtime network catalog = %#v, %v", emptyNetworks, err)
	}
	if _, err := emptyStore.CreateDepositWallet(
		context.Background(),
		externalClaim("empty-runtime-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: enabled.NetworkID, ExternalID: "empty-runtime-wallet",
			AssetIDs: []uuid.UUID{enabled.AssetID}, RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrServiceUnavailable) {
		t.Fatalf("empty runtime wallet command error = %v, want 503's ErrServiceUnavailable", err)
	}
	networks, err := store.ListNetworks(context.Background(), repositories.NetworkListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list enabled networks: %v", err)
	}
	if len(networks) != 1 || networks[0].ID != enabled.NetworkID {
		t.Fatalf("enabled network catalog = %#v", networks)
	}
	assets, err := store.ListAssets(context.Background(), repositories.AssetListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list enabled assets: %v", err)
	}
	if len(assets) != 1 || assets[0].ID != enabled.AssetID {
		t.Fatalf("enabled asset catalog = %#v", assets)
	}

	if _, err := store.CreateDepositWallet(
		context.Background(),
		externalClaim("disabled-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: disabled.NetworkID, ExternalID: "disabled-network-wallet",
			AssetIDs: []uuid.UUID{disabled.AssetID}, RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrServiceUnavailable) {
		t.Fatalf("disabled wallet command error = %v, want 503's ErrServiceUnavailable", err)
	}
	if _, err := store.CreateQueuedWithdrawal(
		context.Background(),
		externalClaim("disabled-withdrawal-"+uuid.NewString()),
		repositories.CreateWithdrawalParams{
			ExternalID: testutil.NewExternalID(),
			AssetID:    disabled.AssetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: "TDisabledRuntimeAddress",
			FeePolicy:          "normal", RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrAssetUnavailable) {
		t.Fatalf("disabled withdrawal command error = %v", err)
	}

	if _, err := store.GetDepositWallet(context.Background(), existingDisabled.ResourceID); err != nil {
		t.Fatalf("read existing wallet after runtime disable: %v", err)
	}

	if err := db.Exec(`
		UPDATE chains
		SET is_active = false
		WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)
	`, enabled.NetworkID).Error; err != nil {
		t.Fatalf("deactivate enabled chain: %v", err)
	}
	assets, err = store.ListAssets(context.Background(), repositories.AssetListQuery{Limit: 10})
	if err != nil || len(assets) != 0 {
		t.Fatalf("inactive-chain asset catalog = %#v, %v", assets, err)
	}
	if _, err := store.CreateDepositWallet(
		context.Background(),
		externalClaim("inactive-chain-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: enabled.NetworkID, ExternalID: "inactive-chain-wallet",
			AssetIDs: []uuid.UUID{enabled.AssetID}, RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrServiceUnavailable) {
		t.Fatalf("inactive chain wallet command error = %v, want 503's ErrServiceUnavailable", err)
	}
	if _, err := store.CreateDepositWallet(
		context.Background(),
		externalClaim("unknown-network-wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: uuid.New(), ExternalID: "unknown-network-wallet",
			AssetIDs: []uuid.UUID{enabled.AssetID}, RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("unknown network wallet command error = %v, want 404's ErrExternalAPINotFound", err)
	}
}

// The network's one address type is the runtime's: every address it issues has it, and the network lists it.
func TestExternalAPIDepositWalletUsesOnlyRuntimeAddressCapability(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	seedCountHead(t, db, fixture.NetworkID, 6)
	for _, configured := range []string{"bech32", "p2tr"} {
		t.Run(configured, func(t *testing.T) {
			store := newExternalStoreWithCapabilities(
				t, db, map[uuid.UUID]string{fixture.NetworkID: configured}, fixture.NetworkID,
			)
			label := configured + "-" + uuid.NewString()
			created, err := store.CreateDepositWallet(
				context.Background(),
				externalClaim("runtime-address-"+label),
				repositories.CreateDepositWalletParams{
					NetworkID: fixture.NetworkID, ExternalID: "runtime-address-" + label,
					AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "capability-test",
				},
			)
			if err != nil {
				t.Fatalf("create a wallet: %v", err)
			}
			var stored string
			if err := db.Raw(`SELECT actual_address_type FROM deposit_wallets WHERE id = ?`, created.ResourceID).
				Scan(&stored).Error; err != nil || stored != configured {
				t.Fatalf("the wallet's address type = %q (%v), want the runtime's %q", stored, err, configured)
			}
			networks, err := store.ListNetworks(context.Background(), repositories.NetworkListQuery{Limit: 10})
			if err != nil || len(networks) != 1 || networks[0].AddressType != configured {
				t.Fatalf("listed networks = %+v (%v), want the network with address type %q", networks, err, configured)
			}
		})
	}

	noCapability := newExternalStoreWithCapabilities(t, db, nil, fixture.NetworkID)
	_, err := noCapability.CreateDepositWallet(
		context.Background(),
		externalClaim("runtime-address-unavailable-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{
			NetworkID: fixture.NetworkID, ExternalID: "runtime-address-unavailable",
			AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "capability-test",
		},
	)
	if !errors.Is(err, repositories.ErrServiceUnavailable) {
		t.Fatalf("a network that issues no address here = %v, want ErrServiceUnavailable", err)
	}

}
