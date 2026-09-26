package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/historybackfill"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
	"fiatless/pkg/services/etherscan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type stateKey struct {
	account common.Address
	block   common.Hash
}

type tokenKey struct {
	account, contract common.Address
	block             common.Hash
}

// Answers by account and block hash, as a node honouring EIP-1898 requireCanonical does.
type fakeNodeState struct {
	node *fakeNode

	mu      sync.Mutex
	nonce   map[stateKey]uint64
	code    map[stateKey][]byte
	native  map[stateKey]*big.Int
	tokens  map[tokenKey]*big.Int
	reorged map[uint64]bool
	pruned  map[common.Hash]bool
	failing error
	reads   map[common.Hash]int
}

func newFakeNodeState(node *fakeNode) *fakeNodeState {
	return &fakeNodeState{
		node: node, nonce: map[stateKey]uint64{}, code: map[stateKey][]byte{},
		native: map[stateKey]*big.Int{}, tokens: map[tokenKey]*big.Int{},
		reorged: map[uint64]bool{}, pruned: map[common.Hash]bool{}, reads: map[common.Hash]int{},
	}
}

func (s *fakeNodeState) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	header, err := s.node.HeaderByNumber(ctx, number)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil || header == nil || !s.reorged[number.Uint64()] {
		return header, err
	}
	replaced := types.CopyHeader(header)
	replaced.Extra = []byte("replaced by a reorganisation")
	return replaced, nil
}

// The requireCanonical refusal: a replaced block's state is no longer served.
func (s *fakeNodeState) read(block common.Hash) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads[block]++
	if s.failing != nil {
		return s.failing
	}
	if s.pruned[block] {
		return errors.New("missing trie node")
	}
	for position := range s.reorged {
		if header := s.node.headers[strconv.FormatUint(position, 10)]; header != nil && header.Hash() == block {
			return errors.New("block is not canonical")
		}
	}
	return nil
}

func (s *fakeNodeState) CallContext(_ context.Context, result any, method string, args ...any) error {
	nonce, ok := result.(*hexutil.Uint64)
	if !ok || method != "eth_getTransactionCount" || len(args) != 2 {
		return fmt.Errorf("unexpected state call %s", method)
	}
	account, _ := args[0].(common.Address)
	selector, _ := args[1].(gethrpc.BlockNumberOrHash)
	if selector.BlockHash == nil || !selector.RequireCanonical {
		return errors.New("the nonce was not read at a canonical block hash")
	}
	if err := s.read(*selector.BlockHash); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	*nonce = hexutil.Uint64(s.nonce[stateKey{account, *selector.BlockHash}])
	return nil
}

func (s *fakeNodeState) BalanceAtCanonicalHash(_ context.Context, account common.Address, block common.Hash) (*big.Int, error) {
	if err := s.read(block); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if balance := s.native[stateKey{account, block}]; balance != nil {
		return new(big.Int).Set(balance), nil
	}
	return new(big.Int), nil
}

func (s *fakeNodeState) ERC20BalanceAtCanonicalHash(
	_ context.Context, account, contract common.Address, block common.Hash,
) (*big.Int, error) {
	if err := s.read(block); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if balance := s.tokens[tokenKey{account, contract, block}]; balance != nil {
		return new(big.Int).Set(balance), nil
	}
	return new(big.Int), nil
}

func (s *fakeNodeState) CodeAtCanonicalHash(_ context.Context, account common.Address, block common.Hash) ([]byte, error) {
	if err := s.read(block); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte{}, s.code[stateKey{account, block}]...), nil
}

func (s *fakeNodeState) readsAt(block common.Hash) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads[block]
}

// Answers eth_getTransactionByHash for the transactions it serves in blocks, which relinking re-reads.
type byHashNode struct {
	*fakeNode
	lookups *atomic.Int64
}

func (n byHashNode) TransactionByHash(ctx context.Context, hash common.Hash) (*types.Transaction, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	n.lookups.Add(1)
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, block := range n.blocks {
		if transaction := block.Transaction(hash); transaction != nil {
			return transaction, false, nil
		}
	}
	return nil, false, nil
}

type countingHistoryClient struct{ calls atomic.Int64 }

func (c *countingHistoryClient) ListNormalTransactions(context.Context, int64, string, int64, int64, int, int) ([]etherscan.Transaction, error) {
	c.calls.Add(1)
	return nil, nil
}

func (c *countingHistoryClient) ListERC20TransferLogs(context.Context, int64, string, string, bool, int64, int64, int, int) ([]etherscan.TransferLog, error) {
	c.calls.Add(1)
	return nil, nil
}

type nodeStateFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	node         *fakeNode
	lookups      *atomic.Int64
	state        *fakeNodeState
	verifier     historyevm.TerminalVerifier
	indexer      *countingHistoryClient
	bundle       *evmruntime.Bundle
	tasks        []tasks.Task
	allocated    uint32
}

