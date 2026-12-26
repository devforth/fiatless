package runtime_test

import (
	"context"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The typed read path never checks a trie root, so a plain keccak will do.
type listHasher struct{ state crypto.KeccakState }

func newListHasher() *listHasher { return &listHasher{state: crypto.NewKeccakState()} }

func (h *listHasher) Reset() { h.state.Reset() }

func (h *listHasher) Update(key, value []byte) error {
	h.state.Write(key)
	h.state.Write(value)
	return nil
}

func (h *listHasher) Hash() common.Hash {
	var out common.Hash
	_, _ = h.state.Read(out[:])
	return out
}

// Re-chains every later header onto the new hash so a drain reaches the head without a reorg.
func (n *fakeNode) exposeTransferBlock(
	t *testing.T, position uint64, transaction *types.Transaction, receipt *types.Receipt,
) *types.Block {
	t.Helper()
	return n.exposeBlock(t, position, []*types.Transaction{transaction}, []*types.Receipt{receipt})
}

func (n *fakeNode) exposeBlock(
	t *testing.T, position uint64, transactions []*types.Transaction, receipts []*types.Receipt,
) *types.Block {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	header := n.headers[strconv.FormatUint(position, 10)]
	if header == nil {
		t.Fatalf("fake node has no header at %d", position)
	}
	block := types.NewBlock(header, &types.Body{Transactions: transactions}, receipts, newListHasher())
	if n.receipts == nil {
		n.receipts = make(map[common.Hash]*types.Receipt)
	}
	for index, receipt := range receipts {
		receipt.BlockHash, receipt.BlockNumber = block.Hash(), new(big.Int).SetUint64(position)
		receipt.TransactionIndex = uint(index)
		for _, entry := range receipt.Logs {
			entry.BlockHash, entry.BlockNumber, entry.TxHash = block.Hash(), position, transactions[index].Hash()
			entry.TxIndex = uint(index)
		}
		n.receipts[transactions[index].Hash()] = receipt
	}
	n.blocks[position] = block
	n.headers[strconv.FormatUint(position, 10)] = block.Header()
	parent := block.Hash()
	for later := position + 1; later <= n.blockNumber; later++ {
		key := strconv.FormatUint(later, 10)
		rechained := types.CopyHeader(n.headers[key])
		rechained.ParentHash = parent
		n.headers[key] = rechained
		n.blocks[later] = types.NewBlockWithHeader(rechained)
		parent = rechained.Hash()
	}
	return block
}

func topicOf(address common.Address) common.Hash {
	return common.BytesToHash(common.LeftPadBytes(address.Bytes(), 32))
}

func erc20Transfer(t *testing.T, chainID int64, contract, to common.Address, amount *big.Int) (*types.Transaction, *types.Receipt) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(chainID)), &types.LegacyTx{
		Nonce: 0, To: &contract, Value: new(big.Int), Gas: 60_000, GasPrice: big.NewInt(1_000_000_000),
		Data: append([]byte{0xa9, 0x05, 0x9c, 0xbb}, make([]byte, 64)...),
	})
	if err != nil {
		t.Fatal(err)
	}
	receipt := &types.Receipt{
		Type: types.LegacyTxType, Status: types.ReceiptStatusSuccessful,
		CumulativeGasUsed: 51_000, GasUsed: 51_000, EffectiveGasPrice: big.NewInt(1_000_000_000),
		TxHash: transaction.Hash(),
		Logs: []*types.Log{{
			Address: contract,
			Topics: []common.Hash{
				common.HexToHash(chainevm.ERC20TransferTopic),
				topicOf(crypto.PubkeyToAddress(key.PublicKey)), topicOf(to),
			},
			Data: common.LeftPadBytes(amount.Bytes(), 32), Index: 0, TxIndex: 0,
		}},
	}
	return transaction, receipt
}

func admitToken(t *testing.T, db *gorm.DB, blockchainID, nativeAssetID uuid.UUID, contract string) provisioning.AdmissionResult {
	t.Helper()
	var coinID string
	if err := db.Raw(`SELECT coin_id::text FROM chain_assets WHERE id = ?`, nativeAssetID).Scan(&coinID).Error; err != nil {
		t.Fatalf("read the network's coin: %v", err)
	}
	asset, err := assets.NewEVMERC20(contract)
	if err != nil {
		t.Fatal(err)
	}
	result, err := provisioning.AdmitCanonicalAsset(context.Background(), db, provisioning.AdmitAsset{
		BlockchainID: blockchainID, Asset: asset, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: 6, CoinID: uuid.MustParse(coinID), Owner: "adoption-test",
	}, runtimeassets.Binding())
	if err != nil {
		t.Fatalf("admit %s: %v", contract, err)
	}
	return result
}

func TestScannerAdoptsAConsoleAdmissionInProcess(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1)
	bundle, err := evmruntime.NewBundle(ctx, db, []evmruntime.Network{fixture.network}, testRuntimeConfig())
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision canonical EVM runtime: %v", err)
	}
	const usdt = "0xdac17f958d2ee523a2206206994597c13d831ec7"
	admitted := admitToken(t, db, blockchainID, fixture.assetID, usdt)
	if admitted.Revision != 2 || admitted.Adoption.Revision != 2 {
		t.Fatalf("admission = %+v, want revision 2 adopted", admitted)
	}

	before := loadRuntimeCheckpoint(t, db, blockchainID)
	holder := seedRuntimeDepositWallet(t, db, blockchainID, "holder", 1,
		time.Now().UTC().Add(-time.Minute))
	var holderAddress string
	if err := db.Raw(`SELECT address FROM deposit_wallets WHERE id = ?`, holder).Scan(&holderAddress).Error; err != nil {
		t.Fatal(err)
	}
	transaction, receipt := erc20Transfer(t, 1, common.HexToAddress(usdt), common.HexToAddress(holderAddress), big.NewInt(5_000_000))
	fixture.node.exposeTransferBlock(t, uint64(before.NextPosition), transaction, receipt)

	liveTaskName := "canonical-evm-live-" + blockchainID.String()
	var liveTask func(context.Context) error
	for _, task := range bundle.Tasks() {
		if task.Name == liveTaskName {
			liveTask = task.Do
		}
	}
	if liveTask == nil {
		t.Fatalf("canonical runtime has no task %q", liveTaskName)
	}
	if err := liveTask(ctx); err != nil {
		t.Fatalf("live task across the adoption: %v", err)
	}

	after := loadRuntimeCheckpoint(t, db, blockchainID)
	if after.NextPosition <= before.NextPosition || after.AllowlistRevision != 2 {
		t.Fatalf("checkpoint after the tick = next %d revision %d, want progress past %d at revision 2",
			after.NextPosition, after.AllowlistRevision, before.NextPosition)
	}
	var events []struct {
		EventKey          string
		AllowlistRevision int64
	}
	if err := db.Raw(`
		SELECT event_key, allowlist_revision
		  FROM chain_events WHERE blockchain_id = ? AND event_kind = ?
	`, blockchainID, chainevm.EventKindERC20Transfer).Scan(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || !strings.Contains(events[0].EventKey, ":erc20:"+usdt+":") ||
		events[0].AllowlistRevision != 2 {
		t.Fatalf("ERC-20 transfer events after adoption = %+v, want exactly one for %s at revision 2", events, usdt)
	}
}
