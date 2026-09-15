package evmoutbound

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/config"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/reqctx"
	"fiatless/internal/routes"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const (
	outboundLifecycleRevision = int64(1)
	outboundLifecycleAnchor   = uint64(100)
	outboundLifecycleRequired = int64(2)
	outboundLifecycleAnchorTS = uint64(1_700_000_000)
)

type outboundLifecycleRPC struct {
	head     uint64
	headers  map[string]*types.Header
	blocks   map[uint64]*types.Block
	receipts map[common.Hash]*types.Receipt
}

func (r *outboundLifecycleRPC) BlockNumber(context.Context) (uint64, error) {
	return r.head, nil
}

func (r *outboundLifecycleRPC) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	if number == nil {
		// The latest header is the one at the node's head.
		number = new(big.Int).SetUint64(r.head)
	}
	header := r.headers[number.String()]
	if header == nil {
		return nil, fmt.Errorf("missing outbound lifecycle header %s", number)
	}
	return types.CopyHeader(header), nil
}

func (r *outboundLifecycleRPC) BlockByNumber(_ context.Context, number *big.Int) (*types.Block, error) {
	if number == nil || !number.IsUint64() || r.blocks[number.Uint64()] == nil {
		return nil, errors.New("missing outbound lifecycle block")
	}
	return r.blocks[number.Uint64()], nil
}

func (r *outboundLifecycleRPC) TransactionReceipt(_ context.Context, hash common.Hash) (*types.Receipt, error) {
	receipt := r.receipts[hash]
	if receipt == nil {
		return nil, errors.New("missing outbound lifecycle receipt")
	}
	return receipt, nil
}