func newNodeStateFixture(t *testing.T, config evmruntime.Config) *nodeStateFixture {
	t.Helper()
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	network := seedRuntimeNetwork(t, db, blockchainID, 1, models.ConfirmationPolicyModeCount)
	state := newFakeNodeState(network.node)
	verifier, err := historyevm.NewNodeStateVerifier(db, state)
	if err != nil {
		t.Fatalf("build the node_state verifier: %v", err)
	}
	indexer, lookups := &countingHistoryClient{}, &atomic.Int64{}
	network.network.Node = byHashNode{fakeNode: network.node, lookups: lookups}
	network.network.History = indexer
	network.network.TerminalVerifier = verifier
	bundle, err := evmruntime.NewBundle(ctx, db, []evmruntime.Network{network.network}, config)
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision on node_state: %v", err)
	}
	verified := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: network.assetID, BlockchainID: blockchainID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		AllowlistRevision: 1, VerifiedPosition: &verified,
		Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("admit the native asset for deposits: %v", err)
	}
	return &nodeStateFixture{
		db: db, blockchainID: blockchainID, assetID: network.assetID,
		node: network.node, lookups: lookups, state: state, verifier: verifier,
		indexer: indexer, bundle: bundle, tasks: bundle.Tasks(),
	}
}

type allocatedWallet struct {
	id       uuid.UUID
	address  common.Address
	floor    int64
	boundary historybackfill.FrozenBoundary
}

func (w allocatedWallet) boundaryHash() common.Hash { return common.HexToHash(w.boundary.BlockHash) }

// Through the allocation store and the bundle's own hook, so the floor is the one activation records.
// beforeActivation runs once the address is tracked and before the wallet is active.
func (f *nodeStateFixture) allocate(t *testing.T, beforeActivation func(common.Address)) allocatedWallet {
	t.Helper()
	ctx := context.Background()
	var existing string
	if err := f.db.Raw(`SELECT id::text FROM wallet_meta WHERE blockchain_id = ?`, f.blockchainID).
		Scan(&existing).Error; err != nil {
		t.Fatal(err)
	}
	metaID, _ := uuid.Parse(existing)
	if metaID == uuid.Nil {
		metaID = uuid.New()
		if err := f.db.Omit(clause.Associations).Create(&models.WalletMeta{
			ID: metaID, MainWallet: "0x" + strings.Repeat("9", 40), BlockchainID: f.blockchainID,
		}).Error; err != nil {
			t.Fatalf("seed wallet meta: %v", err)
		}
	}
	walletID := uuid.New()
	now := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
	if err := f.db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, BlockchainID: f.blockchainID, ExternalID: "node-state-" + walletID.String(),
		RequestedAddressType: "evm_hex", Status: models.DepositWalletStatusQueued,
		HistorySyncStatus: models.DepositHistorySyncStatusPending, MaxAttempts: 5,
		NextAttemptAt: &now, RequestedBy: "node-state-test", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("queue the deposit wallet: %v", err)
	}
	if err := f.db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: f.blockchainID, ChainAssetID: f.assetID,
		AllowlistRevision: 1, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("request the native asset: %v", err)
	}
	store, err := walletallocation.NewSQLStore(f.db, f.bundle.ActivationHook())
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.Claim(ctx, "node-state-test", []uuid.UUID{f.blockchainID}, time.Minute)
	if err != nil {
		t.Fatalf("claim the allocation: %v", err)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	// EIP-55, as production stores it; effects are stored lower-case.
	address := crypto.PubkeyToAddress(key.PublicKey)
	f.allocated++
	if err := f.db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address.Hex(), MetaID: metaID, Index: f.allocated,
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", f.allocated),
	}).Error; err != nil {
		t.Fatalf("derive the wallet: %v", err)
	}
	if beforeActivation != nil {
		beforeActivation(address)
	}
	if err := store.Complete(ctx, *job, walletallocation.Allocation{
		WalletID: walletID, Address: address.Hex(), ActualAddressType: "evm_hex",
	}); err != nil {
		t.Fatalf("activate the wallet: %v", err)
	}
	wallet := allocatedWallet{id: walletID, address: address}
	if err := f.db.Raw(`SELECT history_floor_position FROM deposit_wallets WHERE id = ?`, walletID).
		Scan(&wallet.floor).Error; err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := f.db.Raw(`SELECT frozen_upper_boundary::text FROM history_backfill_jobs WHERE deposit_wallet_id = ?`,
		walletID).Scan(&raw).Error; err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(raw), &wallet.boundary); err != nil {
		t.Fatalf("read the frozen boundary %q: %v", raw, err)
	}
	if wallet.floor != wallet.boundary.Position {
		t.Fatalf("activation froze %d with floor %d; the first walk is at its floor",
			wallet.boundary.Position, wallet.floor)
	}
	return wallet
}

func (f *nodeStateFixture) task(t *testing.T, name string) tasks.Task {
	t.Helper()
	for _, task := range f.tasks {
		if task.Name == name {
			return task
		}
	}
	t.Fatalf("no task %s", name)
	return tasks.Task{}
}

func (f *nodeStateFixture) scan(t *testing.T) {
	t.Helper()
	if err := f.task(t, "canonical-evm-live-"+f.blockchainID.String()).Do(context.Background()); err != nil {
		t.Fatalf("live scan: %v", err)
	}
}

