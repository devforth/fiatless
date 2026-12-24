package chains

import (
	"encoding/json"
	"errors"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const (
	evmNodeGas     = 21_000
	evmNodeBaseFee = 7
	evmNodeTip     = 3
)

var evmCustomerKey, _ = crypto.ToECDSA(crypto.Keccak256([]byte("a customer outside the install")))

// An EVM node whose blocks hold the native transfers sent to it, and whose accounts hold what those blocks moved.
type evmLedgerNode struct {
	mu      sync.Mutex
	url     string
	signer  types.Signer
	blocks  []evmNodeBlock
	open    []*types.Transaction
	pending map[common.Address]evmNodeAccount
	// Why each refused transaction was refused.
	refused []string
}

type evmNodeAccount struct {
	wei   *big.Int
	nonce uint64
}

type evmNodeBlock struct {
	header       *types.Header
	transactions []*types.Transaction
	accounts     map[common.Address]evmNodeAccount
}

func newEVMLedgerNode(t *testing.T, chainID int64) *evmLedgerNode {
	t.Helper()
	customer := crypto.PubkeyToAddress(evmCustomerKey.PublicKey)
	node := &evmLedgerNode{signer: types.LatestSignerForChainID(big.NewInt(chainID)),
		pending: map[common.Address]evmNodeAccount{customer: {wei: evmWei(100_000)}}}
	for range 101 {
		node.mine()
	}
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	node.url = server.URL
	return node
}

// Thousandths of a coin of 18 decimals, in wei.
func evmWei(thousandths int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(thousandths), big.NewInt(1_000_000_000_000_000))
}

// A customer's transfer from outside the install, in the next block.
func (n *evmLedgerNode) pay(t *testing.T, destination string, wei *big.Int) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	to := common.HexToAddress(destination)
	transfer, err := types.SignNewTx(evmCustomerKey, n.signer, &types.LegacyTx{
		Nonce: n.pending[crypto.PubkeyToAddress(evmCustomerKey.PublicKey)].nonce, To: &to, Value: wei, Gas: evmNodeGas,
		GasPrice: big.NewInt(evmNodeBaseFee + evmNodeTip),
	})
	if err == nil {
		err = n.send(transfer)
	}
	if err != nil {
		t.Fatalf("pay %s: %v", destination, err)
	}
}

func (n *evmLedgerNode) balance(address, _ string) *big.Int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.blocks[len(n.blocks)-1].accounts[common.HexToAddress(address)].held()
}

func (a evmNodeAccount) held() *big.Int {
	if a.wei == nil {
		return new(big.Int)
	}
	return a.wei
}

func (n *evmLedgerNode) mine() {
	n.mu.Lock()
	defer n.mu.Unlock()
	header := &types.Header{UncleHash: types.EmptyUncleHash, TxHash: types.EmptyTxsHash, ReceiptHash: types.EmptyReceiptsHash,
		Difficulty: new(big.Int), Number: big.NewInt(int64(len(n.blocks))), GasLimit: 30_000_000, Time: 1_700_000_000,
		Extra: []byte{}, BaseFee: big.NewInt(evmNodeBaseFee)}
	if len(n.blocks) > 0 {
		header.ParentHash = n.blocks[len(n.blocks)-1].header.Hash()
	}
	if len(n.open) > 0 {
		header.TxHash = crypto.Keccak256Hash(n.open[0].Hash().Bytes())
	}
	n.blocks = append(n.blocks, evmNodeBlock{header: header, transactions: n.open, accounts: maps.Clone(n.pending)})
	n.open = nil
}

func evmNodePrice(transaction *types.Transaction) *big.Int {
	price := new(big.Int).Add(big.NewInt(evmNodeBaseFee), transaction.GasTipCap())
	if price.Cmp(transaction.GasFeeCap()) > 0 {
		return transaction.GasFeeCap()
	}
	return price
}

// Takes a transfer its sender can pay for now, at its own nonce, into the next block.
func (n *evmLedgerNode) send(transaction *types.Transaction) error {
	sender, err := types.Sender(n.signer, transaction)
	from, to := n.pending[sender], transaction.To()
	switch {
	case err != nil:
		return err
	case slices.ContainsFunc(n.open, func(known *types.Transaction) bool { return known.Hash() == transaction.Hash() }):
		return errors.New("already known")
	case transaction.Nonce() < from.nonce:
		return errors.New("nonce too low")
	case transaction.Nonce() > from.nonce:
		return errors.New("nonce too high")
	case transaction.GasFeeCap().Cmp(big.NewInt(evmNodeBaseFee)) < 0:
		return errors.New("max fee per gas less than block base fee")
	case from.held().Cmp(transaction.Cost()) < 0:
		return errors.New("insufficient funds for gas * price + value")
	}
	fee := new(big.Int).Mul(evmNodePrice(transaction), big.NewInt(evmNodeGas))
	n.pending[sender] = evmNodeAccount{nonce: from.nonce + 1,
		wei: new(big.Int).Sub(from.held(), new(big.Int).Add(transaction.Value(), fee))}
	receiver := n.pending[*to]
	receiver.wei = new(big.Int).Add(receiver.held(), transaction.Value())
	n.pending[*to] = receiver
	n.open = append(n.open, transaction)
	return nil
}

