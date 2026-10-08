package pilotcorpus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// Picking reads the live node directly; only what the product itself asks reaches the corpus.

type evmToken struct {
	Symbol   string
	Contract string
	Decimals uint8
}

// The pilot's tokens; the BSC ones carry 18 decimals.
var evmTokens = map[string][]evmToken{
	"ethereum": {
		{"USDT", "0xdac17f958d2ee523a2206206994597c13d831ec7", 6},
		{"USDC", "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48", 6},
	},
	"bsc": {
		{"USDT", "0x55d398326f99059ff775485246999027b3197955", 18},
		{"USDC", "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d", 18},
	},
}

var evmChainIDs = map[string]int64{"ethereum": 1, "bsc": 56}

// Exchange hot wallets holding the native coin and both tokens; the first one funded at recording time is used.
var evmHolderCandidates = map[string][]string{
	"ethereum": {
		"0x28c6c06298d514db089934071355e5743bf21d60",
		"0xf977814e90da44bfa03b6295a0616a897441acec",
		"0xdfd5293d8e347dfe59e90efd55b2956a1343963d",
	},
	"bsc": {
		"0x8894e0a0c962cb723c1976a4421c95949be2d4e3",
		"0xf977814e90da44bfa03b6295a0616a897441acec",
		"0xe2fc31f816a9b94326492132018c3aecc4a93ae1",
	},
}

// An address no key is known for, so it never moved anything; recording checks it still holds nothing.
var evmFreshAddress = strings.ToLower(common.BytesToAddress(
	crypto.Keccak256([]byte("fiatless pilot corpus: a fresh address"))[12:]).Hex())

var erc20TransferSelector = []byte{0xa9, 0x05, 0x9c, 0xbb}

func token(chain, symbol string) evmToken {
	for _, candidate := range evmTokens[chain] {
		if candidate.Symbol == symbol {
			return candidate
		}
	}
	panic("no pilot token " + chain + " " + symbol)
}

type liveEVM struct{ client *gethrpc.Client }

func dialLiveEVM(chain string) (*liveEVM, error) {
	client, err := gethrpc.DialHTTP(evmEndpoints[chain])
	if err != nil {
		return nil, err
	}
	return &liveEVM{client: client}, nil
}

func (l *liveEVM) call(result any, method string, args ...any) error {
	for attempt := 1; ; attempt++ {
		time.Sleep(recordPause)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := l.client.CallContext(ctx, result, method, args...)
		cancel()
		var refused gethrpc.HTTPError
		if attempt == loadRefusalAttempts || !errors.As(err, &refused) || !refusedForLoad(refused.StatusCode) {
			return err
		}
		time.Sleep(2 * time.Second)
	}
}

func (l *liveEVM) balance(account string, block uint64) (*big.Int, error) {
	var balance hexutil.Big
	err := l.call(&balance, "eth_getBalance", account, hexutil.EncodeUint64(block))
	return balance.ToInt(), err
}

func (l *liveEVM) tokenBalance(contract, account string, block uint64) (*big.Int, error) {
	var out hexutil.Bytes
	data := append(crypto.Keccak256([]byte("balanceOf(address)"))[:4], common.LeftPadBytes(common.FromHex(account), 32)...)
	err := l.call(&out, "eth_call", map[string]any{"to": contract, "input": hexutil.Bytes(data)}, hexutil.EncodeUint64(block))
	if err == nil && len(out) != 32 {
		err = fmt.Errorf("balanceOf returned %d bytes", len(out))
	}
	return new(big.Int).SetBytes(out), err
}

// Only the fields the oracle reads, parsed apart from the product's own decoding.
type liveBlock struct {
	Number       hexutil.Uint64 `json:"number"`
	Hash         common.Hash    `json:"hash"`
	Miner        common.Address `json:"miner"`
	Transactions []struct {
		Hash  common.Hash     `json:"hash"`
		Type  hexutil.Uint64  `json:"type"`
		From  common.Address  `json:"from"`
		To    *common.Address `json:"to"`
		Value hexutil.Big     `json:"value"`
		Input hexutil.Bytes   `json:"input"`
	} `json:"transactions"`
}

type liveReceipt struct {
	Status            hexutil.Uint64 `json:"status"`
	GasUsed           hexutil.Uint64 `json:"gasUsed"`
	EffectiveGasPrice hexutil.Big    `json:"effectiveGasPrice"`
	Logs              []struct {
		Address common.Address `json:"address"`
		Topics  []common.Hash  `json:"topics"`
		Data    hexutil.Bytes  `json:"data"`
	} `json:"logs"`
}