// Scans to the node's head and returns the scanner's latest block, where the proof reads.
func (f *nodeStateFixture) advance(t *testing.T) common.Hash {
	t.Helper()
	for position := uint64(loadRuntimeCheckpoint(t, f.db, f.blockchainID).NextPosition); position <= f.node.blockNumber; position++ {
		f.node.mu.Lock()
		exposed := f.node.blocks[position] != nil
		f.node.mu.Unlock()
		if !exposed {
			f.node.exposeEmptyBlock(position)
		}
	}
	f.scan(t)
	checkpoint := loadRuntimeCheckpoint(t, f.db, f.blockchainID)
	if uint64(checkpoint.NextPosition) != f.node.blockNumber+1 || checkpoint.LastBlockHash == nil {
		t.Fatalf("the scanner stopped at %d, not the head %d", checkpoint.NextPosition-1, f.node.blockNumber)
	}
	return common.HexToHash(*checkpoint.LastBlockHash)
}

func (f *nodeStateFixture) resume(t *testing.T, wallet allocatedWallet) error {
	t.Helper()
	_, err := ops.ResumeWalletHistory(context.Background(), f.db, ops.ResumeHistoryRequest{
		DepositWalletID: wallet.id, Operator: "node-state-test", Reason: "try the proof again",
	})
	return err
}

// Runs the history task until every named wallet is terminal; retries wait out their delay.
func (f *nodeStateFixture) settle(t *testing.T, wallets ...allocatedWallet) {
	t.Helper()
	history := f.task(t, "canonical-evm-history-backfill")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_ = history.Do(context.Background())
		var open int64
		ids := make([]uuid.UUID, 0, len(wallets))
		for _, wallet := range wallets {
			ids = append(ids, wallet.id)
		}
		if err := f.db.Raw(`
			SELECT count(*) FROM deposit_wallets
			 WHERE id IN ? AND history_sync_status NOT IN ('completed', 'failed')
		`, ids).Scan(&open).Error; err != nil {
			t.Fatal(err)
		}
		if open == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("wallet history never settled")
}

func (f *nodeStateFixture) outcome(t *testing.T, wallet allocatedWallet) (string, string) {
	t.Helper()
	var row struct {
		Status string  `gorm:"column:history_sync_status"`
		Code   *string `gorm:"column:history_sync_failure_code"`
	}
	if err := f.db.Raw(`
		SELECT history_sync_status, history_sync_failure_code FROM deposit_wallets WHERE id = ?
	`, wallet.id).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Code == nil {
		return row.Status, ""
	}
	return row.Status, *row.Code
}

func (f *nodeStateFixture) headerHash(t *testing.T, position uint64) common.Hash {
	t.Helper()
	f.node.mu.Lock()
	defer f.node.mu.Unlock()
	header := f.node.headers[strconv.FormatUint(position, 10)]
	if header == nil {
		t.Fatalf("the node has no header %d", position)
	}
	return header.Hash()
}

// The node's native balance from position on, at every block it serves.
func (f *nodeStateFixture) fundFrom(t *testing.T, account common.Address, position uint64, amount *big.Int) {
	t.Helper()
	for block := position; block <= f.node.blockNumber; block++ {
		hash := f.headerHash(t, block)
		f.state.mu.Lock()
		f.state.native[stateKey{account, hash}] = amount
		f.state.mu.Unlock()
	}
}

func nativeTransfer(t *testing.T, to common.Address, amount *big.Int) (*types.Transaction, *types.Receipt) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(1)), &types.LegacyTx{
		Nonce: 0, To: &to, Value: amount, Gas: 21_000, GasPrice: big.NewInt(1_000_000_000),
	})
	if err != nil {
		t.Fatal(err)
	}
	return transaction, &types.Receipt{
		Type: types.LegacyTxType, Status: types.ReceiptStatusSuccessful,
		CumulativeGasUsed: 21_000, GasUsed: 21_000, EffectiveGasPrice: big.NewInt(1_000_000_000),
		TxHash: transaction.Hash(),
	}
}

func (f *nodeStateFixture) depositEffectWallet(t *testing.T, transaction common.Hash, to common.Address) *uuid.UUID {
	t.Helper()
	var owners []string
	if err := f.db.Raw(`
		SELECT COALESCE(effect.wallet_id::text, '')
		  FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN chain_transactions AS chain_tx ON chain_tx.id = event.chain_transaction_id
		 WHERE chain_tx.tx_hash = ? AND effect.address = ? AND effect.kind = 'balance_delta'
	`, strings.ToLower(transaction.Hex()), strings.ToLower(to.Hex())).Scan(&owners).Error; err != nil {
		t.Fatal(err)
	}
	if len(owners) != 1 {
		t.Fatalf("recorded deposit effects = %d, want the one credit", len(owners))
	}
	if owners[0] == "" {
		return nil
	}
	owner := uuid.MustParse(owners[0])
	return &owner
}

func TestAFreshWalletCompletesFromItsNodeWithNoIndexerCall(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	wallet := f.allocate(t, nil)
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "completed" {
		t.Fatalf("fresh wallet history = %s (%s), want completed", status, code)
	}
	if calls := f.indexer.calls.Load(); calls != 0 {
		t.Fatalf("the indexer was asked %d times for an address the node proves untouched", calls)
	}
	// Nothing was scanned after activation, so the scanner's latest block is the boundary.
	if f.state.readsAt(wallet.boundaryHash()) == 0 {
		t.Fatal("completed without reading the node at the scanner's latest block")
	}
}

