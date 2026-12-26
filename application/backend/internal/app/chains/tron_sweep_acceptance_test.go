package chains

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"
)

const (
	tronUSDT = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	// Mainnet's prices in sun: a byte of bandwidth, a unit of energy, a transfer that creates its recipient.
	tronNodeBandwidth, tronNodeEnergy, tronNodeActivation = 1_000, 100, 1_100_000
)

var (
	tronCustomerKey, _ = crypto.ToECDSA(common.LeftPadBytes([]byte{7}, 32))
	tronCustomer       = tronKeyAddress(tronCustomerKey)
)

func tronKeyAddress(key *ecdsa.PrivateKey) []byte {
	return append([]byte{0x41}, crypto.PubkeyToAddress(key.PublicKey).Bytes()...)
}

// A java-tron whose blocks hold what was broadcast to it, and whose accounts and USDT hold what those blocks moved.
type tronLedgerNode struct {
	tronCompositionNode
	mu   sync.Mutex
	usdt map[string]int64
	open []*core.Transaction
	// How far past the wall clock the next blocks are stamped.
	ahead time.Duration
	// Why each refused broadcast was refused.
	refused []string
}

func newTronLedgerNode(t *testing.T) (*tronLedgerNode, string) {
	t.Helper()
	first := tronNodeAt(t, tronruntime.NileReference)
	node := &tronLedgerNode{usdt: map[string]int64{string(tronCustomer): 1_000_000_000_000}}
	node.blocks, node.head = first.blocks, first.head
	node.accounts = map[string]*core.Account{
		string(tronCustomer): {Address: tronCustomer, Balance: 1_000_000_000_000, CreateTime: 1}}
	node.infos = map[int64][]*core.TransactionInfo{}
	for range 9 {
		node.mine()
	}
	// The scanner's prefetch may outlive its task, so every answer waits for the block being closed.
	return node, serveTronNode(t, node, grpc.UnaryInterceptor(func(
		ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
	) (any, error) {
		node.mu.Lock()
		defer node.mu.Unlock()
		return handler(ctx, request)
	}))
}

func tronRaw(address string) []byte {
	decoded, err := tronaddress.NewTronAddressFromBase58(address)
	if err != nil {
		panic(err)
	}
	return decoded.Bytes()
}

func (n *tronLedgerNode) balance(address, token string) *big.Int {
	n.mu.Lock()
	defer n.mu.Unlock()
	if token != "" {
		return big.NewInt(n.usdt[string(tronRaw(address))])
	}
	return big.NewInt(n.accounts[string(tronRaw(address))].GetBalance())
}

// A customer's payment from outside the install, in the next block: units of token, or sun when it is "".
func (n *tronLedgerNode) pay(t *testing.T, destination, token string, amount int64) {
	t.Helper()
	var body proto.Message = &core.TransferContract{
		OwnerAddress: tronCustomer, ToAddress: tronRaw(destination), Amount: amount}
	kind := core.Transaction_Contract_TransferContract
	if token != "" {
		data, err := tronoutbound.TRC20TransferData(destination, big.NewInt(amount))
		if err != nil {
			t.Fatal(err)
		}
		body = &core.TriggerSmartContract{OwnerAddress: tronCustomer, ContractAddress: tronRaw(token), Data: data}
		kind = core.Transaction_Contract_TriggerSmartContract
	}
	parameter, err := anypb.New(body)
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sign(t, tronCustomerKey, &core.TransactionRaw{FeeLimit: 100_000_000, Timestamp: n.head,
		Contract: []*core.Transaction_Contract{{Type: kind, Parameter: parameter}}})
}

// Into the next block, signed by key: java-tron takes any key the owner's permissions name.
func (n *tronLedgerNode) sign(t *testing.T, key *ecdsa.PrivateKey, raw *core.TransactionRaw) {
	t.Helper()
	transaction := &core.Transaction{RawData: raw}
	signature, err := crypto.Sign(tronNodeID(transaction), key)
	if err != nil {
		t.Fatal(err)
	}
	transaction.Signature = [][]byte{signature}
	n.open = append(n.open, transaction)
}

func (n *tronLedgerNode) mine() {
	n.mu.Lock()
	defer n.mu.Unlock()
	parent, number := n.blocks[n.head], n.head+1
	id := make([]byte, 32)
	binary.BigEndian.PutUint64(id[24:], uint64(number))
	block := &api.BlockExtention{Blockid: id, BlockHeader: tronHeader(number, parent.Blockid)}
	block.BlockHeader.RawData.Timestamp += n.ahead.Milliseconds()
	for _, transaction := range n.open {
		info, refusal := n.run(transaction, parent.BlockHeader.RawData.Timestamp)
		if refusal != "" {
			n.refused = append(n.refused, refusal)
			continue
		}
		transaction.Ret = []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}}
		block.Transactions = append(block.Transactions, &api.TransactionExtention{Transaction: transaction, Txid: info.Id})
		n.infos[number] = append(n.infos[number], info)
		block.BlockHeader.RawData.TxTrieRoot = info.Id
	}
	n.open, n.head, n.blocks[number] = nil, number, block
}