// A transfer the oracle can check against the chain's state: its parties took part in nothing else in the block.
type evmTransfer struct {
	Kind   string `json:"kind"`
	Block  uint64 `json:"block"`
	Tx     string `json:"tx"`
	From   string `json:"from"`
	To     string `json:"to"`
	Token  string `json:"token,omitempty"`
	Amount string `json:"amount"`
	Fee    string `json:"fee"`
}

var evmTransferKinds = []string{"native", "USDT", "USDC", "reverted"}

// Near the head, so the state before and after each block is still on a full node when the test reads it.
func pickEVMTransfers(chain string) ([]evmTransfer, error) {
	live, err := dialLiveEVM(chain)
	if err != nil {
		return nil, err
	}
	var head hexutil.Uint64
	if err := live.call(&head, "eth_blockNumber"); err != nil {
		return nil, err
	}
	picked := map[string]evmTransfer{}
	for position := uint64(head) - 2; position > uint64(head)-40 && len(picked) < len(evmTransferKinds); position-- {
		var block liveBlock
		if err := live.call(&block, "eth_getBlockByNumber", hexutil.EncodeUint64(position), true); err != nil {
			return nil, err
		}
		var receipts []liveReceipt
		if err := live.call(&receipts, "eth_getBlockReceipts", block.Hash); err != nil {
			return nil, err
		}
		if len(receipts) != len(block.Transactions) {
			return nil, fmt.Errorf("block %d: %d receipts for %d transactions", position, len(receipts), len(block.Transactions))
		}
		mentions := addressMentions(block, receipts)
		for index := range block.Transactions {
			transfer, ok := classifyEVMTransfer(chain, block, receipts, index)
			if !ok || picked[transfer.Kind].Tx != "" ||
				mentions[transfer.From] != 1 || (transfer.Kind != "reverted" && mentions[transfer.To] != 1) {
				continue
			}
			if agrees, err := stateAgrees(live, transfer); err != nil {
				return nil, err
			} else if agrees {
				picked[transfer.Kind] = transfer
			}
		}
	}
	transfers := make([]evmTransfer, 0, len(evmTransferKinds))
	var missing []string
	for _, kind := range evmTransferKinds {
		if picked[kind].Tx == "" {
			missing = append(missing, kind)
		}
		transfers = append(transfers, picked[kind])
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("no clean %s transfer in the last 40 blocks", strings.Join(missing, ", "))
	}
	return transfers, nil
}

// How many transactions of the block name each address: as sender, recipient, or an indexed log address.
func addressMentions(block liveBlock, receipts []liveReceipt) map[string]int {
	mentions := map[string]int{}
	for index, transaction := range block.Transactions {
		named := map[string]bool{hexAddress(transaction.From): true}
		if transaction.To != nil {
			named[hexAddress(*transaction.To)] = true
		}
		for _, log := range receipts[index].Logs {
			for _, topic := range log.Topics {
				if bytes.Equal(topic[:12], make([]byte, 12)) {
					named[hexAddress(common.BytesToAddress(topic[12:]))] = true
				}
			}
		}
		for address := range named {
			mentions[address]++
		}
	}
	return mentions
}

func classifyEVMTransfer(chain string, block liveBlock, receipts []liveReceipt, index int) (evmTransfer, bool) {
	transaction, receipt := block.Transactions[index], receipts[index]
	if transaction.Type > 2 || transaction.To == nil || *transaction.To == transaction.From {
		return evmTransfer{}, false
	}
	transfer := evmTransfer{
		Block: uint64(block.Number), Tx: strings.ToLower(transaction.Hash.Hex()),
		From: hexAddress(transaction.From), To: hexAddress(*transaction.To),
		Amount: transaction.Value.ToInt().String(),
		Fee:    new(big.Int).Mul(new(big.Int).SetUint64(uint64(receipt.GasUsed)), receipt.EffectiveGasPrice.ToInt()).String(),
	}
	switch {
	case receipt.Status == 0:
		transfer.Kind = "reverted"
		return transfer, true
	case receipt.Status != 1:
		return evmTransfer{}, false
	case len(transaction.Input) == 0 && transaction.Value.ToInt().Sign() > 0:
		transfer.Kind = "native"
		return transfer, true
	}
	for _, candidate := range evmTokens[chain] {
		input := transaction.Input
		if transfer.To != candidate.Contract || transaction.Value.ToInt().Sign() != 0 || len(input) != 68 ||
			!bytes.Equal(input[:4], erc20TransferSelector) || !bytes.Equal(input[4:16], make([]byte, 12)) ||
			len(receipt.Logs) != 1 {
			continue
		}
		amount := new(big.Int).SetBytes(input[36:68])
		recipient := hexAddress(common.BytesToAddress(input[16:36]))
		if amount.Sign() == 0 || recipient == transfer.From {
			return evmTransfer{}, false
		}
		transfer.Kind, transfer.Token, transfer.To, transfer.Amount = candidate.Symbol, candidate.Contract, recipient, amount.String()
		return transfer, true
	}
	return evmTransfer{}, false
}