// Read at the scanner's latest block, not at activation: the state there covers the boundary too.
func TestAnAddressWithAnythingAtTheScannersTipIsNotCertified(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	fresh, funded, sent, delegated := f.allocate(t, nil), f.allocate(t, nil), f.allocate(t, nil), f.allocate(t, nil)
	tip := f.advance(t)
	f.state.mu.Lock()
	f.state.native[stateKey{funded.address, tip}] = big.NewInt(1)
	f.state.nonce[stateKey{sent.address, tip}] = 1
	f.state.code[stateKey{delegated.address, tip}] = append(
		[]byte{0xef, 0x01, 0x00}, common.HexToAddress("0x1234").Bytes()...)
	f.state.mu.Unlock()
	f.settle(t, fresh, funded, sent, delegated)

	if status, code := f.outcome(t, fresh); status != "completed" {
		t.Fatalf("the untouched control = %s (%s); the refusals below would prove nothing", status, code)
	}
	for _, refused := range []struct {
		name   string
		wallet allocatedWallet
		code   string
	}{
		{"a balance the ledger does not hold", funded, "history_evm_node_state_balance_mismatch"},
		{"a nonce above zero", sent, "history_evm_node_state_nonce_nonzero"},
		{"contract code", delegated, "history_evm_node_state_code_present"},
	} {
		if status, code := f.outcome(t, refused.wallet); status != "failed" || code != refused.code {
			t.Errorf("%s: history = %s (%s), want failed with %s", refused.name, status, code, refused.code)
		}
	}

	for _, neverFresh := range []allocatedWallet{sent, delegated} {
		if err := f.resume(t, neverFresh); !errors.Is(err, ops.ErrHistoryNeverFresh) {
			t.Errorf("resume after %s = %v, want ops.ErrHistoryNeverFresh", neverFresh.address, err)
		}
		if status, _ := f.outcome(t, neverFresh); status != "failed" {
			t.Errorf("a refused resume left %s at %s", neverFresh.address, status)
		}
	}
	if err := f.resume(t, funded); err != nil {
		t.Fatalf("a balance is proved again on the next walk, so its resume must go ahead: %v", err)
	}
}

// A node keeps only recent state; the activation block's may be gone by the time history runs.
func TestAWalletWhoseBoundaryStateIsPrunedIsProvedAtTheScannersTip(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	wallet := f.allocate(t, nil)
	tip := f.advance(t)
	if tip == wallet.boundaryHash() {
		t.Fatal("the scanner did not move past the boundary, so this fixture proves nothing")
	}
	f.state.mu.Lock()
	f.state.pruned[wallet.boundaryHash()] = true
	f.state.mu.Unlock()
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "completed" {
		t.Fatalf("history = %s (%s); the node serves the scanner's latest block", status, code)
	}
	if atTip, atBoundary := f.state.readsAt(tip), f.state.readsAt(wallet.boundaryHash()); atTip == 0 || atBoundary != 0 {
		t.Fatalf("state reads: %d at the tip, %d at the pruned boundary; want the tip only", atTip, atBoundary)
	}
}

// Only what the wallet is credited with counts: a deposit the ledger holds for nobody is never swept.
func TestADepositTheWalletIsNotCreditedWithDoesNotCount(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	wallet := f.allocate(t, nil)
	amount := big.NewInt(3_000_000_000_000_000)
	transaction, receipt := nativeTransfer(t, wallet.address, amount)
	after := uint64(wallet.boundary.Position) + 1
	f.node.exposeTransferBlock(t, after, transaction, receipt)
	f.fundFrom(t, wallet.address, after, amount)
	f.scan(t)
	if owner := f.depositEffectWallet(t, transaction.Hash(), wallet.address); owner == nil || *owner != wallet.id {
		t.Fatalf("the scanner credited the deposit to %v, want the wallet %s", owner, wallet.id)
	}
	testutil.MustExec(t, f.db, `
		UPDATE chain_effects SET wallet_id = NULL
		 WHERE address = ? AND event_id IN (
			SELECT event.id FROM chain_events AS event
			  JOIN chain_transactions AS chain_tx ON chain_tx.id = event.chain_transaction_id
			 WHERE chain_tx.tx_hash = ?)
	`, strings.ToLower(wallet.address.Hex()), strings.ToLower(transaction.Hash().Hex()))

	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "failed" || code != "history_evm_node_state_balance_mismatch" {
		t.Fatalf("history = %s (%s), want failed with history_evm_node_state_balance_mismatch", status, code)
	}
}

