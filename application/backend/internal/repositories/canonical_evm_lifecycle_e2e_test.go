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
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/config"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/historybackfill"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/models"
	"fiatless/internal/reqctx"
	"fiatless/internal/routes"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
	"fiatless/pkg/services/etherscan"

	"github.com/ethereum/go-ethereum/common"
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

// lifecycleEVMIndexer is the historical provider. It contributes exactly one
// fact — WHICH transaction to read — and lies about every other field, because
// nothing else it says is allowed to reach the ledger.
type lifecycleEVMIndexer struct {
	address       string
	from          string
	txHash        string
	blockHash     string
	blockTime     time.Time
	boundary      int64
	listCalls     int
	proxyCalls    int
	boundaryCalls int
	requests      []string
}

func (i *lifecycleEVMIndexer) ListNormalTransactions(
	_ context.Context,
	chainID int64,
	address string,
	startBlock, endBlock int64,
	page, offset int,
) ([]etherscan.Transaction, error) {
	i.listCalls++
	i.requests = append(i.requests, fmt.Sprintf("txlist:%d:%d:%d:%d", startBlock, endBlock, page, offset))
	if chainID != lifecycleEVMChainID || address != i.address || startBlock != 0 ||
		endBlock != i.boundary || page != 1 || offset != 10 {
		return nil, errors.New("history query escaped its immutable lifecycle boundary")
	}
	// Adversarial on purpose: the amount is inflated, the recipient is a third
	// party, and the transaction is reported as failed in a block it is not in.
	// Only the hash is true. If any of this reached the ledger, the assertions
	// below on the credited amount, the credited project and the confirmed
	// state would move with it.
	return []etherscan.Transaction{{
		BlockNumber: strconv.FormatInt(i.boundary-7, 10),
		TimeStamp:   strconv.FormatInt(i.blockTime.Add(-time.Hour).Unix(), 10),
		Hash:        i.txHash, From: i.address, To: i.from,
		Value: "5000000000000000000", GasPrice: "9000000000",
		IsError: "1", TxReceiptStatus: "0", Input: "0xdeadbeef",
	}}, nil
}

func (i *lifecycleEVMIndexer) ListInternalTransactions(
	context.Context, int64, string, int64, int64, int, int,
) ([]etherscan.Transaction, error) {
	return nil, errors.New("unexpected lifecycle internal-transaction query")
}

func (i *lifecycleEVMIndexer) ListERC20TransferLogs(
	context.Context, int64, string, string, bool, int64, int64, int, int,
) ([]etherscan.TransferLog, error) {
	return nil, errors.New("unexpected lifecycle token-log query")
}

// The proxy endpoints are the provider confirming its own account rows through
// its own API. They are counted and refused: an assertion that they were never
// called is what proves the amounts came from the node.
func (i *lifecycleEVMIndexer) GetTransactionByHash(
	context.Context, int64, string,
) (etherscan.ProxyTransaction, error) {
	i.proxyCalls++
	return etherscan.ProxyTransaction{}, errors.New("indexer proxy is not canonical evidence")
}

func (i *lifecycleEVMIndexer) GetTransactionReceipt(
	context.Context, int64, string,
) (etherscan.TransactionReceipt, error) {
	i.proxyCalls++
	return etherscan.TransactionReceipt{}, errors.New("indexer proxy is not canonical evidence")
}

func (i *lifecycleEVMIndexer) GetBlockByNumber(
	_ context.Context,
	chainID, blockNumber int64,
) (etherscan.BlockIdentity, error) {
	i.boundaryCalls++
	if chainID != lifecycleEVMChainID || blockNumber != i.boundary {
		return etherscan.BlockIdentity{}, errors.New("unexpected lifecycle boundary proof")
	}
	return etherscan.BlockIdentity{
		Number: "0x" + strconv.FormatInt(i.boundary, 16),
		Hash:   i.blockHash,
	}, nil
}