// The block moved exactly the transfer's amount and fee between its parties, as the chain's own state shows.
func stateAgrees(live *liveEVM, transfer evmTransfer) (bool, error) {
	amount, _ := new(big.Int).SetString(transfer.Amount, 10)
	fee, _ := new(big.Int).SetString(transfer.Fee, 10)
	delta := func(read func(uint64) (*big.Int, error)) (*big.Int, error) {
		before, err := read(transfer.Block - 1)
		if err != nil {
			return nil, err
		}
		after, err := read(transfer.Block)
		if err != nil {
			return nil, err
		}
		return new(big.Int).Sub(after, before), nil
	}
	native := func(account string) func(uint64) (*big.Int, error) {
		return func(block uint64) (*big.Int, error) { return live.balance(account, block) }
	}
	tokens := func(account string) func(uint64) (*big.Int, error) {
		return func(block uint64) (*big.Int, error) { return live.tokenBalance(transfer.Token, account, block) }
	}
	senderNative, err := delta(native(transfer.From))
	if err != nil {
		return false, err
	}
	switch transfer.Kind {
	case "reverted":
		return senderNative.Cmp(new(big.Int).Neg(fee)) == 0, nil
	case "native":
		recipient, err := delta(native(transfer.To))
		if err != nil {
			return false, err
		}
		paid := new(big.Int).Add(amount, fee)
		return senderNative.Cmp(paid.Neg(paid)) == 0 && recipient.Cmp(amount) == 0, nil
	}
	sender, err := delta(tokens(transfer.From))
	if err != nil {
		return false, err
	}
	recipient, err := delta(tokens(transfer.To))
	if err != nil {
		return false, err
	}
	return senderNative.Cmp(new(big.Int).Neg(fee)) == 0 && sender.Cmp(new(big.Int).Neg(amount)) == 0 &&
		recipient.Cmp(amount) == 0, nil
}

// A contract's call that sent native value to a plain account, which took part in nothing else in the block.
type evmInternalTransfer struct {
	Block  uint64 `json:"block"`
	Tx     string `json:"tx"`
	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
}

type liveCallFrame struct {
	Type  string          `json:"type"`
	From  common.Address  `json:"from"`
	To    common.Address  `json:"to"`
	Value *hexutil.Big    `json:"value"`
	Error string          `json:"error"`
	Calls []liveCallFrame `json:"calls"`
}

// Every frame below the root, and whether it or an ancestor reverted.
func walkCalls(frames []liveCallFrame, reverted bool, visit func(liveCallFrame, bool)) {
	for _, frame := range frames {
		visit(frame, reverted || frame.Error != "")
		walkCalls(frame.Calls, reverted || frame.Error != "", visit)
	}
}