// A rewind can leave the scanner below the boundary; the ledger then holds less than the node.
func TestTheProofWaitsForTheScannerToReachTheBoundary(t *testing.T) {
	ctx := context.Background()
	config := testRuntimeConfig()
	// The wait below must not spend the job's attempts.
	config.HistoryMaximumAttempts = 100
	f := newNodeStateFixture(t, config)
	tip := f.advance(t)
	wallet := f.allocate(t, nil)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET next_position = ?, last_block_hash = ? WHERE blockchain_id = ?
	`, wallet.boundary.Position, strings.ToLower(f.headerHash(t, uint64(wallet.boundary.Position)-1).Hex()), f.blockchainID)

	history := f.task(t, "canonical-evm-history-backfill")
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); {
		_ = history.Do(ctx)
		time.Sleep(20 * time.Millisecond)
	}
	var lastError string
	if err := f.db.Raw(`SELECT COALESCE(last_error, '') FROM history_backfill_jobs WHERE deposit_wallet_id = ?`,
		wallet.id).Scan(&lastError).Error; err != nil {
		t.Fatal(err)
	}
	if status, code := f.outcome(t, wallet); status != "running" ||
		!strings.Contains(lastError, "history_evm_node_state_unavailable") {
		t.Fatalf("history = %s (%s), last error %q; want it retrying while the scanner is below the boundary",
			status, code, lastError)
	}

	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET next_position = ?, last_block_hash = ? WHERE blockchain_id = ?
	`, f.node.blockNumber+1, strings.ToLower(tip.Hex()), f.blockchainID)
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "completed" {
		t.Fatalf("history = %s (%s) once the scanner is back at the tip, want completed", status, code)
	}
}

// Every walk proves the account untouched: a first walk that never read the nonce proved nothing.
func TestAResumedWalkStillRequiresAnUntouchedAccount(t *testing.T) {
	config := testRuntimeConfig()
	config.HistoryMaximumAttempts = 2
	f := newNodeStateFixture(t, config)
	wallet := f.allocate(t, nil)
	f.state.mu.Lock()
	f.state.failing = errors.New("missing trie node")
	f.state.mu.Unlock()
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "failed" || code != "history_evm_node_state_unservable" {
		t.Fatalf("the first walk = %s (%s); this fixture needs it unservable", status, code)
	}
	f.state.mu.Lock()
	f.state.failing = nil
	f.state.mu.Unlock()
	tip := f.advance(t)
	f.state.mu.Lock()
	f.state.nonce[stateKey{wallet.address, tip}] = 1
	f.state.mu.Unlock()
	if err := f.resume(t, wallet); err != nil {
		t.Fatalf("resume after an unservable walk: %v", err)
	}
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "failed" || code != "history_evm_node_state_nonce_nonzero" {
		t.Fatalf("resumed history = %s (%s), want failed with history_evm_node_state_nonce_nonzero", status, code)
	}
}

// The deposit is on chain at an address this deployment holds, so it credits whatever the proof decides.
func TestAPreActivationDepositIsCreditedEvenWhenTheProofFails(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	amount := big.NewInt(1_500_000_000_000_000)
	var transaction *types.Transaction
	wallet := f.allocate(t, func(address common.Address) {
		var receipt *types.Receipt
		transaction, receipt = nativeTransfer(t, address, amount)
		position := uint64(loadRuntimeCheckpoint(t, f.db, f.blockchainID).NextPosition)
		f.node.exposeTransferBlock(t, position, transaction, receipt)
		f.fundFrom(t, address, position, amount)
		f.scan(t)
		if owner := f.depositEffectWallet(t, transaction.Hash(), address); owner != nil {
			t.Fatalf("the scanner linked %v before activation; this fixture needs it unlinked", owner)
		}
	})
	f.state.mu.Lock()
	f.state.nonce[stateKey{wallet.address, wallet.boundaryHash()}] = 1
	f.state.mu.Unlock()
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "failed" || code != "history_evm_node_state_nonce_nonzero" {
		t.Fatalf("history = %s (%s), want failed with history_evm_node_state_nonce_nonzero", status, code)
	}
	if owner := f.depositEffectWallet(t, transaction.Hash(), wallet.address); owner == nil || *owner != wallet.id {
		t.Fatalf("the pre-activation deposit is credited to %v, want the wallet %s", owner, wallet.id)
	}
}

