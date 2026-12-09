package repositories_test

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
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical/canonicaltest"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	historyevm "github.com/devforth/fiatless/application/backend/internal/historybackfill/evm"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const lifecycleEVMChainID int64 = 11155111

type lifecycleEVMSource struct {
	heads       scan.Heads
	headers     map[uint64]scan.BlockHeader
	blocks      map[uint64]scan.BlockEnvelope[chainevm.Observation]
	headerCalls []uint64
	blockCalls  []uint64
}

func (s *lifecycleEVMSource) Heads(context.Context) (scan.Heads, error) {
	return s.heads, nil
}

func (s *lifecycleEVMSource) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	s.headerCalls = append(s.headerCalls, position)
	header, ok := s.headers[position]
	if !ok {
		return scan.BlockHeader{}, fmt.Errorf("missing lifecycle header %d", position)
	}
	return header, nil
}

func (s *lifecycleEVMSource) Block(_ context.Context, position uint64) (scan.BlockEnvelope[chainevm.Observation], error) {
	s.blockCalls = append(s.blockCalls, position)
	block, ok := s.blocks[position]
	if !ok {
		return scan.BlockEnvelope[chainevm.Observation]{}, fmt.Errorf("missing lifecycle block %d", position)
	}
	return block, nil
}

// Block-walking methods refuse: this path reads one transaction at a time, and the wallet's state is untouched.
type lifecycleEVMNode struct {
	header       *types.Header
	transaction  *types.Transaction
	receipt      *types.Receipt
	byHashCalls  int
	receiptCalls int
	headerCalls  int
	stateCalls   int
}

func (n *lifecycleEVMNode) CallContext(_ context.Context, result any, method string, _ ...any) error {
	n.stateCalls++
	nonce, ok := result.(*hexutil.Uint64)
	if !ok || method != "eth_getTransactionCount" {
		return fmt.Errorf("lifecycle node does not answer %s", method)
	}
	*nonce = 0
	return nil
}

func (n *lifecycleEVMNode) BalanceAtCanonicalHash(context.Context, common.Address, common.Hash) (*big.Int, error) {
	n.stateCalls++
	return new(big.Int), nil
}

func (n *lifecycleEVMNode) ERC20BalanceAtCanonicalHash(
	context.Context, common.Address, common.Address, common.Hash,
) (*big.Int, error) {
	n.stateCalls++
	return new(big.Int), nil
}

func (n *lifecycleEVMNode) CodeAtCanonicalHash(context.Context, common.Address, common.Hash) ([]byte, error) {
	n.stateCalls++
	return []byte{}, nil
}

func (n *lifecycleEVMNode) BlockNumber(context.Context) (uint64, error) {
	return 0, errors.New("historical import never asks the node for its head")
}

func (n *lifecycleEVMNode) BlockByNumber(context.Context, *big.Int) (*types.Block, error) {
	return nil, errors.New("historical import never walks node blocks")
}

func (n *lifecycleEVMNode) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	n.headerCalls++
	if number == nil || !number.IsUint64() || number.Uint64() != n.header.Number.Uint64() {
		return nil, fmt.Errorf("lifecycle node has no header %v", number)
	}
	return n.header, nil
}

func (n *lifecycleEVMNode) TransactionReceipt(_ context.Context, hash common.Hash) (*types.Receipt, error) {
	n.receiptCalls++
	if hash != n.transaction.Hash() {
		return nil, fmt.Errorf("lifecycle node has no receipt %s", hash)
	}
	return n.receipt, nil
}

func (n *lifecycleEVMNode) TransactionByHash(
	_ context.Context,
	hash common.Hash,
) (*types.Transaction, bool, error) {
	n.byHashCalls++
	if hash != n.transaction.Hash() {
		return nil, false, nil
	}
	return n.transaction, false, nil
}

