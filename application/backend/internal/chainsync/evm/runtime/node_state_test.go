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

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	historyevm "github.com/devforth/fiatless/application/backend/internal/historybackfill/evm"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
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

type nodeStateFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	node         *fakeNode
	lookups      *atomic.Int64
	state        *fakeNodeState
	bundle       *evmruntime.Bundle
	tasks        []tasks.Task
	allocated    uint32
	// Runs at the next allocate before the address is a wallet, so what it records stays unlinked.
	beforeCreation func(common.Address)
}

func newNodeStateFixture(t *testing.T, config evmruntime.Config) *nodeStateFixture {
	t.Helper()
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	network := seedRuntimeNetwork(t, db, blockchainID, 1)
	state, lookups := newFakeNodeState(network.node), &atomic.Int64{}
	network.network.Node = byHashNode{fakeNode: network.node, lookups: lookups}
	network.network.State = state
	bundle, err := evmruntime.NewBundle(ctx, db, []evmruntime.Network{network.network}, config)
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision on node_state: %v", err)
	}
	return &nodeStateFixture{
		db: db, blockchainID: blockchainID, assetID: network.assetID,
		node: network.node, lookups: lookups, state: state, bundle: bundle, tasks: bundle.Tasks(),
	}
}

type allocatedWallet struct {
	id       uuid.UUID
	address  common.Address
	floor    int64
	boundary historybackfill.FrozenBoundary
}

func (w allocatedWallet) boundaryHash() common.Hash { return common.HexToHash(w.boundary.BlockHash) }