// Like a pre-activation internal transfer: the scanner recorded it, the history decoder cannot relink it.
func TestADepositTheRelinkPageCannotCreditFailsTheProof(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	amount := big.NewInt(700_000_000_000_000)
	wallet := f.allocate(t, func(address common.Address) {
		// Recorded because it pays the tracked main wallet; it never touches this address.
		carrier, receipt := nativeTransfer(t, common.HexToAddress("0x"+strings.Repeat("9", 40)), big.NewInt(1))
		position := uint64(loadRuntimeCheckpoint(t, f.db, f.blockchainID).NextPosition)
		f.node.exposeTransferBlock(t, position, carrier, receipt)
		f.fundFrom(t, address, position, amount)
		f.scan(t)
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			                           address, amount, raw_amount, kind)
			SELECT gen_random_uuid(), event.blockchain_id, event.id, 'trace:0', 99, ?, ?, ?, ?, 'balance_delta'
			  FROM chain_events AS event
			  JOIN chain_transactions AS chain_tx ON chain_tx.id = event.chain_transaction_id
			 WHERE chain_tx.tx_hash = ?
			 LIMIT 1
		`, f.assetID, strings.ToLower(address.Hex()), "0.0007", amount.String(), strings.ToLower(carrier.Hash().Hex()))
	})
	var unlinked int64
	if err := f.db.Raw(`SELECT count(*) FROM chain_effects WHERE address = ? AND wallet_id IS NULL`,
		strings.ToLower(wallet.address.Hex())).Scan(&unlinked).Error; err != nil || unlinked != 1 {
		t.Fatalf("unlinked records at the wallet = %d (%v); the fixture needs exactly the one", unlinked, err)
	}
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "failed" || code != "history_evm_node_state_balance_mismatch" {
		t.Fatalf("history = %s (%s), want failed with history_evm_node_state_balance_mismatch", status, code)
	}
}

// A deposit after the boundary is the live scanner's to credit, and the proof at the tip counts it.
func TestADepositAfterTheBoundaryIsTheScannersToCredit(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	wallet := f.allocate(t, nil)
	amount := big.NewInt(3_000_000_000_000_000)
	transaction, receipt := nativeTransfer(t, wallet.address, amount)
	after := uint64(wallet.boundary.Position) + 1
	f.node.exposeTransferBlock(t, after, transaction, receipt)
	f.fundFrom(t, wallet.address, after, amount)
	f.scan(t)

	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "completed" {
		t.Fatalf("history = %s (%s); a deposit above the boundary must not fail the proof", status, code)
	}
	owner := f.depositEffectWallet(t, transaction.Hash(), wallet.address)
	if owner == nil || *owner != wallet.id {
		t.Fatalf("the deposit at %d is credited to %v, want the wallet %s", after, owner, wallet.id)
	}
}

func TestADepositRecordedBeforeActivationStillCertifies(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	amount := big.NewInt(2_500_000_000_000_000)
	var transaction *types.Transaction
	wallet := f.allocate(t, func(address common.Address) {
		var receipt *types.Receipt
		transaction, receipt = nativeTransfer(t, address, amount)
		position := uint64(loadRuntimeCheckpoint(t, f.db, f.blockchainID).NextPosition)
		f.node.exposeTransferBlock(t, position, transaction, receipt)
		f.fundFrom(t, address, position, amount)
		f.scan(t)
		if owner := f.depositEffectWallet(t, transaction.Hash(), address); owner != nil {
			t.Fatalf("the scanner linked %v before activation; this fixture needs it unlinked", owner)
		}
	})

	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "completed" {
		t.Fatalf("history = %s (%s); once relinked, the wallet is credited exactly what the node holds", status, code)
	}
	if owner := f.depositEffectWallet(t, transaction.Hash(), wallet.address); owner == nil || *owner != wallet.id {
		t.Fatalf("the pre-activation deposit is credited to %v, want the wallet %s", owner, wallet.id)
	}
}

func TestAReorgThatReplacesTheBoundaryIsNotCertified(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	wallet := f.allocate(t, nil)
	f.state.mu.Lock()
	f.state.reorged[uint64(wallet.boundary.Position)] = true
	f.state.mu.Unlock()
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "failed" || code != "history_evm_node_state_boundary_reorged" {
		t.Fatalf("history = %s (%s), want failed with history_evm_node_state_boundary_reorged", status, code)
	}
}

func TestAStateTheNodeCannotServeRetriesThenFailsByName(t *testing.T) {
	config := testRuntimeConfig()
	config.HistoryMaximumAttempts = 3
	f := newNodeStateFixture(t, config)
	wallet := f.allocate(t, nil)
	f.state.mu.Lock()
	f.state.failing = errors.New("missing trie node")
	f.state.mu.Unlock()
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "failed" || code != "history_evm_node_state_unservable" {
		t.Fatalf("history = %s (%s), want failed with history_evm_node_state_unservable", status, code)
	}
	var deliveries int64
	if err := f.db.Raw(`SELECT delivery_count FROM history_backfill_jobs WHERE deposit_wallet_id = ?`,
		wallet.id).Scan(&deliveries).Error; err != nil {
		t.Fatal(err)
	}
	if deliveries != 3 {
		t.Fatalf("the unservable state was asked %d times, want every one of the 3 attempts", deliveries)
	}
}

// A resume walks again at a later boundary: the scanner's linked deposits count, nothing is re-read.
func TestAResumedWalletIsProvedAtItsNewBoundary(t *testing.T) {
	ctx := context.Background()
	f := newNodeStateFixture(t, testRuntimeConfig())
	wallet := f.allocate(t, nil)
	f.state.mu.Lock()
	f.state.reorged[uint64(wallet.boundary.Position)] = true
	f.state.mu.Unlock()
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "failed" {
		t.Fatalf("the first walk = %s (%s); this fixture needs it failed", status, code)
	}
	f.state.mu.Lock()
	delete(f.state.reorged, uint64(wallet.boundary.Position))
	f.state.mu.Unlock()

	amount := big.NewInt(4_000_000_000_000_000)
	transaction, receipt := nativeTransfer(t, wallet.address, amount)
	after := uint64(wallet.boundary.Position) + 1
	f.node.exposeTransferBlock(t, after, transaction, receipt)
	f.fundFrom(t, wallet.address, after, amount)
	f.scan(t)
	if _, err := ops.ResumeWalletHistory(ctx, f.db, ops.ResumeHistoryRequest{
		DepositWalletID: wallet.id, Operator: "node-state-test", Reason: "the boundary was reorganised",
	}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	lookups := f.lookups.Load()

	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "completed" {
		t.Fatalf("resumed history = %s (%s), want completed at the new boundary", status, code)
	}
	var walks []struct {
		Floor    int64  `gorm:"column:floor"`
		Boundary string `gorm:"column:boundary"`
	}
	if err := f.db.Raw(`
		SELECT deposit.history_floor_position AS floor, job.frozen_upper_boundary::text AS boundary
		  FROM history_backfill_jobs AS job JOIN deposit_wallets AS deposit ON deposit.id = job.deposit_wallet_id
		 WHERE job.deposit_wallet_id = ? AND job.status = 'completed'
	`, wallet.id).Scan(&walks).Error; err != nil {
		t.Fatal(err)
	}
	var resumed historybackfill.FrozenBoundary
	if len(walks) != 1 || json.Unmarshal([]byte(walks[0].Boundary), &resumed) != nil ||
		walks[0].Floor != wallet.floor || resumed.Position <= wallet.floor {
		t.Fatalf("completed walks = %+v; want one above the unchanged floor %d", walks, wallet.floor)
	}
	if got := f.lookups.Load() - lookups; got != 0 {
		t.Fatalf("re-read %d transactions the scanner had already credited to the wallet", got)
	}
}

// A reorganised record is not the ledger's: the node lost it too.
func TestAnOrphanedRecordDoesNotCount(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	var transaction *types.Transaction
	wallet := f.allocate(t, func(address common.Address) {
		var receipt *types.Receipt
		transaction, receipt = nativeTransfer(t, address, big.NewInt(1_000_000_000_000_000))
		f.node.exposeTransferBlock(t, uint64(loadRuntimeCheckpoint(t, f.db, f.blockchainID).NextPosition),
			transaction, receipt)
		f.scan(t)
		if err := f.db.Exec(`
			UPDATE chain_events SET status = 'orphaned'
			 WHERE id IN (SELECT event_id FROM chain_effects WHERE address = ?)
		`, strings.ToLower(address.Hex())).Error; err != nil {
			t.Fatalf("orphan the recorded deposit: %v", err)
		}
	})
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "completed" {
		t.Fatalf("history = %s (%s); an orphaned record must not count", status, code)
	}
	if owner := f.depositEffectWallet(t, transaction.Hash(), wallet.address); owner != nil {
		t.Fatalf("the orphaned deposit was relinked to %s", owner)
	}
}

// Only a named wallet, and never "every asset" of an empty set.
func TestTheNodeStateVerifierCertifiesOnlyAWalletItWasShown(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	wallet := f.allocate(t, nil)
	floor := wallet.floor
	native := chainevm.Asset{ChainAssetID: f.assetID, Decimals: 18}
	request := historyevm.TerminalVerificationRequest{
		BlockchainID: f.blockchainID, ChainID: 1, Provider: historyevm.ProviderEtherscanV2,
		Stream: historyevm.StreamTokenTx, FrozenPosition: wallet.boundary.Position,
		FrozenBlockHash: wallet.boundary.BlockHash, AllowlistRevision: 1,
		WalletID: wallet.id, Address: wallet.address.Hex(), FloorPosition: &floor,
		Assets: historyevm.AssetSnapshot{Revision: 1, Native: &native, Tokens: map[string]chainevm.Asset{}},
	}
	var refused *historybackfill.SafeError
	if _, err := historyevm.VerifyTerminalCoverage(context.Background(), f.verifier, request); !errors.As(err, &refused) ||
		refused.Code != "history_evm_asset_snapshot_invalid" {
		t.Fatalf("an empty token set = %v, want a permanent history_evm_asset_snapshot_invalid", err)
	}
	// An untouched wallet, so each case below is refused only for what it leaves out.
	request.Stream = historyevm.StreamTxList
	for name, leaveOut := range map[string]func(*historyevm.TerminalVerificationRequest){
		"no wallet id": func(r *historyevm.TerminalVerificationRequest) { r.WalletID = uuid.Nil },
		"no address":   func(r *historyevm.TerminalVerificationRequest) { r.Address = "" },
		"no floor":     func(r *historyevm.TerminalVerificationRequest) { r.FloorPosition = nil },
	} {
		probe := request
		leaveOut(&probe)
		if _, err := historyevm.VerifyTerminalCoverage(context.Background(), f.verifier, probe); !errors.Is(
			err, historyevm.ErrTerminalCoverageUnprovable) {
			t.Fatalf("a request with %s = %v, want ErrTerminalCoverageUnprovable", name, err)
		}
	}
	if _, err := historyevm.VerifyTerminalCoverage(context.Background(), f.verifier, request); err != nil {
		t.Fatalf("the complete request was refused, so the cases above prove nothing: %v", err)
	}
}

// The proof compares the node at the tip with canonical credits at or below it, nothing else.
func TestOnlyCanonicalCreditsAtOrBelowTheTipCount(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	wallet := f.allocate(t, nil)
	f.node.exposeEmptyBlock(uint64(wallet.boundary.Position) + 1)
	orphaned, orphanedReceipt := nativeTransfer(t, wallet.address, big.NewInt(1_100_000_000_000_000))
	f.node.exposeTransferBlock(t, uint64(wallet.boundary.Position)+2, orphaned, orphanedReceipt)
	above, aboveReceipt := nativeTransfer(t, wallet.address, big.NewInt(2_300_000_000_000_000))
	const abovePosition = uint64(38)
	f.node.exposeTransferBlock(t, abovePosition, above, aboveReceipt)
	f.fundFrom(t, wallet.address, abovePosition, big.NewInt(2_300_000_000_000_000))
	f.scan(t)
	for _, deposit := range []*types.Transaction{orphaned, above} {
		if owner := f.depositEffectWallet(t, deposit.Hash(), wallet.address); owner == nil || *owner != wallet.id {
			t.Fatalf("the scanner credited %s to %v, want the wallet %s", deposit.Hash(), owner, wallet.id)
		}
	}
	testutil.MustExec(t, f.db, `
		UPDATE chain_events SET status = 'orphaned'
		 WHERE chain_transaction_id IN (SELECT id FROM chain_transactions WHERE tx_hash = ?)
	`, strings.ToLower(orphaned.Hash().Hex()))
	tip := abovePosition - 1
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET next_position = ?, last_block_hash = ? WHERE blockchain_id = ?
	`, tip+1, strings.ToLower(f.headerHash(t, tip).Hex()), f.blockchainID)

	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "completed" {
		t.Fatalf("history = %s (%s); the node holds nothing at %d and the wallet is credited nothing there",
			status, code, tip)
	}
}