func newLifecycleEVMNode(t *testing.T, to string, position int64, blockTime time.Time) *lifecycleEVMNode {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate lifecycle sender key: %v", err)
	}
	recipient := common.HexToAddress(to)
	value, ok := new(big.Int).SetString("2000000000000000000", 10)
	if !ok {
		t.Fatal("parse lifecycle transfer value")
	}
	transaction, err := types.SignTx(types.NewTx(&types.LegacyTx{
		Nonce: 0, GasPrice: big.NewInt(1_000_000_000), Gas: 21_000,
		To: &recipient, Value: value,
	}), types.LatestSignerForChainID(big.NewInt(lifecycleEVMChainID)), key)
	if err != nil {
		t.Fatalf("sign lifecycle transaction: %v", err)
	}
	header := &types.Header{
		ParentHash: common.HexToHash("0x" + strings.Repeat("cd", 32)),
		Number:     big.NewInt(position),
		GasLimit:   30_000_000,
		Time:       uint64(blockTime.Unix()),
		Extra:      []byte("fiatless-lifecycle-anchor"),
	}
	block := types.NewBlockWithHeader(header).WithBody(types.Body{
		Transactions: []*types.Transaction{transaction},
	})
	return &lifecycleEVMNode{
		header:      header,
		transaction: transaction,
		receipt: &types.Receipt{
			Type: transaction.Type(), Status: types.ReceiptStatusSuccessful,
			GasUsed: 21_000, EffectiveGasPrice: big.NewInt(1_000_000_000),
			TxHash: transaction.Hash(), BlockHash: block.Hash(),
			BlockNumber: new(big.Int).Set(header.Number), TransactionIndex: 0,
			Logs: []*types.Log{},
		},
	}
}