// As POST /wallets writes the wallet, then the bundle's own enrollment pass, which freezes the boundary.
// afterCreation runs once the wallet is active and before its history is queued.
func (f *nodeStateFixture) allocate(t *testing.T, afterCreation func(common.Address)) allocatedWallet {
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
		testutil.SeedCustodyRoot(t, f.db, metaID, f.blockchainID, "0x"+strings.Repeat("9", 40))
	}
	walletID := uuid.New()
	now := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	// EIP-55, as production stores it; effects are stored lower-case.
	address := crypto.PubkeyToAddress(key.PublicKey)
	if f.beforeCreation != nil {
		f.beforeCreation(address)
		f.beforeCreation = nil
	}
	f.allocated++
	if err := f.db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address.Hex(), MetaID: metaID, DerivationIndex: f.allocated,
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", f.allocated),
	}).Error; err != nil {
		t.Fatalf("derive the wallet: %v", err)
	}
	addressType, hex := "evm_hex", address.Hex()
	if err := f.db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, BlockchainID: f.blockchainID, WalletID: &walletID, ExternalID: "node-state-" + walletID.String(),
		ActualAddressType: &addressType, Address: &hex,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: models.DepositHistorySyncStatusPending,
		RequestedBy: "node-state-test", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create the deposit wallet: %v", err)
	}
	testutil.SetCreationFloor(t, f.db, walletID)
	if afterCreation != nil {
		afterCreation(address)
	}
	if enrolled, err := f.bundle.EnqueueExistingWallets(ctx, 1); err != nil || enrolled.Processed != 1 {
		t.Fatalf("enroll the wallet's history: %+v, %v", enrolled, err)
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
	if wallet.boundary.Position < wallet.floor {
		t.Fatalf("enrollment froze %d below the floor %d", wallet.boundary.Position, wallet.floor)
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
	_, err := ops.ResumeWalletHistory(context.Background(), f.db, ops.ResumeHistoryRequest{WalletID: wallet.id,
		Operator: "operator:console", Reason: "try the proof again",
		ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, f.db, "admin_console.history.resume", "wallet",
			wallet.id.String(), map[string]any{"reason": "try the proof again"})})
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

func TestAFreshWalletCompletesFromItsNode(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	wallet := f.allocate(t, nil)
	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "completed" {
		t.Fatalf("fresh wallet history = %s (%s), want completed", status, code)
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
		refusal, ok := errors.AsType[*ops.DoorRefusal](f.resume(t, neverFresh))
		if !ok || refusal.Code != ops.HistoryAddressUsedBefore {
			t.Errorf("resume after %s = %v, want %s", neverFresh.address, refusal, ops.HistoryAddressUsedBefore)
		}
		if status, _ := f.outcome(t, neverFresh); status != "failed" {
			t.Errorf("a refused resume left %s at %s", neverFresh.address, status)
		}
	}
	if err := f.resume(t, funded); err != nil {
		t.Fatalf("a balance is proved again on the next walk, so its resume must go ahead: %v", err)
	}
}

// Native coins above the credited sum are the balance check's to report once a block above the address's floor was read
// without its internal transfers; anything else still fails the proof.
func TestCoinsFromAnUntracedTransactionDoNotFailTheProof(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	paid, short := f.allocate(t, nil), f.allocate(t, nil)
	transaction, receipt := nativeTransfer(t, short.address, big.NewInt(5))
	f.node.exposeTransferBlock(t, uint64(short.boundary.Position)+1, transaction, receipt)
	tip := f.advance(t)
	if err := evmruntime.RecordUntraced(context.Background(), f.db, f.blockchainID, "node-state-test", f.node.blockNumber,
		tip.Hex(), []string{"0xa"}); err != nil {
		t.Fatal(err)
	}
	later := f.allocate(t, nil)
	if later.floor != int64(f.node.blockNumber) {
		t.Fatalf("the later address's floor is %d, want the untraced block %d", later.floor, f.node.blockNumber)
	}
	f.state.mu.Lock()
	f.state.native[stateKey{paid.address, tip}] = big.NewInt(1)
	f.state.native[stateKey{short.address, tip}] = big.NewInt(4)
	f.state.native[stateKey{later.address, tip}] = big.NewInt(1)
	f.state.mu.Unlock()
	f.settle(t, paid, short, later)
	if status, code := f.outcome(t, paid); status != "completed" {
		t.Errorf("paid in the untraced block: history = %s (%s), want completed", status, code)
	}
	for name, wallet := range map[string]allocatedWallet{"holds less than credited": short, "created after the block": later} {
		if status, code := f.outcome(t, wallet); status != "failed" || code != "history_evm_node_state_balance_mismatch" {
			t.Errorf("%s: history = %s (%s), want failed with history_evm_node_state_balance_mismatch", name, status, code)
		}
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
	f := newNodeStateFixture(t, testRuntimeConfig())
	tip := f.advance(t)
	wallet := f.allocate(t, nil)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET next_position = ?, last_block_hash = ? WHERE blockchain_id = ?
	`, wallet.boundary.Position, strings.ToLower(f.headerHash(t, uint64(wallet.boundary.Position)-1).Hex()), f.blockchainID)

	history := f.task(t, "canonical-evm-history-backfill")
	for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); {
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
	f := newNodeStateFixture(t, testRuntimeConfig())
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

// The node's token balance from position on, at every block it serves.
func (f *nodeStateFixture) tokensFrom(t *testing.T, account, contract common.Address, position uint64, amount *big.Int) {
	t.Helper()
	for block := position; block <= f.node.blockNumber; block++ {
		hash := f.headerHash(t, block)
		f.state.mu.Lock()
		f.state.tokens[tokenKey{account, contract, hash}] = amount
		f.state.mu.Unlock()
	}
}

// One walk relinks the wallet's token record beside its native one, so the proof counts what the scanner recorded
// before the address was a wallet.
func TestOneWalkRelinksATokenRecordedBeforeTheWallet(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	const usdt = "0xdac17f958d2ee523a2206206994597c13d831ec7"
	token := admitToken(t, f.db, f.blockchainID, f.assetID, usdt).ChainAssetID
	testutil.MustExec(t, f.db, `
		UPDATE chain_assets SET state = 'active', reason_code = NULL, deposit_enabled = true,
		       verified_position = 1, verification = '{"test":true}'
		 WHERE id = ?
	`, token)
	contract, amount := common.HexToAddress(usdt), big.NewInt(5_000_000)
	var transfer common.Hash
	f.beforeCreation = func(address common.Address) {
		// Recorded because the tracked main wallet pays it; the address is no wallet yet, so it stays unlinked.
		transaction, receipt := erc20Transfer(t, 1, contract, address, amount)
		receipt.Logs[0].Topics[1] = topicOf(common.HexToAddress("0x" + strings.Repeat("9", 40)))
		position := uint64(loadRuntimeCheckpoint(t, f.db, f.blockchainID).NextPosition)
		f.node.exposeTransferBlock(t, position, transaction, receipt)
		f.tokensFrom(t, address, contract, position, amount)
		f.scan(t)
		transfer = transaction.Hash()
	}
	wallet := f.allocate(t, nil)
	var unlinked int64
	if err := f.db.Raw(`SELECT count(*) FROM chain_effects WHERE address = ? AND chain_asset_id = ? AND wallet_id IS NULL`,
		strings.ToLower(wallet.address.Hex()), token).Scan(&unlinked).Error; err != nil || unlinked != 1 {
		t.Fatalf("unlinked token records at the wallet = %d (%v); the fixture needs exactly the one", unlinked, err)
	}

	f.settle(t, wallet)
	if status, code := f.outcome(t, wallet); status != "completed" {
		t.Fatalf("history = %s (%s); the walk must relink the token it holds and prove it", status, code)
	}
	var owners []string
	if err := f.db.Raw(`
		SELECT COALESCE(effect.wallet_id::text, '') FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN chain_transactions AS chain_tx ON chain_tx.id = event.chain_transaction_id
		 WHERE chain_tx.tx_hash = ? AND effect.address = ? AND effect.chain_asset_id = ?
	`, strings.ToLower(transfer.Hex()), strings.ToLower(wallet.address.Hex()), token).Scan(&owners).Error; err != nil {
		t.Fatal(err)
	}
	if len(owners) != 1 || owners[0] != wallet.id.String() {
		t.Fatalf("the token credit is owned by %v, want the wallet %s", owners, wallet.id)
	}
}

// An internal transfer recorded before the address was a wallet stays unlinked: the history decoder cannot relink it.
func TestADepositTheRelinkPageCannotCreditFailsTheProof(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	amount := big.NewInt(700_000_000_000_000)
	f.beforeCreation = func(address common.Address) {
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
	}
	wallet := f.allocate(t, nil)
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
	f := newNodeStateFixture(t, testRuntimeConfig())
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
	// Ten, the one attempt budget every history job gets.
	if deliveries != 10 {
		t.Fatalf("the unservable state was asked %d times, want every one of the 10 attempts", deliveries)
	}
}

// A resume walks again at a later boundary: the scanner's linked deposits count, nothing is re-read.
func TestAResumedWalletIsProvedAtItsNewBoundary(t *testing.T) {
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
	if err := f.resume(t, wallet); err != nil {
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

}

// The adapter the runtime composes, over a snapshot the test chooses.
func (f *nodeStateFixture) adapter(t *testing.T, snapshot historyevm.AssetSnapshot) *historyevm.Adapter {
	t.Helper()
	source, err := chainevm.NewRPCSource(f.node, chainevm.RPCSourceConfig{ChainID: big.NewInt(1)})
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := historyevm.NewAdapter(f.blockchainID, f.db, f.state, source, snapshotLoader{snapshot})
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func historyJob(
	t *testing.T, blockchainID uuid.UUID, boundary historybackfill.FrozenBoundary, address string, floor, revision int64,
) historybackfill.Job {
	t.Helper()
	frozen, err := json.Marshal(boundary)
	if err != nil {
		t.Fatal(err)
	}
	return historybackfill.Job{
		ID: uuid.New(), DepositWalletID: uuid.New(), WalletID: uuid.New(), BlockchainID: blockchainID,
		Address: address, HistoryFloorPosition: &floor,
		Provider: historyevm.ProviderNode, Stream: historyevm.StreamHistory, Generation: 2,
		FrozenUpperBoundary: historybackfill.Boundary(frozen), OpaqueCursor: json.RawMessage(`{}`),
		AllowlistRevision: revision, MaxAttempts: 5,
	}
}

// Only a named wallet, and never "every asset" of an empty set.
func TestTheProofCertifiesOnlyAWalletItIsShown(t *testing.T) {
	f := newNodeStateFixture(t, testRuntimeConfig())
	wallet := f.allocate(t, nil)
	native := chainevm.Asset{ChainAssetID: f.assetID, Decimals: 18}
	complete := historyJob(t, f.blockchainID, wallet.boundary, wallet.address.Hex(), wallet.floor, 1)
	complete.DepositWalletID, complete.WalletID = wallet.id, wallet.id
	// An untouched wallet, so each case below is refused only for what it leaves out.
	for name, tc := range map[string]struct {
		leaveOut func(*historybackfill.Job, *historyevm.AssetSnapshot)
		code     string
	}{
		"every asset": {func(_ *historybackfill.Job, snapshot *historyevm.AssetSnapshot) {
			snapshot.NativeRequested = false
		}, "history_evm_asset_snapshot_invalid"},
		"no wallet id": {func(job *historybackfill.Job, _ *historyevm.AssetSnapshot) {
			job.WalletID = uuid.Nil
		}, "history_evm_invalid_wallet"},
		"no address": {func(job *historybackfill.Job, _ *historyevm.AssetSnapshot) {
			job.Address = ""
		}, "history_evm_invalid_wallet"},
		"no floor": {func(job *historybackfill.Job, _ *historyevm.AssetSnapshot) {
			job.HistoryFloorPosition = nil
		}, "history_evm_untrusted_floor"},
	} {
		probe, snapshot := complete, historyevm.AssetSnapshot{Revision: 1, Native: &native, NativeRequested: true}
		tc.leaveOut(&probe, &snapshot)
		_, err := f.adapter(t, snapshot).FetchPage(context.Background(), probe)
		var refused *historybackfill.SafeError
		if !errors.As(err, &refused) || refused.Code != tc.code || refused.Retryable {
			t.Fatalf("a walk with %s left out = %v, want a permanent %s", name, err, tc.code)
		}
	}
	page, err := f.adapter(t, historyevm.AssetSnapshot{Revision: 1, Native: &native, NativeRequested: true}).
		FetchPage(context.Background(), complete)
	if err != nil || !page.Done {
		t.Fatalf("the complete walk = done:%v err:%v, so the cases above prove nothing", page.Done, err)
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

// A token-only wallet proves each token's balance at the scanner's latest block, and the account untouched on every
// walk; its native asset only decodes fees.
func TestATokenBalanceIsProvedAtTheScannersTip(t *testing.T) {
	ctx := context.Background()
	f := newNodeStateFixture(t, testRuntimeConfig())
	tip := f.advance(t)
	// Token payments are read from the logs, so an untraced transaction excuses none.
	if err := evmruntime.RecordUntraced(ctx, f.db, f.blockchainID, "node-state-test", f.node.blockNumber, tip.Hex(),
		[]string{"0xa"}); err != nil {
		t.Fatal(err)
	}
	const contract = "0xdac17f958d2ee523a2206206994597c13d831ec7"
	native := chainevm.Asset{ChainAssetID: f.assetID, Decimals: 18}
	tokens := f.adapter(t, historyevm.AssetSnapshot{Revision: 2, Native: &native, Tokens: map[string]chainevm.Asset{
		contract: {ChainAssetID: uuid.New(), Decimals: 6},
	}})
	const boundary = uint64(33)
	frozen := historybackfill.FrozenBoundary{
		Position: int64(boundary), BlockHash: strings.ToLower(f.headerHash(t, boundary).Hex()),
		CheckpointID: uuid.New(), CheckpointVersion: 1, CheckpointStream: chainevm.Stream,
	}
	for _, tc := range []struct {
		name    string
		floor   int64
		nonce   uint64
		native  int64
		balance int64
		code    string
	}{
		{"an untouched token balance", int64(boundary), 0, 0, 0, ""},
		// The job covers the token alone, so the native balance is not its to prove.
		{"a native balance outside the job", int64(boundary), 0, 7, 0, ""},
		{"a token balance the ledger does not hold", int64(boundary), 0, 0, 5_000_000, "history_evm_node_state_balance_mismatch"},
		{"a later walk after the wallet has sent", 20, 3, 0, 0, "history_evm_node_state_nonce_nonzero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			account := crypto.PubkeyToAddress(key.PublicKey)
			f.state.mu.Lock()
			f.state.nonce[stateKey{account, tip}] = tc.nonce
			f.state.native[stateKey{account, tip}] = big.NewInt(tc.native)
			f.state.tokens[tokenKey{account, common.HexToAddress(contract), tip}] = big.NewInt(tc.balance)
			f.state.mu.Unlock()
			page, err := tokens.FetchPage(ctx, historyJob(t, f.blockchainID, frozen, account.Hex(), tc.floor, 2))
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
}

var (
	_ historyevm.NodeStateReader = (*fakeNodeState)(nil)
	_ evmruntime.Node            = byHashNode{}
	_ chainevm.TransactionRPC    = byHashNode{}
)