type snapshotLoader struct{ snapshot historyevm.AssetSnapshot }

func (l snapshotLoader) LoadHistoryAssets(context.Context, historybackfill.Job) (historyevm.AssetSnapshot, error) {
	return l.snapshot, nil
}

// A token job proves each token's balance at the scanner's latest block, and the account untouched on every walk.
func TestATokenBalanceIsProvedAtTheScannersTip(t *testing.T) {
	ctx := context.Background()
	f := newNodeStateFixture(t, testRuntimeConfig())
	tip := f.advance(t)
	source, err := chainevm.NewRPCSource(f.node, chainevm.RPCSourceConfig{ChainID: big.NewInt(1)})
	if err != nil {
		t.Fatal(err)
	}
	const contract = "0xdac17f958d2ee523a2206206994597c13d831ec7"
	native := chainevm.Asset{ChainAssetID: f.assetID, Decimals: 18}
	snapshot := historyevm.AssetSnapshot{Revision: 2, Native: &native, Tokens: map[string]chainevm.Asset{
		contract: {ChainAssetID: uuid.New(), Decimals: 6},
	}}
	indexer := &countingHistoryClient{}
	adapters, err := historyevm.NewAdapters(f.blockchainID, 1, indexer, source, snapshotLoader{snapshot},
		historyevm.Config{TerminalVerifier: f.verifier})
	if err != nil {
		t.Fatal(err)
	}
	var tokens historybackfill.Adapter
	for _, adapter := range adapters {
		if adapter.Key().Stream == historyevm.StreamTokenTx {
			tokens = adapter
		}
	}

	const boundary = uint64(33)
	frozen, err := json.Marshal(map[string]any{
		"position": boundary, "block_hash": strings.ToLower(f.headerHash(t, boundary).Hex()),
		"checkpoint_id": uuid.New(), "checkpoint_version": 1, "checkpoint_stream": chainevm.Stream,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		floor   int64
		nonce   uint64
		balance int64
		code    string
	}{
		{"an untouched token balance", int64(boundary), 0, 0, ""},
		{"a token balance the ledger does not hold", int64(boundary), 0, 5_000_000, "history_evm_node_state_balance_mismatch"},
		{"a later walk after the wallet has sent", 20, 3, 0, "history_evm_node_state_nonce_nonzero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			account := crypto.PubkeyToAddress(key.PublicKey)
			f.state.mu.Lock()
			f.state.nonce[stateKey{account, tip}] = tc.nonce
			f.state.tokens[tokenKey{account, common.HexToAddress(contract), tip}] = big.NewInt(tc.balance)
			f.state.mu.Unlock()
			floor := tc.floor
			page, err := tokens.FetchPage(ctx, historybackfill.Job{
				ID: uuid.New(), DepositWalletID: uuid.New(), WalletID: uuid.New(), BlockchainID: f.blockchainID,
				Address: account.Hex(), HistoryFloorPosition: &floor, Provider: historyevm.ProviderEtherscanV2,
				Stream: historyevm.StreamTokenTx, Generation: 2, FrozenUpperBoundary: historybackfill.Boundary(frozen),
				OpaqueCursor: json.RawMessage(`{}`), AllowlistRevision: 2, MaxAttempts: 5,
			})
			if tc.code == "" {
				if err != nil || !page.Done {
					t.Fatalf("an untouched token balance was not certified: done=%v err=%v", page.Done, err)
				}
				return
			}
			var refused *historybackfill.SafeError
			if !errors.As(err, &refused) || refused.Code != tc.code || refused.Retryable {
				t.Fatalf("FetchPage = %v, want a permanent %s", err, tc.code)
			}
		})
	}
	if calls := indexer.calls.Load(); calls != 0 {
		t.Fatalf("the indexer was asked %d times", calls)
	}
}

var (
	_ historyevm.NodeStateReader = (*fakeNodeState)(nil)
	_ evmruntime.Node            = byHashNode{}
	_ chainevm.TransactionRPC    = byHashNode{}
	_ historyevm.Client          = (*countingHistoryClient)(nil)
)