func TestCanonicalEVMLifecycleFromAllocationThroughPublicReadModel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	network := canonicaltest.NewNetwork(t, db, "evm-lifecycle")
	const frozenH int64 = 100

	controlledAddress := "0x" + strings.Repeat("a1", 20)
	node := newLifecycleEVMNode(t, controlledAddress, frozenH, time.Now().UTC().Add(-time.Minute))
	// Anchor H on the node's own header hash, so the frozen boundary is one the node can prove.
	if err := db.Exec(
		`UPDATE chain_blocks SET block_hash = ?, parent_hash = ?, block_time = ? WHERE id = ?`,
		node.header.Hash().Hex(), node.header.ParentHash.Hex(),
		time.Unix(int64(node.header.Time), 0).UTC(), network.BlockID,
	).Error; err != nil {
		t.Fatalf("adopt the node header as the lifecycle anchor: %v", err)
	}

	var anchor models.ChainBlock
	if err := db.First(&anchor, "id = ?", network.BlockID).Error; err != nil {
		t.Fatalf("load lifecycle anchor: %v", err)
	}
	if anchor.BlockHash == nil || anchor.ParentHash == nil || anchor.BlockTime == nil ||
		anchor.Position != frozenH {
		t.Fatalf("invalid lifecycle anchor: %#v", anchor)
	}

	controlled := controlledAddress
	external := "0x" + strings.Repeat("b2", 20)
	wallet := network.SeedWallet(t, controlled, false)
	seedLifecycleDeposit(t, db, network, wallet.WalletID, controlled)

	writer, err := canonical.NewWriter(
		db,
		canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive),
	)
	if err != nil {
		t.Fatalf("construct lifecycle canonical writer: %v", err)
	}
	decoder, err := chainevm.NewDecoder(chainevm.Asset{
		ChainAssetID: network.AssetID,
		Decimals:     18,
	}, nil)
	if err != nil {
		t.Fatalf("construct lifecycle decoder: %v", err)
	}

	anchorHead := scan.Head{Position: uint64(frozenH), Hash: *anchor.BlockHash}
	source := &lifecycleEVMSource{
		heads: scan.Heads{
			Observed:   anchorHead,
			Safe:       &anchorHead,
			Finalized:  &anchorHead,
			ObservedAt: time.Now().UTC(),
		},
		headers: map[uint64]scan.BlockHeader{
			uint64(frozenH): {
				Position: uint64(frozenH), Hash: *anchor.BlockHash,
				ParentHash: *anchor.ParentHash, BlockTime: anchor.BlockTime.UTC(),
			},
		},
		blocks: make(map[uint64]scan.BlockEnvelope[chainevm.Observation]),
	}
	scanner, err := scan.NewScanner[chainevm.Observation](db, scan.Envelopes[chainevm.Observation](source), decoder, writer, scan.Config{
		Stream:            chainevm.Stream,
		BlockchainID:      network.BlockchainID,
		AllowlistRevision: 1,
		Owner:             "evm-lifecycle-scanner",
		Provider:          "test:geth",
		LeaseDuration:     time.Minute,
		MaxReorgDepth:     8,
	})
	if err != nil {
		t.Fatalf("construct lifecycle scanner: %v", err)
	}
	provisioned, err := scanner.Provision(ctx)
	if err != nil {
		t.Fatalf("provision lifecycle H/H+1 checkpoint: %v", err)
	}
	if provisioned.Outcome != scan.OutcomeProvisioned || provisioned.Position == nil ||
		*provisioned.Position != frozenH || provisioned.NextPosition != frozenH+1 {
		t.Fatalf("lifecycle provision result = %#v", provisioned)
	}
	if len(source.headerCalls) != 1 || source.headerCalls[0] != uint64(frozenH) || len(source.blockCalls) != 0 {
		t.Fatalf("bootstrap header/block calls = %v/%v", source.headerCalls, source.blockCalls)
	}

	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(
		historybackfill.EVMEnrollmentPlan(network.BlockchainID, time.Minute, 4),
	)
	if err != nil {
		t.Fatalf("construct lifecycle activation enqueuer: %v", err)
	}
	testutil.SetCreationFloor(t, db, wallet.WalletID)
	if enrolled, err := enqueuer.EnqueueExistingWallets(ctx, db, []uuid.UUID{network.BlockchainID}, 1); err != nil ||
		enrolled.Processed != 1 {
		t.Fatalf("enroll the lifecycle wallet and freeze H: %+v, %v", enrolled, err)
	}
	assertLifecycleHistoryBoundary(t, db, wallet.WalletID, frozenH, *anchor.BlockHash)

	assetLoader, err := historyevm.NewSQLAssetLoader(db)
	if err != nil {
		t.Fatalf("construct lifecycle history asset loader: %v", err)
	}
	canonicalNode, err := chainevm.NewRPCSource(node, chainevm.RPCSourceConfig{
		ChainID: big.NewInt(lifecycleEVMChainID),
	})
	if err != nil {
		t.Fatalf("construct lifecycle canonical node source: %v", err)
	}
	adapter, err := historyevm.NewAdapter(network.BlockchainID, db, node, canonicalNode, assetLoader)
	if err != nil {
		t.Fatalf("construct lifecycle history adapter: %v", err)
	}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		t.Fatalf("construct lifecycle history registry: %v", err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		t.Fatalf("construct lifecycle history page writer: %v", err)
	}
	historyStore, err := historybackfill.NewSQLStore(db, pageWriter)
	if err != nil {
		t.Fatalf("construct lifecycle history store: %v", err)
	}
	historyConfig := historybackfill.DefaultConfig()
	historyConfig.WorkerID = "evm-lifecycle-history"
	historyConfig.LeaseDuration = 2 * time.Second
	historyConfig.HeartbeatPeriod = 200 * time.Millisecond
	historyConfig.AttemptTimeout = time.Second
	historyConfig.ShutdownBudget = 500 * time.Millisecond
	historyConfig.RetryBaseDelay = time.Millisecond
	historyConfig.RetryMaximumDelay = 10 * time.Millisecond
	historyWorker, err := historybackfill.NewWorker(historyStore, registry, historyConfig)
	if err != nil {
		t.Fatalf("construct lifecycle history worker: %v", err)
	}
	// A fresh wallet is proved from its own state at H: nothing to relink, so the node is asked no transaction.
	handled, err := historyWorker.RunOnce(ctx)
	if err != nil || !handled {
		t.Fatalf("prove lifecycle history through H: handled=%v err=%v", handled, err)
	}
	if node.byHashCalls != 0 || node.receiptCalls != 0 || node.headerCalls != 1 || node.stateCalls == 0 {
		t.Fatalf("canonical node calls byhash/receipt/header/state = %d/%d/%d/%d",
			node.byHashCalls, node.receiptCalls, node.headerCalls, node.stateCalls)
	}
	if handled, err := historyWorker.RunOnce(ctx); err != nil || handled {
		t.Fatalf("completed history replay = handled=%v err=%v", handled, err)
	}
	assertLifecycleHistoryCompleted(t, db, wallet.WalletID)

	// The customer pays the wallet in H+1, after its history: the live scanner records it.
	txHash := strings.ToLower(node.transaction.Hash().Hex())
	for position := frozenH + 1; position <= frozenH+14; position++ {
		hash := lifecycleHash(position)
		parentHash := *anchor.BlockHash
		if position > frozenH+1 {
			parentHash = lifecycleHash(position - 1)
		}
		block := scan.BlockEnvelope[chainevm.Observation]{
			Position: uint64(position), Hash: hash, ParentHash: parentHash,
			BlockTime: anchor.BlockTime.Add(time.Duration(position-frozenH) * time.Second).UTC(),
		}
		if position == frozenH+1 {
			block.Observations = []chainevm.Observation{{
				TxHash: txHash, BlockHash: hash, BlockNumber: uint64(position), From: external, To: &controlled,
				ValueAtomic: "2000000000000000000", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
			}}
		}
		source.blocks[uint64(position)] = block
	}
	scanTo := func(last int64) {
		t.Helper()
		head := scan.Head{Position: uint64(last), Hash: lifecycleHash(last)}
		source.heads = scan.Heads{Observed: head, Safe: &head, Finalized: &head, ObservedAt: time.Now().UTC()}
		for {
			result, runErr := scanner.RunOnce(ctx)
			if runErr != nil {
				t.Fatalf("scan lifecycle live blocks to %d: %v", last, runErr)
			}
			if result.Outcome != scan.OutcomeBlock || result.Position == nil {
				t.Fatalf("live result short of %d = %#v", last, result)
			}
			if *result.Position == last {
				return
			}
		}
	}
	scanTo(frozenH + 1)

	var transaction models.ChainTransaction
	if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?", network.BlockchainID, txHash).Error; err != nil {
		t.Fatalf("load the scanned lifecycle transaction: %v", err)
	}
	if transaction.InclusionPosition == nil || *transaction.InclusionPosition != frozenH+1 ||
		transaction.InclusionBlockHash == nil || *transaction.InclusionBlockHash != lifecycleHash(frozenH+1) ||
		transaction.InclusionBlockID == nil {
		t.Fatalf("scanned lifecycle transaction inclusion = %#v", transaction)
	}

	processor, err := confirmationworker.NewProcessor(db, "evm-lifecycle-confirmations")
	if err != nil {
		t.Fatalf("construct lifecycle confirmation processor: %v", err)
	}
	if err := processor.ProcessNext(ctx, network.BlockchainID, chainevm.Stream); err != nil {
		t.Fatalf("calculate lifecycle confirmation gap at H+1: %v", err)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirming ||
		transaction.CurrentConfirmationCount == nil || *transaction.CurrentConfirmationCount != 1 ||
		transaction.RemainingConfirmationCount == nil || *transaction.RemainingConfirmationCount != 13 {
		t.Fatalf("confirmation gap at H+1 = %#v", transaction)
	}
	assertLifecyclePostingCount(t, db, 0)

	scanTo(frozenH + 14)
	if len(source.blockCalls) != 14 || source.blockCalls[0] != uint64(frozenH+1) {
		t.Fatalf("live scanner calls = %v, want first H+1=%d", source.blockCalls, frozenH+1)
	}
	for index, position := range source.blockCalls {
		if position != uint64(frozenH+1+int64(index)) {
			t.Fatalf("live scanner call %d = %d, want contiguous %d", index, position, frozenH+1+int64(index))
		}
	}

	if err := processor.ProcessNext(ctx, network.BlockchainID, chainevm.Stream); err != nil {
		t.Fatalf("confirm lifecycle transaction after contiguous live scan: %v", err)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed ||
		transaction.CurrentConfirmationCount == nil || *transaction.CurrentConfirmationCount != 14 ||
		transaction.RemainingConfirmationCount == nil || *transaction.RemainingConfirmationCount != 0 ||
		transaction.ProgressPercent == nil || *transaction.ProgressPercent != 100 ||
		transaction.ProcessedPosition == nil || *transaction.ProcessedPosition != frozenH+14 {
		t.Fatalf("confirmed lifecycle transaction = %#v", transaction)
	}
	if err := processor.ProcessNext(ctx, network.BlockchainID, chainevm.Stream); !errors.Is(err, confirmationworker.ErrNoTransaction) {
		t.Fatalf("idle lifecycle confirmation worker = %v", err)
	}
	assertLifecyclePostingAndBalance(t, db, network, transaction.ID)
	assertLifecyclePublicReadModel(t, db, network, wallet.WalletID, transaction.ID, txHash)
}

func seedLifecycleDeposit(
	t *testing.T,
	db *gorm.DB,
	network canonicaltest.Network,
	walletID uuid.UUID,
	address string,
) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	addressType := "evm_hex"
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID:                walletID,
		BlockchainID:      network.BlockchainID,
		WalletID:          &walletID,
		ExternalID:        "evm-lifecycle-" + walletID.String(),
		ActualAddressType: &addressType,
		Address:           &address,
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		RequestedBy:       "evm-lifecycle-test",
		CreatedAt:         now,
		UpdatedAt:         now,
	}).Error; err != nil {
		t.Fatalf("seed lifecycle deposit for %s: %v", address, err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: walletID,
		BlockchainID:    network.BlockchainID,
		ChainAssetID:    network.AssetID,
		CreatedAt:       now,
	}).Error; err != nil {
		t.Fatalf("seed lifecycle requested asset: %v", err)
	}
}