func TestCanonicalEVMOutboundLifecycleFromAuthenticatedCommandThroughSettlement(t *testing.T) {
	ctx := context.Background()
	fixture := seedOutboundLifecycleFixture(t)
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	// Seeded for its requested asset: that is what puts the native asset on the
	// project's balance sheet. The balance itself is project scoped.
	seedOutboundLifecycleBalanceWallet(t, fixture)

	externalStore, err := repositories.NewExternalAPIStore(
		repositories.NewSQLBlockchainRepository(fixture.db),
		[]uuid.UUID{fixture.blockchainID},
		map[uuid.UUID]string{fixture.blockchainID: "evm_hex"},
		[]repositories.RuntimeAssetCapability{{
			NetworkID: fixture.blockchainID,
			Standard:  models.AssetStandardNative,
			// The revision this "process" is pinned to. A capability without one
			// is refused at construction, because a store that does not know
			// which revision its loaders read cannot tell an asset admitted
			// after startup from one it is actually serving.
			AllowlistRevision: 1,
			WithdrawalEnabled: true,
		}},
	)
	if err != nil {
		t.Fatalf("construct outbound lifecycle API store: %v", err)
	}
	router := routes.NewRouter()
	publicapi.NewHandler(externalStore, config.APICursorConfig{
		KeyID:   "test-v1",
		HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
		TTL:     15 * time.Minute,
	}, config.WebhookConfig{}).Register(router)
	principal := outboundLifecyclePrincipal(t)
	body := fmt.Sprintf(
		`{"source":"treasury","asset_id":%q,"amount":"1","destination":{"address":%q},"fee_policy":"normal"}`,
		fixture.nativeAssetID, storeDestination,
	)

	created := outboundLifecycleRequest(t, router, principal, http.MethodPost, "/api/v1/withdrawals", body, "outbound-lifecycle-1")
	if created.Code != http.StatusAccepted {
		t.Fatalf("create withdrawal status=%d body=%s", created.Code, created.Body.String())
	}
	createdDocument := outboundLifecycleDocument(t, created)
	withdrawalID, err := uuid.Parse(createdDocument["id"].(string))
	if err != nil || withdrawalID == uuid.Nil || createdDocument["status"] != "queued" {
		t.Fatalf("created withdrawal document = %#v", createdDocument)
	}

	replayed := outboundLifecycleRequest(t, router, principal, http.MethodPost, "/api/v1/withdrawals", body, "outbound-lifecycle-1")
	if replayed.Code != http.StatusAccepted || replayed.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("withdrawal replay status/header=%d/%q body=%s", replayed.Code, replayed.Header().Get("Idempotent-Replayed"), replayed.Body.String())
	}
	replayedDocument := outboundLifecycleDocument(t, replayed)
	if replayedDocument["id"] != withdrawalID.String() {
		t.Fatalf("replayed withdrawal id = %#v, want %s", replayedDocument["id"], withdrawalID)
	}
	assertOutboundLifecycleCommandCount(t, fixture, withdrawalID)

	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	worker := nativeWorker(t, fixture, node)
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("broadcast outbound lifecycle withdrawal: %v", err)
	}
	if len(node.sent) != 1 {
		t.Fatalf("outbound lifecycle sends = %d, want 1", len(node.sent))
	}
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("idle outbound lifecycle replay: %v", err)
	}
	if len(node.sent) != 1 {
		t.Fatalf("idle worker rebroadcast; sends = %d", len(node.sent))
	}

	var signed types.Transaction
	if err := signed.UnmarshalBinary(node.sent[0]); err != nil {
		t.Fatalf("decode outbound lifecycle wire transaction: %v", err)
	}
	if signed.Hash().Hex() == "" || signed.Value().String() != "1000000000000000000" {
		t.Fatalf("outbound lifecycle signed transaction = hash=%s value=%s", signed.Hash(), signed.Value())
	}
	rpc := newOutboundLifecycleRPC(t, &signed)
	source, err := chainevm.NewRPCSource(rpc, chainevm.RPCSourceConfig{ChainID: big.NewInt(8453)})
	if err != nil {
		t.Fatalf("construct outbound lifecycle RPC source: %v", err)
	}
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: fixture.nativeAssetID, Decimals: 18}, nil)
	if err != nil {
		t.Fatalf("construct outbound lifecycle decoder: %v", err)
	}
	writer, err := canonical.NewWriter(
		fixture.db,
		canonical.WithAddressMode(fixture.blockchainID, canonical.AddressCaseInsensitive),
	)
	if err != nil {
		t.Fatalf("construct outbound lifecycle canonical writer: %v", err)
	}
	scanner, err := scan.NewScanner[chainevm.Observation](fixture.db, source, decoder, writer, scan.Config{
		Stream:       chainevm.Stream,
		BlockchainID: fixture.blockchainID, AllowlistRevision: outboundLifecycleRevision,
		Owner: "outbound-lifecycle-scanner", Provider: "test:node-rpc",
		LeaseDuration: time.Minute, MaxReorgDepth: 8,
	})
	if err != nil {
		t.Fatalf("construct outbound lifecycle scanner: %v", err)
	}
	if result, err := scanner.Provision(ctx); err != nil || result.Outcome != scan.OutcomeProvisioned ||
		result.NextPosition != int64(outboundLifecycleAnchor+1) {
		t.Fatalf("provision outbound lifecycle scanner: result=%+v err=%v", result, err)
	}

	rpc.head = outboundLifecycleAnchor + 1
	if result, err := scanner.RunOnce(ctx); err != nil || result.Outcome != scan.OutcomeBlock ||
		result.Canonical.TransactionsCreated != 1 || result.Canonical.EventsCreated != 2 {
		t.Fatalf("ingest outbound lifecycle transaction: result=%+v err=%v", result, err)
	}
	linked, err := fixture.store.processNextCanonicalWithdrawalAllNetworks(ctx, "outbound-lifecycle-settlement")
	if err != nil || !linked.Linked || linked.Settled || linked.Status != models.WithdrawalStatusConfirming {
		t.Fatalf("link outbound lifecycle withdrawal: result=%+v err=%v", linked, err)
	}
	processor, err := confirmationworker.NewProcessor(fixture.db, "outbound-lifecycle-confirmations")
	if err != nil {
		t.Fatalf("construct outbound lifecycle confirmation processor: %v", err)
	}
	if err := processor.ProcessNext(ctx, fixture.blockchainID, chainevm.Stream); err != nil {
		t.Fatalf("advance outbound lifecycle first confirmation: %v", err)
	}
	assertOutboundLifecycleWithdrawalAPI(t, router, principal, withdrawalID, "confirming", 1, 1)

	rpc.head = outboundLifecycleAnchor + 2
	if result, err := scanner.RunOnce(ctx); err != nil || result.Outcome != scan.OutcomeBlock ||
		result.Canonical.TransactionsCreated != 0 {
		t.Fatalf("ingest outbound lifecycle confirmation block: result=%+v err=%v", result, err)
	}
	if err := processor.ProcessNext(ctx, fixture.blockchainID, chainevm.Stream); err != nil {
		t.Fatalf("confirm outbound lifecycle transaction: %v", err)
	}
	settled, err := fixture.store.processNextCanonicalWithdrawalAllNetworks(ctx, "outbound-lifecycle-settlement")
	if err != nil || !settled.Settled || settled.Status != models.WithdrawalStatusConfirmed ||
		settled.WithdrawalID != withdrawalID {
		t.Fatalf("settle outbound lifecycle withdrawal: result=%+v err=%v", settled, err)
	}

	assertOutboundLifecycleWithdrawalAPI(t, router, principal, withdrawalID, "confirmed", 2, 0)
	assertOutboundLifecycleBalanceAPI(
		t, router, principal, fixture.blockchainID, fixture.nativeAssetID, "3.99997375",
	)
	assertOutboundLifecycleReplay(t, fixture, scanner, processor, withdrawalID, signed.Hash().Hex())
}