func (n *evmLedgerNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	n.mu.Lock()
	result, err := n.answer(request.Method, request.Params)
	n.mu.Unlock()
	answer := map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}
	if err != nil {
		answer = map[string]any{"jsonrpc": "2.0", "id": request.ID,
			"error": map[string]any{"code": -32000, "message": err.Error()}}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

func (n *evmLedgerNode) answer(method string, params []json.RawMessage) (any, error) {
	text := func(index int) (value string) {
		if index < len(params) {
			_ = json.Unmarshal(params[index], &value)
		}
		return value
	}
	switch method {
	case "eth_chainId":
		return (*hexutil.Big)(n.signer.ChainID()), nil
	case "eth_blockNumber":
		return hexutil.Uint64(len(n.blocks) - 1), nil
	case "eth_gasPrice":
		return hexutil.Uint64(evmNodeBaseFee + evmNodeTip), nil
	case "eth_maxPriorityFeePerGas":
		return hexutil.Uint64(evmNodeTip), nil
	case "eth_estimateGas":
		return hexutil.Uint64(evmNodeGas), nil
	case "eth_getCode":
		return "0x", nil
	case "eth_getLogs":
		return []any{}, nil
	case "eth_getBalance", "eth_getTransactionCount":
		accounts := n.pending
		if text(1) != "pending" {
			block, err := n.block(params[1])
			if err != nil {
				return nil, err
			}
			accounts = block.accounts
		}
		account := accounts[common.HexToAddress(text(0))]
		if method == "eth_getBalance" {
			return (*hexutil.Big)(account.held()), nil
		}
		return hexutil.Uint64(account.nonce), nil
	case "eth_sendRawTransaction":
		wire, err := hexutil.Decode(text(0))
		transaction := new(types.Transaction)
		if err == nil {
			err = transaction.UnmarshalBinary(wire)
		}
		if err == nil {
			err = n.send(transaction)
		}
		if err != nil {
			n.refused = append(n.refused, err.Error())
			return nil, err
		}
		return transaction.Hash(), nil
	case "eth_getTransactionByHash", "eth_getTransactionReceipt":
		hash := common.HexToHash(text(0))
		for _, block := range n.blocks {
			for index, transaction := range block.transactions {
				if transaction.Hash() == hash && method == "eth_getTransactionReceipt" {
					return block.receipts()[index], nil
				} else if transaction.Hash() == hash {
					return n.render(transaction, block.header, index), nil
				}
			}
		}
		for _, transaction := range n.open {
			if transaction.Hash() == hash && method == "eth_getTransactionByHash" {
				return n.render(transaction, nil, 0), nil
			}
		}
		return nil, nil
	case "eth_getBlockByNumber", "eth_getBlockByHash", "eth_getBlockReceipts", "debug_traceBlockByNumber":
		block, err := n.block(params[0])
		if err != nil {
			return nil, nil //nolint:nilerr // A node answers null for a block it does not hold.
		}
		switch method {
		case "eth_getBlockReceipts":
			return block.receipts(), nil
		case "debug_traceBlockByNumber":
			traces := []any{}
			for _, transaction := range block.transactions {
				sender, _ := types.Sender(n.signer, transaction)
				traces = append(traces, map[string]any{"txHash": transaction.Hash(), "result": map[string]any{
					"type": "CALL", "from": sender, "to": transaction.To(), "value": (*hexutil.Big)(transaction.Value())}})
			}
			return traces, nil
		}
		return n.renderBlock(block), nil
	}
	return nil, errors.New("the method " + method + " does not exist/is not available")
}

// A height, a tag, a hash or an EIP-1898 object.
func (n *evmLedgerNode) block(raw json.RawMessage) (evmNodeBlock, error) {
	var text string
	var selector struct {
		BlockHash string `json:"blockHash"`
	}
	if json.Unmarshal(raw, &text) != nil {
		_ = json.Unmarshal(raw, &selector)
		text = selector.BlockHash
	}
	if len(text) == 66 {
		for _, block := range n.blocks {
			if block.header.Hash() == common.HexToHash(text) {
				return block, nil
			}
		}
		return evmNodeBlock{}, errors.New("header not found")
	}
	height, err := hexutil.DecodeUint64(text)
	if err != nil {
		height = uint64(len(n.blocks) - 1)
	}
	if height >= uint64(len(n.blocks)) {
		return evmNodeBlock{}, errors.New("header not found")
	}
	return n.blocks[height], nil
}

func (b evmNodeBlock) receipts() []*types.Receipt {
	receipts := []*types.Receipt{}
	for index, transaction := range b.transactions {
		receipts = append(receipts, &types.Receipt{
			Type: transaction.Type(), Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{},
			CumulativeGasUsed: uint64(index+1) * evmNodeGas, GasUsed: evmNodeGas, EffectiveGasPrice: evmNodePrice(transaction),
			TxHash: transaction.Hash(), BlockHash: b.header.Hash(), BlockNumber: b.header.Number, TransactionIndex: uint(index),
		})
	}
	return receipts
}

func evmNodeFields(value any) map[string]any {
	encoded, err := json.Marshal(value)
	fields := map[string]any{}
	if err == nil {
		err = json.Unmarshal(encoded, &fields)
	}
	if err != nil {
		panic(err)
	}
	return fields
}

func (n *evmLedgerNode) render(transaction *types.Transaction, header *types.Header, index int) map[string]any {
	fields := evmNodeFields(transaction)
	fields["from"], _ = types.Sender(n.signer, transaction)
	if header != nil {
		fields["blockHash"], fields["blockNumber"] = header.Hash(), (*hexutil.Big)(header.Number)
		fields["transactionIndex"], fields["gasPrice"] = hexutil.Uint64(index), (*hexutil.Big)(evmNodePrice(transaction))
	}
	return fields
}

func (n *evmLedgerNode) renderBlock(block evmNodeBlock) map[string]any {
	fields, transactions := evmNodeFields(block.header), []any{}
	for index, transaction := range block.transactions {
		transactions = append(transactions, n.render(transaction, block.header, index))
	}
	fields["transactions"], fields["uncles"] = transactions, []any{}
	return fields
}

// A network the environment alone adds. With no fee limits it only receives: the deposit is credited, nothing moves
// and a payout is refused, each with its reason. With the limits set and a restart the same deposit is swept and the
// payout sent, and the ledger moves exactly what the blocks did.
func TestANetworkAddedByItsSettingsReceivesThenSweepsAndPays(t *testing.T) {
	owner := testutil.NewPostgresDB(t)
	db := runtimeRoleDB(t, owner)
	node := newEVMLedgerNode(t, addedChainID)
	network := addEVMNetwork(t, addedChainID, node.url, nil)
	a := &sweepAcceptance{db: owner, node: node, network: network}
	start := func() *evmChain {
		t.Helper()
		chain, err := provisionEVMChain(t, db, "", map[string]string{"EVM_OUTBOUND_ENABLED": "true",
			"EVM_MAX_REORG_DEPTH": "4"})
		if err != nil {
			t.Fatalf("start the network: %v, left out %v", err, chain.NetworkFailures())
		}
		t.Cleanup(func() { _ = chain.Close() })
		a.chain, a.store = chain, publicAPIStore(t, db, []Chain{chain})
		return chain
	}
	const outside = "0x742d35Cc6634C0532925a3b844Bc454e4438f44e"
	payout := func(state string) error {
		t.Helper()
		return admitWithdrawal(t, a.store, admissionChain{name: "evm-added"}, nativeAssetID(network), outside, state)
	}

	chain := start()
	testutil.NextVersionOfThePolicy(t, owner, network, 2)
	deposit := a.address(t)
	a.round(t)
	node.pay(t, deposit, evmWei(3_000))
	for range 6 {
		a.round(t)
	}
	a.requireLedgerIsTheChain(t)
	if moves := a.moves(t); len(moves) != 0 {
		t.Fatalf("a network with no fee limits moved money: %v", moves)
	}
	if skipped := chain.SkippedSweeps(); len(skipped) != 1 || !strings.Contains(skipped[0], "network eip155:80002: no fee "+
		"policy: it pays and sweeps nothing until its fee limits are set on its network page and the api restarts") {
		t.Fatalf("the network that only receives says %q, want the fee limits it needs", skipped)
	}
	if err := payout("unpriced"); !errors.Is(err, repositories.ErrWithdrawalsOff) {
		t.Fatalf("a payout with no fee limits = %v, want payouts off", err)
	}

	for name, value := range addedFeeLimits {
		t.Setenv("EVM_80002_"+name, value)
	}
	enterEVMNativeSweepPolicy(t, owner, network)
	start()
	a.until(t, "sweep:confirmed")
	if err := payout("priced"); err != nil {
		t.Fatalf("a payout with the fee limits set: %v", err)
	}
	a.until(t, "sweep:confirmed", "payout:confirmed")
	if len(node.refused) > 0 {
		t.Fatalf("the node refused transactions: %v", node.refused)
	}
	if held := node.balance(outside, ""); held.Cmp(evmWei(1_000)) != 0 {
		t.Fatalf("the payout's destination holds %s wei, want 1 coin, once", held)
	}
	// A payout posts from its own row, not from the block's effects, so only the sweep is listed.
	a.requireSettled(t, map[string]string{strings.ToLower(deposit): "deposit", strings.ToLower(evmTestTreasury.Hex()): "treasury"},
		"sweep deposit native -0.000000000000231", "sweep deposit native -2.9999999999995464",
		"sweep treasury native 2.9999999999995464")
}