func assertLifecycleHistoryBoundary(
	t *testing.T,
	db *gorm.DB,
	depositWalletID uuid.UUID,
	wantPosition int64,
	wantHash string,
) {
	t.Helper()
	var jobs []models.HistoryBackfillJob
	if err := db.Where("deposit_wallet_id = ?", depositWalletID).Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Stream != historyevm.StreamHistory ||
		jobs[0].Status != models.HistoryBackfillJobStatusPending {
		t.Fatalf("activated lifecycle history jobs = %#v", jobs)
	}
	var boundary struct {
		Position          int64  `json:"position"`
		BlockHash         string `json:"block_hash"`
		CheckpointVersion int64  `json:"checkpoint_version"`
		CheckpointStream  string `json:"checkpoint_stream"`
	}
	if err := json.Unmarshal(jobs[0].FrozenUpperBoundary, &boundary); err != nil {
		t.Fatal(err)
	}
	if boundary.Position != wantPosition || boundary.BlockHash != wantHash ||
		boundary.CheckpointVersion != 1 || boundary.CheckpointStream != chainevm.Stream {
		t.Fatalf("frozen lifecycle boundary = %#v", boundary)
	}
	var active bool
	if err := db.Raw(`
		SELECT status = 'active' AND wallet_id = id AND address IS NOT NULL
		FROM deposit_wallets WHERE id = ?
	`, depositWalletID).Scan(&active).Error; err != nil {
		t.Fatal(err)
	}
	if !active {
		t.Fatal("wallet activation and history enqueue did not commit atomically")
	}
}