func seedOutboundLifecycleFixture(t *testing.T) preparationFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	now := databaseTime(t, db)
	createdAt := now.Add(-2 * time.Minute)
	signer := testWallet(t, strings.Repeat("1", 64))
	signerAddress := strings.ToLower(signer.GetAddress().Hex())
	nativeCoinID := uuid.New()
	createModel(t, db, &models.Coin{
		ID: nativeCoinID, Code: "outbound-lifecycle-" + uuid.NewString(),
		Name: "Outbound Lifecycle Ether", Symbol: "OLETH", IsActive: true,
	})
	chainID := uuid.New()
	createModel(t, db, &models.Chain{
		ID: chainID, Code: "evm-8453", Name: "Outbound Lifecycle EVM", Symbol: "OLETH",
		NativeCoinID: &nativeCoinID, IsActive: true,
	})
	blockchainID := uuid.New()
	createModel(t, db, &models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "Outbound Lifecycle EVM Test",
		Symbol: "OLETH", Network: models.BlockchainNetwork("EVM"),
	})
	nativeAssetID := uuid.New()
	manifest := datatypes.JSON([]byte(fmt.Sprintf(
		`[{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`,
		nativeAssetID,
	)))
	createModel(t, db, &models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: outboundLifecycleRevision,
		Manifest: manifest, AssetCount: 1, ContentHash: "sha256:outbound-lifecycle-" + blockchainID.String(),
		CreatedBy: "outbound-lifecycle-test", ActivatedAt: now.Add(-time.Minute), CreatedAt: createdAt,
	})
	decimals := 18
	createModel(t, db, &models.CanonicalAsset{
		ID: nativeAssetID, CoinID: nativeCoinID, BlockchainID: blockchainID,
		AssetKey: "native", Standard: models.AssetStandardNative,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity: datatypes.JSON([]byte(`{"kind":"native"}`)), RegisteredRevision: outboundLifecycleRevision,
	})
	verifiedPosition := int64(1)
	createModel(t, db, &models.ChainAssetState{
		ChainAssetID: nativeAssetID, BlockchainID: blockchainID,
		State: models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true, SweepEnabled: false,
		AllowlistRevision: outboundLifecycleRevision, VerifiedPosition: &verifiedPosition,
		Verification: datatypes.JSON([]byte(`{"test":true}`)),
	})
	createModel(t, db, &models.ChainRuntimeIdentity{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: "8453",
		ActivatedAt: now.Add(-time.Minute), CreatedBy: "outbound-lifecycle-test",
		ChangeReason: "test runtime identity", CreatedAt: createdAt,
	})
	createModel(t, db, &models.ChainSignerBinding{
		BlockchainID: blockchainID, SignerProfile: "outbound-lifecycle-test",
		DerivationScheme: "bip44", CoinType: 60, MainAddress: signerAddress,
		MainDerivationPath: "m/44'/60'/0'/0/0", ActivatedAt: now.Add(-time.Minute),
		CreatedBy: "outbound-lifecycle-test", ChangeReason: "test signer binding", CreatedAt: createdAt,
	})
	seedOutboundLifecycleCheckpoint(t, db, blockchainID, now)
	policyID := uuid.New()
	createModel(t, db, &models.ConfirmationPolicy{
		ID: policyID, BlockchainID: blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: outboundLifecycleInt64(outboundLifecycleRequired),
		CreatedBy: "outbound-lifecycle-test", ChangeReason: "deterministic two-block test policy",
		ActivatedAt: now.Add(-time.Minute), CreatedAt: createdAt,
	})
	createModel(t, db, &models.ConfirmationPolicyHead{
		BlockchainID: blockchainID, PolicyID: policyID, PolicyVersion: 1,
		ActivatedBy: "outbound-lifecycle-test", ActivationReason: "initial test policy",
		ActivatedAt: now.Add(-time.Minute), CreatedAt: createdAt, UpdatedAt: createdAt,
	})
	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("construct outbound lifecycle store: %v", err)
	}
	return preparationFixture{
		storeFixture: storeFixture{
			db: db, store: store, blockchainID: blockchainID, nativeAssetID: nativeAssetID,
			runtimeActive: now.Add(-time.Minute), signerActive: now.Add(-time.Minute),
		},
		signerAddress: signerAddress,
	}
}

func seedOutboundLifecycleCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, now time.Time) {
	t.Helper()
	anchor := outboundLifecycleAnchorHeader()
	position, lag := int64(outboundLifecycleAnchor), int64(0)
	hash, parentHash := anchor.Hash().Hex(), anchor.ParentHash.Hex()
	blockTime := time.Unix(int64(anchor.Time), 0).UTC()
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: position,
		BlockHash: &hash, ParentHash: &parentHash, BlockTime: &blockTime,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityConfirmed,
		Metadata:  datatypes.JSON([]byte(`{"outbound_lifecycle_anchor":true}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, db, &block)
	createModel(t, db, &models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: blockchainID, Stream: chainevm.Stream,
		NextPosition: position + 1, LastBlockID: &block.ID, LastBlockHash: &hash,
		AllowlistRevision: outboundLifecycleRevision, Version: 1,
		ObservedPosition: &position, ObservedHash: &hash,
		SafePosition: &position, SafeHash: &hash,
		FinalizedPosition: &position, FinalizedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag, CreatedAt: now, UpdatedAt: now,
	})
}

func seedOutboundLifecycleBalanceWallet(t *testing.T, fixture preparationFixture) uuid.UUID {
	t.Helper()
	now := databaseTime(t, fixture.db)
	walletID := uuid.New()
	createModel(t, fixture.db, &models.DepositWallet{
		ID: walletID, ProjectID: testProjectID, BlockchainID: fixture.blockchainID,
		ExternalID: "outbound-lifecycle-balance", RequestedAddressType: "evm_hex",
		Status: models.DepositWalletStatusQueued, HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "outbound-lifecycle-test",
		CreatedAt: now, UpdatedAt: now,
	})
	createModel(t, fixture.db, &models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: fixture.blockchainID,
		ChainAssetID: fixture.nativeAssetID, AllowlistRevision: outboundLifecycleRevision, CreatedAt: now,
	})
	return walletID
}

func outboundLifecyclePrincipal(t *testing.T) apiauth.Principal {
	t.Helper()
	digest := sha256.Sum256([]byte("outbound-lifecycle-secret"))
	config := fmt.Sprintf(
		`[{"id":"outbound-lifecycle-key","project_id":%q,"sha256":%q,"scopes":["ledger:read","withdrawals:write"]}]`,
		testProjectID, hex.EncodeToString(digest[:]),
	)
	verifier, err := apiauth.NewVerifier(config)
	if err != nil {
		t.Fatalf("construct outbound lifecycle API verifier: %v", err)
	}
	principal, ok := verifier.Authenticate("outbound-lifecycle-secret")
	if !ok {
		t.Fatal("authenticate outbound lifecycle API principal")
	}
	return principal
}

func outboundLifecycleRequest(
	t *testing.T,
	router http.Handler,
	principal apiauth.Principal,
	method, target, body, idempotencyKey string,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		request.Header.Set("Idempotency-Key", idempotencyKey)
	}
	request = request.WithContext(reqctx.WithRequestID(
		apiauth.WithPrincipal(request.Context(), principal), "outbound-lifecycle-e2e",
	))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func outboundLifecycleDocument(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(response.Body)
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("decode outbound lifecycle response: %v", err)
	}
	return document
}

func newOutboundLifecycleRPC(t *testing.T, transaction *types.Transaction) *outboundLifecycleRPC {
	t.Helper()
	anchorHeader := outboundLifecycleAnchorHeader()
	transactionHeader := &types.Header{
		ParentHash: anchorHeader.Hash(), Number: new(big.Int).SetUint64(outboundLifecycleAnchor + 1),
		GasLimit: 30_000_000, Time: anchorHeader.Time + 12,
	}
	transactionBlock := types.NewBlockWithHeader(transactionHeader).WithBody(types.Body{Transactions: []*types.Transaction{transaction}})
	confirmationHeader := &types.Header{
		ParentHash: transactionBlock.Hash(), Number: new(big.Int).SetUint64(outboundLifecycleAnchor + 2),
		GasLimit: 30_000_000, Time: transactionHeader.Time + 12,
	}
	confirmationBlock := types.NewBlockWithHeader(confirmationHeader)
	receipt := &types.Receipt{
		Type: transaction.Type(), Status: types.ReceiptStatusSuccessful,
		GasUsed: 21_000, EffectiveGasPrice: transaction.GasPrice(),
		TxHash: transaction.Hash(), BlockHash: transactionBlock.Hash(),
		BlockNumber: transactionBlock.Number(), TransactionIndex: 0, Logs: []*types.Log{},
	}
	return &outboundLifecycleRPC{
		head: outboundLifecycleAnchor,
		headers: map[string]*types.Header{
			new(big.Int).SetUint64(outboundLifecycleAnchor).String():     anchorHeader,
			new(big.Int).SetUint64(outboundLifecycleAnchor + 1).String(): transactionBlock.Header(),
			new(big.Int).SetUint64(outboundLifecycleAnchor + 2).String(): confirmationBlock.Header(),
			"-4": anchorHeader,
			"-3": anchorHeader,
		},
		blocks: map[uint64]*types.Block{
			outboundLifecycleAnchor + 1: transactionBlock,
			outboundLifecycleAnchor + 2: confirmationBlock,
		},
		receipts: map[common.Hash]*types.Receipt{transaction.Hash(): receipt},
	}
}

func outboundLifecycleAnchorHeader() *types.Header {
	return &types.Header{
		ParentHash: common.HexToHash("0x1000"), Number: new(big.Int).SetUint64(outboundLifecycleAnchor),
		GasLimit: 30_000_000, Time: outboundLifecycleAnchorTS,
	}
}

func assertOutboundLifecycleCommandCount(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID) {
	t.Helper()
	if got := count(t, fixture, &models.Withdrawal{}, "id = ?", withdrawalID); got != 1 {
		t.Fatalf("durable withdrawal commands = %d, want 1", got)
	}
	if got := count(t, fixture, &models.IdempotencyKey{}, "project_id = ? AND idempotency_key = ?", testProjectID, "outbound-lifecycle-1"); got != 1 {
		t.Fatalf("durable idempotency claims = %d, want 1", got)
	}
	if got := count(t, fixture, &models.OutboxEvent{}, "aggregate_id = ? AND event_type = 'withdrawal.queued'", withdrawalID.String()); got != 1 {
		t.Fatalf("withdrawal.queued events = %d, want 1", got)
	}
}

func assertOutboundLifecycleWithdrawalAPI(
	t *testing.T,
	router http.Handler,
	principal apiauth.Principal,
	withdrawalID uuid.UUID,
	status string,
	current, remaining int64,
) {
	t.Helper()
	response := outboundLifecycleRequest(
		t, router, principal, http.MethodGet, "/api/v1/withdrawals/"+withdrawalID.String(), "", "",
	)
	if response.Code != http.StatusOK {
		t.Fatalf("get outbound lifecycle withdrawal status=%d body=%s", response.Code, response.Body.String())
	}
	document := outboundLifecycleDocument(t, response)
	transaction, ok := document["transaction"].(map[string]any)
	if document["id"] != withdrawalID.String() || document["status"] != status || !ok ||
		transaction["status"] != map[string]string{"confirming": "confirming", "confirmed": "confirmed"}[status] {
		t.Fatalf("outbound lifecycle withdrawal read model = %#v", document)
	}
	confirmations, ok := transaction["confirmations"].(map[string]any)
	if !ok || confirmations["current"] != json.Number(fmt.Sprint(current)) ||
		confirmations["required"] != json.Number(fmt.Sprint(outboundLifecycleRequired)) ||
		confirmations["remaining"] != json.Number(fmt.Sprint(remaining)) {
		t.Fatalf("outbound lifecycle confirmations = %#v", transaction["confirmations"])
	}
}

func assertOutboundLifecycleBalanceAPI(
	t *testing.T,
	router http.Handler,
	principal apiauth.Principal,
	networkID, assetID uuid.UUID,
	want string,
) {
	t.Helper()
	response := outboundLifecycleRequest(
		t, router, principal, http.MethodGet,
		"/api/v1/balances?network_id="+networkID.String(), "", "",
	)
	if response.Code != http.StatusOK {
		t.Fatalf("get outbound lifecycle balance status=%d body=%s", response.Code, response.Body.String())
	}
	document := outboundLifecycleDocument(t, response)
	balances, ok := document["balances"].([]any)
	if !ok || len(balances) != 1 {
		t.Fatalf("outbound lifecycle balances = %#v", document["balances"])
	}
	balance, ok := balances[0].(map[string]any)
	if !ok || balance["asset_id"] != assetID.String() || balance["confirmed"] != want ||
		balance["held"] != "0" || balance["available"] != want {
		t.Fatalf("outbound lifecycle exact balance = %#v", balances[0])
	}
}

func assertOutboundLifecycleReplay(
	t *testing.T,
	fixture preparationFixture,
	scanner *scan.Scanner[chainevm.Observation],
	processor *confirmationworker.Processor,
	withdrawalID uuid.UUID,
	txHash string,
) {
	t.Helper()
	if _, err := fixture.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "outbound-lifecycle-settlement"); !errors.Is(err, ErrNoCanonicalWithdrawal) {
		t.Fatalf("terminal settlement replay = %v, want ErrNoCanonicalWithdrawal", err)
	}
	if err := processor.ProcessNext(t.Context(), fixture.blockchainID, chainevm.Stream); !errors.Is(err, confirmationworker.ErrNoTransaction) {
		t.Fatalf("terminal confirmation replay = %v, want ErrNoTransaction", err)
	}
	if result, err := scanner.RunOnce(t.Context()); err != nil || result.Outcome != scan.OutcomeNoWork {
		t.Fatalf("terminal scanner replay: result=%+v err=%v", result, err)
	}
	for name, got := range map[string]int64{
		"withdrawals":         count(t, fixture, &models.Withdrawal{}, "id = ?", withdrawalID),
		"signed intents":      count(t, fixture, &SignedTransactionIntent{}, "withdrawal_id = ?", withdrawalID),
		"accepted broadcasts": count(t, fixture, &OutboundBroadcastAttempt{}, "withdrawal_id = ? AND status = 'accepted'", withdrawalID),
		"chain transactions":  count(t, fixture, &models.ChainTransaction{}, "blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, strings.ToLower(txHash)),
		"settlement postings": count(t, fixture, &models.ProjectAssetPosting{}, "withdrawal_id = ? AND source_type = 'withdrawal_settlement'", withdrawalID),
		"confirmed events":    count(t, fixture, &models.OutboxEvent{}, "aggregate_id = ? AND event_type = 'withdrawal.confirmed'", withdrawalID.String()),
	} {
		want := int64(1)
		if name == "settlement postings" {
			want = 2
		}
		if got != want {
			t.Fatalf("outbound lifecycle %s = %d, want %d", name, got, want)
		}
	}

	// The terminal event names what was paid. EVM's own settlement payload
	// omitted the amount entirely, so a merchant receiving `withdrawal.confirmed`
	// still had to call back to learn what it was for.
	var carriesMoney int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM outbox_events AS event
		  JOIN withdrawals AS withdrawal ON withdrawal.id::text = event.aggregate_id
		 WHERE withdrawal.id = ? AND event.event_type = 'withdrawal.confirmed'
		   AND event.payload -> 'amounts' = jsonb_build_array(jsonb_build_object(
		           'chain_asset_id', withdrawal.chain_asset_id::text,
		           'amount', withdrawal.raw_amount))
	`, withdrawalID).Scan(&carriesMoney).Error; err != nil {
		t.Fatalf("load the confirmed lifecycle event: %v", err)
	}
	if carriesMoney != 1 {
		t.Fatal("the confirmed EVM withdrawal event does not carry its amount and asset")
	}
}

func outboundLifecycleInt64(value int64) *int64 { return &value }