// On the traced node, near the head, so the state before and after the block is still there.
func pickInternalTransfer(chain string) (evmInternalTransfer, error) {
	live, err := dialLiveEVM(chain + "-traced")
	if err != nil {
		return evmInternalTransfer{}, err
	}
	var head hexutil.Uint64
	if err := live.call(&head, "eth_blockNumber"); err != nil {
		return evmInternalTransfer{}, err
	}
	for position := uint64(head) - 2; position > uint64(head)-40; position-- {
		var block liveBlock
		if err := live.call(&block, "eth_getBlockByNumber", hexutil.EncodeUint64(position), true); err != nil {
			return evmInternalTransfer{}, err
		}
		var receipts []liveReceipt
		if err := live.call(&receipts, "eth_getBlockReceipts", block.Hash); err != nil {
			return evmInternalTransfer{}, err
		}
		var traces []struct {
			Result liveCallFrame `json:"result"`
		}
		if err := live.call(&traces, "debug_traceBlockByNumber", hexutil.EncodeUint64(position),
			map[string]any{"tracer": "callTracer"}); err != nil {
			return evmInternalTransfer{}, err
		}
		// A balancer's backend that lags answers null: the next block, then.
		if block.Hash == (common.Hash{}) || len(receipts) != len(block.Transactions) || len(traces) != len(block.Transactions) {
			continue
		}
		mentions := addressMentions(block, receipts)
		paid := map[string]int{}
		var candidates []evmInternalTransfer
		for index, trace := range traces {
			walkCalls(trace.Result.Calls, false, func(frame liveCallFrame, reverted bool) {
				if frame.Value == nil || frame.Value.ToInt().Sign() == 0 {
					return
				}
				paid[hexAddress(frame.To)]++
				if frame.Type == "CALL" && !reverted && receipts[index].Status == 1 {
					candidates = append(candidates, evmInternalTransfer{
						Block: position, Tx: strings.ToLower(block.Transactions[index].Hash.Hex()),
						From: hexAddress(frame.From), To: hexAddress(frame.To), Amount: frame.Value.ToInt().String(),
					})
				}
			})
		}
		for _, candidate := range candidates {
			if paid[candidate.To] != 1 || mentions[candidate.To] > 1 || candidate.To == hexAddress(block.Miner) {
				continue
			}
			var code hexutil.Bytes
			if err := live.call(&code, "eth_getCode", candidate.To, hexutil.EncodeUint64(position)); err != nil {
				return evmInternalTransfer{}, err
			}
			if len(code) != 0 {
				continue
			}
			before, err := live.balance(candidate.To, position-1)
			if err != nil {
				return evmInternalTransfer{}, err
			}
			after, err := live.balance(candidate.To, position)
			if err != nil {
				return evmInternalTransfer{}, err
			}
			if amount, _ := new(big.Int).SetString(candidate.Amount, 10); new(big.Int).Sub(after, before).Cmp(amount) == 0 {
				return candidate, nil
			}
		}
	}
	return evmInternalTransfer{}, errors.New("no clean contract-sent native transfer in the last 40 blocks")
}

type evmHolder struct {
	Holder string `json:"holder"`
	Fresh  string `json:"fresh"`
	// The canonical block the sweep's simulations name.
	Block uint64 `json:"block"`
	Hash  string `json:"hash"`
}

// A funded externally owned holder of both tokens, and a fresh address that still holds and sent nothing.
func pickEVMHolder(chain string) (evmHolder, error) {
	live, err := dialLiveEVM(chain)
	if err != nil {
		return evmHolder{}, err
	}
	var head struct {
		Number hexutil.Uint64 `json:"number"`
		Hash   common.Hash    `json:"hash"`
	}
	if err := live.call(&head, "eth_getBlockByNumber", "latest", false); err != nil {
		return evmHolder{}, err
	}
	block := uint64(head.Number)
	var fresh struct {
		nonce hexutil.Uint64
		code  hexutil.Bytes
	}
	if err := live.call(&fresh.nonce, "eth_getTransactionCount", evmFreshAddress, hexutil.EncodeUint64(block)); err != nil {
		return evmHolder{}, err
	}
	if err := live.call(&fresh.code, "eth_getCode", evmFreshAddress, hexutil.EncodeUint64(block)); err != nil {
		return evmHolder{}, err
	}
	if fresh.nonce != 0 || len(fresh.code) != 0 {
		return evmHolder{}, fmt.Errorf("the fresh address %s has nonce %d and %d bytes of code", evmFreshAddress, fresh.nonce, len(fresh.code))
	}
	for _, candidate := range evmHolderCandidates[chain] {
		var code hexutil.Bytes
		if err := live.call(&code, "eth_getCode", candidate, hexutil.EncodeUint64(block)); err != nil {
			return evmHolder{}, err
		}
		native, err := live.balance(candidate, block)
		if err != nil || len(code) != 0 || native.Cmp(big.NewInt(1e16)) < 0 {
			continue
		}
		funded := true
		for _, token := range evmTokens[chain] {
			held, err := live.tokenBalance(token.Contract, candidate, block)
			unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(token.Decimals)), nil)
			funded = funded && err == nil && held.Cmp(new(big.Int).Mul(unit, big.NewInt(1000))) >= 0
		}
		if funded {
			return evmHolder{Holder: candidate, Fresh: evmFreshAddress, Block: block, Hash: strings.ToLower(head.Hash.Hex())}, nil
		}
	}
	return evmHolder{}, errors.New("no candidate holder is funded with the native coin and both tokens")
}

func hexAddress(address common.Address) string { return strings.ToLower(address.Hex()) }