// Runs the transaction: created is when an account it opens was created, as java-tron stamps it, and zero only checks
// that it can run. Every fee is burnt: no account has bandwidth or energy of its own.
func (n *tronLedgerNode) run(transaction *core.Transaction, created int64) (*core.TransactionInfo, string) {
	contract := transaction.RawData.Contract[0]
	info := &core.TransactionInfo{Id: tronNodeID(transaction), Fee: int64(proto.Size(transaction)+64) * tronNodeBandwidth,
		Receipt: &core.ResourceReceipt{Result: core.Transaction_Result_SUCCESS}}
	if contract.Type == core.Transaction_Contract_TransferContract {
		var transfer core.TransferContract
		_ = contract.Parameter.UnmarshalTo(&transfer)
		owner, receiver := n.accounts[string(transfer.OwnerAddress)], n.accounts[string(transfer.ToAddress)]
		if receiver == nil {
			info.Fee, receiver = tronNodeActivation, &core.Account{Address: transfer.ToAddress, CreateTime: created}
		}
		if owner.GetBalance() < transfer.Amount+info.Fee {
			return nil, "Validate TransferContract error, balance is not sufficient."
		}
		if created != 0 {
			owner.Balance -= transfer.Amount + info.Fee
			receiver.Balance += transfer.Amount
			n.accounts[string(transfer.ToAddress)] = receiver
		}
		return info, ""
	}
	var trigger core.TriggerSmartContract
	_ = contract.Parameter.UnmarshalTo(&trigger)
	answer, owner := n.transfer(&trigger), n.accounts[string(trigger.OwnerAddress)]
	energy := answer.EnergyUsed * tronNodeEnergy
	info.Fee, info.Log = info.Fee+energy, answer.Logs
	if answer.Result.Message != nil || energy > transaction.RawData.FeeLimit || owner.GetBalance() < info.Fee {
		return nil, "a TRC-20 transfer that reverts or runs out of energy"
	}
	if created != 0 {
		amount := new(big.Int).SetBytes(trigger.Data[36:]).Int64()
		owner.Balance -= info.Fee
		n.usdt[string(trigger.OwnerAddress)] -= amount
		n.usdt["\x41"+string(trigger.Data[16:36])] += amount
	}
	return info, ""
}

func tronNodeID(transaction *core.Transaction) []byte {
	raw, _ := proto.Marshal(transaction.RawData)
	id := sha256.Sum256(raw)
	return id[:]
}

// transfer(address,uint256) run at the head: a holder costs half a new one's energy, and an overdrawn one reverts.
func (n *tronLedgerNode) transfer(call *core.TriggerSmartContract) *api.TransactionExtention {
	amount, energy := new(big.Int).SetBytes(call.Data[36:]), int64(130_285)
	if n.usdt["\x41"+string(call.Data[16:36])] > 0 {
		energy = 64_285
	}
	answer := &api.TransactionExtention{Result: &api.Return{Result: true}, EnergyUsed: energy,
		Transaction: &core.Transaction{Ret: []*core.Transaction_Result{{}}}}
	if amount.Cmp(big.NewInt(n.usdt[string(call.OwnerAddress)])) > 0 {
		answer.Result.Message = []byte("REVERT opcode executed")
		return answer
	}
	answer.ConstantResult = [][]byte{common.LeftPadBytes([]byte{1}, 32)}
	answer.Logs = []*core.TransactionInfo_Log{{Address: call.ContractAddress[1:], Data: call.Data[36:], Topics: [][]byte{
		common.FromHex(chaintron.TRC20TransferTopic), common.LeftPadBytes(call.OwnerAddress[1:], 32), call.Data[4:36]}}}
	return answer
}

func (n *tronLedgerNode) TriggerConstantContract(
	_ context.Context, call *core.TriggerSmartContract,
) (*api.TransactionExtention, error) {
	if len(call.Data) == 68 {
		return n.transfer(call), nil
	}
	// balanceOf(address).
	held := big.NewInt(n.usdt["\x41"+string(call.Data[16:36])])
	return &api.TransactionExtention{Result: &api.Return{Result: true},
		ConstantResult: [][]byte{common.LeftPadBytes(held.Bytes(), 32)}}, nil
}