// lifecycleEVMNode is the canonical node boundary: the JSON-RPC methods
// themselves, mocked, under the production *chainevm.RPCSource the live scanner
// uses. The block-walking methods are absent by refusal — history reads one
// transaction at a time, and a node call this path does not make is a node call
// this fixture must not answer.
type lifecycleEVMNode struct {
	header       *types.Header
	transaction  *types.Transaction
	receipt      *types.Receipt
	byHashCalls  int
	receiptCalls int
	headerCalls  int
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

// newLifecycleEVMNode signs one real 2 ETH transfer to the controlled wallet and
// builds the canonical block header that includes it. The header's own hash is
// the block identity — that is what makes "the node proves it" mean something,
// and it is why the fixture adopts this hash as the network anchor instead of a
// placeholder no node could ever produce.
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
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "evm-lifecycle")
	const frozenH int64 = 100

	controlledAddress := "0x" + strings.Repeat("a1", 20)
	node := newLifecycleEVMNode(t, controlledAddress, frozenH, time.Now().UTC().Add(-time.Minute))
	// The anchor at H is the node's own block. Its hash is the header hash, so
	// the frozen boundary the history job carries is a hash the node can prove
	// rather than one the fixture invented.
	if err := db.Exec(
		`UPDATE chain_blocks SET block_hash = ?, parent_hash = ?, block_time = ? WHERE id = ?`,
		node.header.Hash().Hex(), node.header.ParentHash.Hex(),
		time.Unix(int64(node.header.Time), 0).UTC(), network.blockID,
	).Error; err != nil {
		t.Fatalf("adopt the node header as the lifecycle anchor: %v", err)
	}

	var anchor models.ChainBlock
	if err := db.First(&anchor, "id = ?", network.blockID).Error; err != nil {
		t.Fatalf("load lifecycle anchor: %v", err)
	}
	if anchor.BlockHash == nil || anchor.ParentHash == nil || anchor.BlockTime == nil ||
		anchor.Position != frozenH {
		t.Fatalf("invalid lifecycle anchor: %#v", anchor)
	}

	controlled := controlledAddress
	external := "0x" + strings.Repeat("b2", 20)
	wallet := network.seedWallet(t, defaultExternalProjectID, controlled, false)
	seedQueuedLifecycleDeposit(t, db, network, wallet.walletID, controlled)

	writer, err := canonical.NewWriter(
		db,
		canonical.WithAddressMode(network.blockchainID, canonical.AddressCaseInsensitive),
	)
	if err != nil {
		t.Fatalf("construct lifecycle canonical writer: %v", err)
	}
	decoder, err := chainevm.NewDecoder(chainevm.Asset{
		ChainAssetID: network.assetID,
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
	scanner, err := scan.NewScanner[chainevm.Observation](db, source, decoder, writer, scan.Config{
		Stream:            chainevm.Stream,
		BlockchainID:      network.blockchainID,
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

	enqueuer, err := historybackfill.NewActivationEnqueuer(
		historybackfill.EVMActivationPlan(network.blockchainID, time.Minute, 4),
	)
	if err != nil {
		t.Fatalf("construct lifecycle activation enqueuer: %v", err)
	}
	allocationStore, err := walletallocation.NewSQLStore(db, enqueuer)
	if err != nil {
		t.Fatalf("construct lifecycle allocation store: %v", err)
	}
	allocationJob, err := allocationStore.Claim(
		ctx, "evm-lifecycle-allocator", []uuid.UUID{network.blockchainID}, time.Minute,
	)
	if err != nil {
		t.Fatalf("claim lifecycle allocation: %v", err)
	}
	if err := allocationStore.Complete(ctx, *allocationJob, walletallocation.Allocation{
		WalletID:          wallet.walletID,
		Address:           controlled,
		ActualAddressType: "evm_hex",
	}); err != nil {
		t.Fatalf("activate lifecycle wallet and freeze H: %v", err)
	}
	assertLifecycleHistoryBoundary(t, db, wallet.walletID, frozenH, *anchor.BlockHash)

	historyIndexer := &lifecycleEVMIndexer{
		address:   controlled,
		from:      external,
		txHash:    node.transaction.Hash().Hex(),
		blockHash: *anchor.BlockHash,
		blockTime: anchor.BlockTime.UTC(),
		boundary:  frozenH,
	}
	terminalVerifier, err := historyevm.NewProviderBoundaryBlockVerifier(historyIndexer)
	if err != nil {
		t.Fatalf("construct lifecycle history verifier: %v", err)
	}
	assetLoader, err := historyevm.NewSQLAssetLoader(db)
	if err != nil {
		t.Fatalf("construct lifecycle history asset loader: %v", err)
	}
	// The canonical source is the production RPCSource — the same type, over the
	// same JSON-RPC methods, that the live scanner reads. Only the node
	// transport is mocked.
	canonicalNode, err := chainevm.NewRPCSource(node, chainevm.RPCSourceConfig{
		ChainID: big.NewInt(lifecycleEVMChainID),
	})
	if err != nil {
		t.Fatalf("construct lifecycle canonical node source: %v", err)
	}
	adapters, err := historyevm.NewAdapters(
		network.blockchainID,
		lifecycleEVMChainID,
		historyIndexer,
		canonicalNode,
		assetLoader,
		historyevm.Config{PageSize: 10, TerminalVerifier: terminalVerifier},
	)
	if err != nil {
		t.Fatalf("construct lifecycle history adapters: %v", err)
	}
	registry, err := historybackfill.NewRegistry(adapters...)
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
	handled, err := historyWorker.RunOnce(ctx)
	if err != nil || !handled {
		t.Fatalf("ingest lifecycle history through H: handled=%v err=%v", handled, err)
	}
	if historyIndexer.listCalls != 1 || historyIndexer.proxyCalls != 0 ||
		historyIndexer.boundaryCalls != 1 {
		t.Fatalf("history provider calls list/proxy/boundary = %d/%d/%d; requests=%v",
			historyIndexer.listCalls, historyIndexer.proxyCalls, historyIndexer.boundaryCalls,
			historyIndexer.requests)
	}
	// Every written value came from the node, by hash, held to the frozen
	// boundary by the node's own header.
	if node.byHashCalls != 1 || node.receiptCalls != 1 || node.headerCalls != 1 {
		t.Fatalf("canonical node calls byhash/receipt/header = %d/%d/%d",
			node.byHashCalls, node.receiptCalls, node.headerCalls)
	}
	if handled, err := historyWorker.RunOnce(ctx); err != nil || handled {
		t.Fatalf("completed history replay = handled=%v err=%v", handled, err)
	}
	assertLifecycleHistoryCompleted(t, db, wallet.walletID)

	var transaction models.ChainTransaction
	if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?",
		network.blockchainID, historyIndexer.txHash).Error; err != nil {
		t.Fatalf("load history-created lifecycle transaction: %v", err)
	}
	if transaction.InclusionPosition == nil || *transaction.InclusionPosition != frozenH ||
		transaction.InclusionBlockHash == nil || *transaction.InclusionBlockHash != *anchor.BlockHash ||
		transaction.InclusionBlockID != nil {
		t.Fatalf("history transaction authoritative boundary = %#v", transaction)
	}

	processor, err := confirmationworker.NewProcessor(db, "evm-lifecycle-confirmations")
	if err != nil {
		t.Fatalf("construct lifecycle confirmation processor: %v", err)
	}
	if err := processor.ProcessNext(ctx, network.blockchainID, chainevm.Stream); err != nil {
		t.Fatalf("calculate lifecycle confirmation gap at H: %v", err)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirming ||
		transaction.CurrentConfirmationCount == nil || *transaction.CurrentConfirmationCount != 1 ||
		transaction.RemainingConfirmationCount == nil || *transaction.RemainingConfirmationCount != 13 {
		t.Fatalf("confirmation gap at frozen H = %#v", transaction)
	}
	assertLifecyclePostingCount(t, db, 0)

	for position := frozenH + 1; position <= frozenH+13; position++ {
		hash := lifecycleHash(position)
		parentHash := *anchor.BlockHash
		if position > frozenH+1 {
			parentHash = lifecycleHash(position - 1)
		}
		source.blocks[uint64(position)] = scan.BlockEnvelope[chainevm.Observation]{
			Position: uint64(position), Hash: hash, ParentHash: parentHash,
			BlockTime: anchor.BlockTime.Add(time.Duration(position-frozenH) * time.Second).UTC(),
		}
	}
	terminalPosition := uint64(frozenH + 13)
	terminalHash := lifecycleHash(frozenH + 13)
	terminalHead := scan.Head{Position: terminalPosition, Hash: terminalHash}
	source.heads = scan.Heads{
		Observed:   terminalHead,
		Safe:       &terminalHead,
		Finalized:  &terminalHead,
		ObservedAt: time.Now().UTC(),
	}
	for position := frozenH + 1; position <= frozenH+13; position++ {
		result, runErr := scanner.RunOnce(ctx)
		if runErr != nil {
			t.Fatalf("scan lifecycle live position %d: %v", position, runErr)
		}
		if result.Outcome != scan.OutcomeBlock || result.Position == nil ||
			*result.Position != position || result.NextPosition != position+1 {
			t.Fatalf("live result at %d = %#v", position, result)
		}
	}
	if len(source.blockCalls) != 13 || source.blockCalls[0] != uint64(frozenH+1) {
		t.Fatalf("live scanner calls = %v, want first H+1=%d", source.blockCalls, frozenH+1)
	}
	for index, position := range source.blockCalls {
		if position != uint64(frozenH+1+int64(index)) {
			t.Fatalf("live scanner call %d = %d, want contiguous %d", index, position, frozenH+1+int64(index))
		}
	}

	if err := processor.ProcessNext(ctx, network.blockchainID, chainevm.Stream); err != nil {
		t.Fatalf("confirm lifecycle transaction after contiguous live scan: %v", err)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed ||
		transaction.CurrentConfirmationCount == nil || *transaction.CurrentConfirmationCount != 14 ||
		transaction.RemainingConfirmationCount == nil || *transaction.RemainingConfirmationCount != 0 ||
		transaction.ProgressPercent == nil || *transaction.ProgressPercent != 100 ||
		transaction.ProcessedPosition == nil || *transaction.ProcessedPosition != frozenH+13 {
		t.Fatalf("confirmed lifecycle transaction = %#v", transaction)
	}
	if err := processor.ProcessNext(ctx, network.blockchainID, chainevm.Stream); !errors.Is(err, confirmationworker.ErrNoTransaction) {
		t.Fatalf("idle lifecycle confirmation worker = %v", err)
	}
	assertLifecyclePostingAndBalance(t, db, network, transaction.ID)
	assertLifecyclePublicReadModel(t, db, network, wallet.walletID, transaction.ID, historyIndexer.txHash)
}

func seedQueuedLifecycleDeposit(
	t *testing.T,
	db *gorm.DB,
	network canonicalWriterNetwork,
	walletID uuid.UUID,
	address string,
) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID:                   walletID,
		ProjectID:            defaultExternalProjectID,
		BlockchainID:         network.blockchainID,
		ExternalID:           "evm-lifecycle-" + walletID.String(),
		RequestedAddressType: "evm_hex",
		Status:               models.DepositWalletStatusQueued,
		HistorySyncStatus:    models.DepositHistorySyncStatusPending,
		MaxAttempts:          4,
		NextAttemptAt:        &now,
		RequestedBy:          "evm-lifecycle-test",
		CreatedAt:            now,
		UpdatedAt:            now,
	}).Error; err != nil {
		t.Fatalf("seed queued lifecycle deposit for %s: %v", address, err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID:   walletID,
		BlockchainID:      network.blockchainID,
		ChainAssetID:      network.assetID,
		AllowlistRevision: 1,
		CreatedAt:         now,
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
	if len(jobs) != 1 || jobs[0].Stream != historyevm.StreamTxList ||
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
	if err := db.Model(&models.ProjectAssetPosting{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("lifecycle posting count = %d, want %d", count, want)
	}
}

func assertLifecyclePostingAndBalance(
	t *testing.T,
	db *gorm.DB,
	network canonicalWriterNetwork,
	transactionID uuid.UUID,
) {
	t.Helper()
	var postings []models.ProjectAssetPosting
	if err := db.Order("created_at, id").Find(&postings).Error; err != nil {
		t.Fatal(err)
	}
	if len(postings) != 1 || postings[0].ProjectID != defaultExternalProjectID ||
		postings[0].BlockchainID != network.blockchainID || postings[0].ChainAssetID != network.assetID ||
		postings[0].Direction != models.ProjectAssetPostingDirectionCredit ||
		postings[0].Amount.String() != "2" || postings[0].RawAmount != "2" ||
		postings[0].ChainEffectID == nil {
		t.Fatalf("exactly-once lifecycle posting = %#v", postings)
	}
	var sourceMatches int64
	if err := db.Raw(`
		SELECT count(*)
		FROM chain_effects effect
		JOIN chain_events event ON event.id = effect.event_id
		WHERE effect.id = (SELECT chain_effect_id FROM project_asset_postings WHERE id = ?)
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
		FROM project_asset_postings
		WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id = ?
	`, defaultExternalProjectID, network.blockchainID, network.assetID).Scan(&balance).Error; err != nil {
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
	network canonicalWriterNetwork,
	walletID uuid.UUID,
	transactionID uuid.UUID,
	txHash string,
) {
	t.Helper()
	store := newExternalStore(t, db, network.blockchainID)
	router := routes.NewRouter()
	publicapi.NewHandler(store, config.APICursorConfig{
		KeyID:   "test-v1",
		HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
		TTL:     15 * time.Minute,
	}, config.WebhookConfig{}).Register(router)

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
	history, ok := walletDocument["history_sync"].(map[string]any)
	if walletDocument["id"] != walletID.String() || walletDocument["status"] != "active" ||
		!ok || history["status"] != "completed" || history["completed_at"] == nil {
		t.Fatalf("lifecycle wallet API document = %#v", walletDocument)
	}

	// Balances are project scoped and selected by network. The wallet's own
	// receipts are the transaction list asserted below, which is the v1 answer
	// to "what did THIS address receive".
	balanceResponse := httptest.NewRecorder()
	balanceRequest := lifecyclePublicAPIRequest(
		t,
		http.MethodGet,
		"/api/v1/balances?network_id="+network.blockchainID.String(),
	)
	router.ServeHTTP(balanceResponse, balanceRequest)
	if balanceResponse.Code != http.StatusOK {
		t.Fatalf("lifecycle balance API status=%d body=%s", balanceResponse.Code, balanceResponse.Body.String())
	}
	balanceDocument := lifecycleJSONDocument(t, balanceResponse)
	balances, ok := balanceDocument["balances"].([]any)
	if balanceDocument["network_id"] != network.blockchainID.String() || !ok || len(balances) != 1 {
		t.Fatalf("lifecycle balance API document = %#v", balanceDocument)
	}
	balance, ok := balances[0].(map[string]any)
	if !ok || balance["network_id"] != network.blockchainID.String() ||
		balance["asset_id"] != network.assetID.String() || balance["confirmed"] != "2" ||
		balance["held"] != "0" || balance["available"] != "2" {
		t.Fatalf("lifecycle exact balance API record = %#v", balances[0])
	}

	values := url.Values{
		"wallet_id":  {walletID.String()},
		"network_id": {network.blockchainID.String()},
		"asset_id":   {network.assetID.String()},
		"status":     {string(models.ChainTransactionStateConfirmed)},
		"source":     {"deposit"},
		"tx_hash":    {txHash},
		"limit":      {"10"},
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
	if !ok || record["id"] != transactionID.String() || record["network_id"] != network.blockchainID.String() ||
		record["tx_hash"] != txHash || record["status"] != "confirmed" {
		t.Fatalf("lifecycle transaction API record = %#v", data[0])
	}
	sources, ok := record["sources"].([]any)
	if !ok || len(sources) != 1 || sources[0] != "deposit" {
		t.Fatalf("lifecycle transaction API sources = %#v", record["sources"])
	}
	confirmations, ok := record["confirmations"].(map[string]any)
	if !ok || lifecycleJSONNumber(confirmations["current"]) != "14" ||
		lifecycleJSONNumber(confirmations["required"]) != "14" ||
		lifecycleJSONNumber(confirmations["remaining"]) != "0" ||
		lifecycleJSONNumber(confirmations["progress_percent"]) != "100" ||
		lifecycleJSONNumber(confirmations["processed_position"]) != "113" {
		t.Fatalf("lifecycle transaction API confirmations = %#v", confirmations)
	}
}

func lifecyclePublicAPIRequest(t *testing.T, method, target string) *http.Request {
	t.Helper()
	digest := sha256.Sum256([]byte("evm-lifecycle-api-secret"))
	config := fmt.Sprintf(
		`[{"id":"evm-lifecycle-key","project_id":%q,"sha256":%q,"scopes":["ledger:read"]}]`,
		defaultExternalProjectID,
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