func assertLifecycleHistoryCompleted(t *testing.T, db *gorm.DB, depositWalletID uuid.UUID) {
	t.Helper()
	var wallet models.DepositWallet
	if err := db.First(&wallet, "id = ?", depositWalletID).Error; err != nil {
		t.Fatal(err)
	}
	if wallet.Status != models.DepositWalletStatusActive ||
		wallet.HistorySyncStatus != models.DepositHistorySyncStatusCompleted ||
		wallet.HistorySyncCompletedAt == nil {
		t.Fatalf("lifecycle history completion = %#v", wallet)
	}
	var job models.HistoryBackfillJob
	if err := db.First(&job, "deposit_wallet_id = ?", depositWalletID).Error; err != nil {
		t.Fatal(err)
	}
	if job.Status != models.HistoryBackfillJobStatusCompleted || job.CompletedAt == nil || job.DeliveryCount != 1 {
		t.Fatalf("completed lifecycle history job = %#v", job)
	}
}

func assertLifecyclePostingCount(t *testing.T, db *gorm.DB, want int64) {
	t.Helper()
	var count int64
	if err := db.Model(&models.LedgerPosting{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("lifecycle posting count = %d, want %d", count, want)
	}
}

func assertLifecyclePostingAndBalance(
	t *testing.T,
	db *gorm.DB,
	network canonicaltest.Network,
	transactionID uuid.UUID,
) {
	t.Helper()
	var postings []models.LedgerPosting
	if err := db.Order("created_at, id").Find(&postings).Error; err != nil {
		t.Fatal(err)
	}
	if len(postings) != 1 ||
		postings[0].BlockchainID != network.BlockchainID || postings[0].ChainAssetID != network.AssetID ||
		postings[0].Direction != models.LedgerPostingDirectionCredit ||
		postings[0].Amount.String() != "2" ||
		postings[0].ChainEffectID == nil {
		t.Fatalf("exactly-once lifecycle posting = %#v", postings)
	}
	var sourceMatches int64
	if err := db.Raw(`
		SELECT count(*)
		FROM chain_effects effect
		JOIN chain_events event ON event.id = effect.event_id
		WHERE effect.id = (SELECT chain_effect_id FROM ledger_postings WHERE id = ?)
		  AND event.chain_transaction_id = ?
	`, postings[0].ID, transactionID).Scan(&sourceMatches).Error; err != nil {
		t.Fatal(err)
	}
	if sourceMatches != 1 {
		t.Fatalf("posting source transaction matches = %d, want 1 for %s", sourceMatches, transactionID)
	}
	var balance string
	if err := db.Raw(`
		SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)::text
		FROM ledger_postings
		WHERE blockchain_id = ? AND chain_asset_id = ?
	`, network.BlockchainID, network.AssetID).Scan(&balance).Error; err != nil {
		t.Fatal(err)
	}
	if balance != "2" {
		t.Fatalf("confirmed lifecycle balance = %s, want 2", balance)
	}
	var confirmedEvents int64
	if err := db.Model(&models.OutboxEvent{}).
		Where("aggregate_id = ? AND event_type = 'transaction.confirmed'", transactionID.String()).
		Count(&confirmedEvents).Error; err != nil {
		t.Fatal(err)
	}
	if confirmedEvents != 1 {
		t.Fatalf("transaction.confirmed outbox count = %d, want 1", confirmedEvents)
	}
}

func assertLifecyclePublicReadModel(
	t *testing.T,
	db *gorm.DB,
	network canonicaltest.Network,
	walletID uuid.UUID,
	transactionID uuid.UUID,
	txHash string,
) {
	t.Helper()
	store := repositoriestest.NewExternalStore(t, db, network.BlockchainID)
	router := routes.NewRouter()
	publicapi.NewHandler(store, config.WebhookConfig{SigningKey: webhookAPISigningKey}).Register(router)

	walletResponse := httptest.NewRecorder()
	walletRequest := lifecyclePublicAPIRequest(
		t,
		http.MethodGet,
		"/api/v1/wallets/"+walletID.String(),
	)
	router.ServeHTTP(walletResponse, walletRequest)
	if walletResponse.Code != http.StatusOK {
		t.Fatalf("lifecycle wallet API status=%d body=%s", walletResponse.Code, walletResponse.Body.String())
	}
	walletDocument := lifecycleJSONDocument(t, walletResponse)
	if walletDocument["id"] != walletID.String() || walletDocument["address"] == nil {
		t.Fatalf("lifecycle wallet API document = %#v", walletDocument)
	}
	var history string
	if err := db.Raw(`SELECT history_sync_status FROM deposit_wallets WHERE id = ?`, walletID).Row().
		Scan(&history); err != nil || history != "completed" {
		t.Fatalf("lifecycle wallet history = %q (%v), want completed", history, err)
	}

	balanceResponse := httptest.NewRecorder()
	balanceRequest := lifecyclePublicAPIRequest(
		t,
		http.MethodGet,
		"/api/v1/balances?network="+network.BlockchainID.String(),
	)
	router.ServeHTTP(balanceResponse, balanceRequest)
	if balanceResponse.Code != http.StatusOK {
		t.Fatalf("lifecycle balance API status=%d body=%s", balanceResponse.Code, balanceResponse.Body.String())
	}
	balanceDocument := lifecycleJSONDocument(t, balanceResponse)
	balances, ok := balanceDocument["data"].([]any)
	if !ok || len(balances) != 1 {
		t.Fatalf("lifecycle balance API document = %#v", balanceDocument)
	}
	balance, ok := balances[0].(map[string]any)
	if !ok || balance["network_id"] != network.BlockchainID.String() ||
		balance["asset_id"] != network.AssetID.String() || balance["confirmed"] != "2" ||
		balance["held"] != "0" || balance["available"] != "2" {
		t.Fatalf("lifecycle exact balance API record = %#v", balances[0])
	}

	values := url.Values{
		"wallet_id": {walletID.String()},
		"network":   {network.BlockchainID.String()},
		"asset":     {network.AssetID.String()},
		"status":    {string(models.ChainTransactionStateConfirmed)},
		"type":      {"payment"},
		"tx_hash":   {txHash},
		"limit":     {"10"},
	}
	transactionResponse := httptest.NewRecorder()
	transactionRequest := lifecyclePublicAPIRequest(
		t,
		http.MethodGet,
		"/api/v1/transactions?"+values.Encode(),
	)
	router.ServeHTTP(transactionResponse, transactionRequest)
	if transactionResponse.Code != http.StatusOK {
		t.Fatalf("lifecycle transaction API status=%d body=%s", transactionResponse.Code, transactionResponse.Body.String())
	}
	document := lifecycleJSONDocument(t, transactionResponse)
	data, ok := document["data"].([]any)
	if !ok || len(data) != 1 {
		t.Fatalf("lifecycle transaction API page = %#v", document)
	}
	record, ok := data[0].(map[string]any)
	if !ok || record["id"] != transactionID.String() || record["network_id"] != network.BlockchainID.String() ||
		record["tx_hash"] != txHash || record["status"] != "confirmed" {
		t.Fatalf("lifecycle transaction API record = %#v", data[0])
	}
	types, ok := record["types"].([]any)
	if !ok || len(types) != 1 || types[0] != "payment" {
		t.Fatalf("lifecycle transaction API types = %#v", record["types"])
	}
	credits, _ := record["credits"].([]any)
	if len(credits) != 1 || credits[0].(map[string]any)["wallet_id"] != walletID.String() ||
		credits[0].(map[string]any)["asset_id"] != network.AssetID.String() || credits[0].(map[string]any)["amount"] != "2" {
		t.Fatalf("lifecycle transaction API credits = %#v", record["credits"])
	}
	confirmations, ok := record["confirmations"].(map[string]any)
	if !ok || len(confirmations) != 2 || lifecycleJSONNumber(confirmations["current"]) != "14" ||
		lifecycleJSONNumber(confirmations["required"]) != "14" {
		t.Fatalf("lifecycle transaction API confirmations = %#v", confirmations)
	}
}

func lifecyclePublicAPIRequest(t *testing.T, method, target string) *http.Request {
	t.Helper()
	digest := sha256.Sum256([]byte("evm-lifecycle-api-secret"))
	config := fmt.Sprintf(
		`[{"id":"evm-lifecycle-key","sha256":%q,"scopes":["ledger:read"]}]`,
		hex.EncodeToString(digest[:]),
	)
	verifier, err := apiauth.NewVerifier(config)
	if err != nil {
		t.Fatalf("construct lifecycle API verifier: %v", err)
	}
	principal, ok := verifier.Authenticate("evm-lifecycle-api-secret")
	if !ok {
		t.Fatal("authenticate lifecycle API principal")
	}
	request := httptest.NewRequest(method, target, nil)
	ctx := apiauth.WithPrincipal(request.Context(), principal)
	ctx = reqctx.WithRequestID(ctx, "evm-lifecycle-e2e")
	return request.WithContext(ctx)
}

func lifecycleJSONDocument(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(response.Body)
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("decode lifecycle API response: %v; body=%s", err, response.Body.String())
	}
	return document
}

func lifecycleJSONNumber(value any) string {
	number, _ := value.(json.Number)
	return number.String()
}

func lifecycleHash(value int64) string {
	return fmt.Sprintf("0x%064x", value)
}