// Signed by its owner's key, or refused.
func (n *tronLedgerNode) BroadcastTransaction(_ context.Context, transaction *core.Transaction) (*api.Return, error) {
	var owner interface{ GetOwnerAddress() []byte }
	if message, err := transaction.RawData.Contract[0].Parameter.UnmarshalNew(); err == nil {
		owner, _ = message.(interface{ GetOwnerAddress() []byte })
	}
	key, err := crypto.Ecrecover(tronNodeID(transaction), transaction.Signature[0])
	if err != nil || owner == nil ||
		!bytes.Equal(owner.GetOwnerAddress(), append([]byte{0x41}, crypto.Keccak256(key[1:])[12:]...)) {
		n.refused = append(n.refused, "Validate signature error")
		return &api.Return{Code: api.Return_SIGERROR}, nil
	}
	if _, refusal := n.run(transaction, 0); refusal != "" {
		n.refused = append(n.refused, refusal)
		return &api.Return{Code: api.Return_CONTRACT_VALIDATE_ERROR, Message: []byte(refusal)}, nil
	}
	n.open = append(n.open, transaction)
	return &api.Return{Result: true}, nil
}

func (n *tronLedgerNode) GetContractInfo(context.Context, *api.BytesMessage) (*core.SmartContractDataWrapper, error) {
	return &core.SmartContractDataWrapper{SmartContract: &core.SmartContract{}}, nil
}

func (n *tronLedgerNode) GetChainParameters(context.Context, *api.EmptyMessage) (*core.ChainParameters, error) {
	return &core.ChainParameters{ChainParameter: []*core.ChainParameters_ChainParameter{
		{Key: "getTransactionFee", Value: tronNodeBandwidth}, {Key: "getEnergyFee", Value: tronNodeEnergy},
		{Key: "getCreateNewAccountFeeInSystemContract", Value: 1_000_000},
	}}, nil
}

// On Tron, a customer's TRX is swept to the treasury, which then pays the gas of another customer's USDT: the
// planner queues the top-up and the sweep behind it, and the ledger moves exactly what the blocks did.
func TestTronDepositsReachTheTreasuryThroughItsComposedSchedule(t *testing.T) {
	t.Parallel()
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	network := chainids.GetTronBlockchainID(models.TronTestnetNile)
	testutil.SeedConfirmationPolicy(t, owner, network, 2)
	db := runtimeRoleDB(t, owner)
	node, address := newTronLedgerNode(t)
	chain, err := provisionTronChain(t, db, address, map[string]string{
		"TRON_OUTBOUND_ENABLED": "true", "TRON_RPS": "1000", "TRONSCAN_BASE_URL": emptyTronscan(t),
		"TRON_CANONICAL_MAX_REORG_DEPTH": "4",
	})
	if err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	listWhileRunning(t, db, listedToken{name: "Tron USDT", networkID: network, coin: "usdt", decimals: 6,
		standard: models.AssetStandardTronTRC20, contract: tronUSDT})
	a := &sweepAcceptance{db: owner, node: node, chain: chain, network: network, store: publicAPIStore(t, db, []Chain{chain})}
	mainWallet, err := chain.manager.GetMainWallet()
	if err != nil {
		t.Fatal(err)
	}
	treasury := mainWallet.GetAddress().String()
	a.round(t)

	trx := a.address(t)
	a.round(t)
	node.pay(t, trx, "", 500_000_000)
	a.until(t, "sweep:confirmed")
	tokens := a.address(t)
	a.round(t)
	node.pay(t, tokens, tronUSDT, 100_000_000)
	a.until(t, "sweep:confirmed", "gas_top_up:confirmed", "sweep:confirmed")
	if len(node.refused) > 0 {
		t.Fatalf("the node refused: %v", node.refused)
	}

	// The first sweep opens the treasury's account and the top-up the deposit's, 1.1 TRX each; every fee is what the
	// chain burnt, never what was held for it.
	a.requireHeld(t, treasury, "", 483_947_900)
	a.requireHeld(t, treasury, tronUSDT, 100_000_000)
	a.requireHeld(t, trx, "", 220_000)
	a.requireHeld(t, tokens, tronUSDT, 0)
	a.requireSettled(t, map[string]string{trx: "trx", tokens: "tokens", treasury: "treasury", "tron:trc20:" + tronUSDT: "usdt"},
		"gas_top_up tokens native 13.6321", "gas_top_up treasury native -1.1", "gas_top_up treasury native -13.6321",
		"sweep tokens native -13.3735", "sweep tokens usdt -100", "sweep treasury native 498.68", "sweep treasury usdt 100",
		"sweep trx native -1.1", "sweep trx native -498.68")
}
