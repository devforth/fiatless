package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"

	"fiatless/internal/app"
	chainevm "fiatless/internal/chainsync/evm"
	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/historybackfill"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
	evmwallet "fiatless/internal/wallets/evm"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

const (
	listingChainID     = 56
	listingUSDC        = "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d"
	listingDestination = "0x52908400098527886E0F7030069857D2E4169EE7"
	listingMnemonic    = "test test test test test test test test test test test junk"
	listingSecret      = "listing-merchant-secret"
)

// BSC in memory: the scanner reads its blocks, the payout lane sends to it, the test mines what was sent.
type listingChain struct {
	mu       sync.Mutex
	blocks   []*types.Block
	receipts map[common.Hash]*types.Receipt
	pool     []*types.Transaction
}

func newListingChain(height int) *listingChain {
	chain := &listingChain{receipts: make(map[common.Hash]*types.Receipt)}
	for range height + 1 {
		chain.appendBlock(nil)
	}
	return chain
}

// The typed read path never checks a trie root.
type listingHasher struct{ state crypto.KeccakState }

func (h *listingHasher) Reset() { h.state.Reset() }

func (h *listingHasher) Update(key, value []byte) error {
	h.state.Write(key)
	h.state.Write(value)
	return nil
}

func (h *listingHasher) Hash() common.Hash {
	var out common.Hash
	h.state.Read(out[:])
	return out
}

func (c *listingChain) signer() types.Signer {
	return types.LatestSignerForChainID(big.NewInt(listingChainID))
}

// One block holding txs and everything the lane sent since the last; every transfer succeeds.
func (c *listingChain) mine(txs ...*types.Transaction) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.appendBlock(append(c.pool, txs...))
	c.pool = nil
}

func (c *listingChain) appendBlock(txs []*types.Transaction) {
	number := uint64(len(c.blocks))
	header := &types.Header{
		Number: new(big.Int).SetUint64(number), GasLimit: 30_000_000, Time: 1_700_000_000 + 3*number,
		Difficulty: big.NewInt(0), Extra: []byte("listing-while-running"),
	}
	if number > 0 {
		header.ParentHash = c.blocks[number-1].Hash()
	}
	receipts := make([]*types.Receipt, len(txs))
	var used uint64
	for index, tx := range txs {
		gas, logs := uint64(21_000), []*types.Log(nil)
		if to := tx.To(); to != nil && *to == common.HexToAddress(listingUSDC) {
			from, _ := types.Sender(c.signer(), tx)
			gas = 51_000
			logs = []*types.Log{{
				Address: *to,
				Topics: []common.Hash{common.HexToHash(chainevm.ERC20TransferTopic),
					common.BytesToHash(from.Bytes()), common.BytesToHash(tx.Data()[4:36])},
				Data: tx.Data()[36:68],
			}}
		}
		used += gas
		receipts[index] = &types.Receipt{
			Type: tx.Type(), Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: used,
			GasUsed: gas, EffectiveGasPrice: tx.GasPrice(), TxHash: tx.Hash(), Logs: logs,
		}
	}
	block := types.NewBlock(header, &types.Body{Transactions: txs}, receipts, &listingHasher{crypto.NewKeccakState()})
	logIndex := uint(0)
	for index, receipt := range receipts {
		receipt.BlockHash, receipt.BlockNumber, receipt.TransactionIndex = block.Hash(), block.Number(), uint(index)
		for _, entry := range receipt.Logs {
			entry.BlockHash, entry.BlockNumber, entry.TxHash = block.Hash(), number, txs[index].Hash()
			entry.TxIndex, entry.Index = uint(index), logIndex
			logIndex++
		}
		c.receipts[txs[index].Hash()] = receipt
	}
	c.blocks = append(c.blocks, block)
}

func (c *listingChain) header(number *big.Int) (*types.Header, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if number == nil {
		return c.blocks[len(c.blocks)-1].Header(), nil
	}
	// No safe or finalized tag: the count policy needs neither.
	if number.Sign() < 0 || number.Uint64() >= uint64(len(c.blocks)) {
		return nil, ethereum.NotFound
	}
	return c.blocks[number.Uint64()].Header(), nil
}

func (c *listingChain) transaction(hash common.Hash) (*types.Transaction, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, block := range c.blocks {
		if tx := block.Transaction(hash); tx != nil {
			return tx, false, nil
		}
	}
	for _, tx := range c.pool {
		if tx.Hash() == hash {
			return tx, true, nil
		}
	}
	return nil, false, ethereum.NotFound
}

// What account sent: up to and including blockHash when set, plus the mempool when pending.
func (c *listingChain) nonce(account common.Address, blockHash *common.Hash, pending bool) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var sent uint64
	for _, block := range c.blocks {
		for _, tx := range block.Transactions() {
			if from, _ := types.Sender(c.signer(), tx); from == account {
				sent++
			}
		}
		if blockHash != nil && block.Hash() == *blockHash {
			return sent
		}
	}
	if pending {
		for _, tx := range c.pool {
			if from, _ := types.Sender(c.signer(), tx); from == account {
				sent++
			}
		}
	}
	return sent
}

// The scanner's typed node: no raw calls, so blocks and receipts are read one by one.
type listingScanNode struct{ chain *listingChain }

func (n listingScanNode) ChainID(context.Context) (*big.Int, error) {
	return big.NewInt(listingChainID), nil
}

func (n listingScanNode) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	return n.chain.header(number)
}

func (n listingScanNode) BlockByNumber(_ context.Context, number *big.Int) (*types.Block, error) {
	n.chain.mu.Lock()
	defer n.chain.mu.Unlock()
	if number == nil || number.Sign() < 0 || number.Uint64() >= uint64(len(n.chain.blocks)) {
		return nil, ethereum.NotFound
	}
	return n.chain.blocks[number.Uint64()], nil
}

func (n listingScanNode) TransactionReceipt(_ context.Context, hash common.Hash) (*types.Receipt, error) {
	n.chain.mu.Lock()
	defer n.chain.mu.Unlock()
	if receipt := n.chain.receipts[hash]; receipt != nil {
		return receipt, nil
	}
	return nil, ethereum.NotFound
}

func (n listingScanNode) TransactionByHash(_ context.Context, hash common.Hash) (*types.Transaction, bool, error) {
	return n.chain.transaction(hash)
}

// The payout lane's node: a funded treasury and a mempool the test mines.
type listingPayNode struct{ chain *listingChain }

var listingFunded = new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)

func (n listingPayNode) PendingNonceAt(_ context.Context, account common.Address) (uint64, error) {
	return n.chain.nonce(account, nil, true), nil
}

func (n listingPayNode) EstimateGas(_ context.Context, call ethereum.CallMsg) (uint64, error) {
	if len(call.Data) > 0 {
		return 60_000, nil
	}
	return 21_000, nil
}

func (n listingPayNode) SuggestGasPrice(context.Context) (*big.Int, error) {
	return big.NewInt(1e9), nil
}

func (n listingPayNode) SuggestGasTipCap(context.Context) (*big.Int, error) {
	return big.NewInt(1e9), nil
}

func (n listingPayNode) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	return n.chain.header(number)
}

func (n listingPayNode) TransactionByHash(_ context.Context, hash common.Hash) (*types.Transaction, bool, error) {
	return n.chain.transaction(hash)
}

func (n listingPayNode) SendRawTransaction(_ context.Context, wire []byte) (common.Hash, error) {
	var tx types.Transaction
	if err := tx.UnmarshalBinary(wire); err != nil {
		return common.Hash{}, err
	}
	n.chain.mu.Lock()
	defer n.chain.mu.Unlock()
	n.chain.pool = append(n.chain.pool, &tx)
	return tx.Hash(), nil
}

func (n listingPayNode) BalanceAtCanonicalHash(context.Context, common.Address, common.Hash) (*big.Int, error) {
	return new(big.Int).Set(listingFunded), nil
}

func (n listingPayNode) ERC20BalanceAtCanonicalHash(
	context.Context, common.Address, common.Address, common.Hash,
) (*big.Int, error) {
	return new(big.Int).Set(listingFunded), nil
}

func (n listingPayNode) CallContext(_ context.Context, result any, method string, args ...any) error {
	selector, ok := args[len(args)-1].(gethrpc.BlockNumberOrHash)
	if method != "eth_getTransactionCount" || len(args) != 2 || !ok || selector.BlockHash == nil {
		return fmt.Errorf("listing node does not answer %s %v", method, args)
	}
	nonce := hexutil.Uint64(n.chain.nonce(args[0].(common.Address), selector.BlockHash, false))
	*(result.(**hexutil.Uint64)) = &nonce
	return nil
}

type listingVerifier struct{}

func (listingVerifier) Name() string { return "listing_test" }

func (listingVerifier) VerifyTerminal(
	_ context.Context, request historyevm.TerminalVerificationRequest,
) (historyevm.TerminalEvidence, error) {
	return historyevm.TerminalEvidence{
		Verifier: "listing_test", Provider: request.Provider, ChainID: request.ChainID,
		IndexedThrough: request.FrozenPosition, BoundaryHash: request.FrozenBlockHash,
	}, nil
}

// An external customer's signed transfer: native when data is nil, else a call on the listed token.
func listingTransfer(t *testing.T, to common.Address, value *big.Int, data []byte) *types.Transaction {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(listingChainID)), &types.LegacyTx{
		To: &to, Value: value, Gas: 100_000, GasPrice: big.NewInt(1e9), Data: data,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func erc20Transfer(to common.Address, amount *big.Int) []byte {
	return append([]byte{0xa9, 0x05, 0x9c, 0xbb},
		append(common.LeftPadBytes(to.Bytes(), 32), common.LeftPadBytes(amount.Bytes(), 32)...)...)
}

type listingAPI struct {
	t      *testing.T
	router http.Handler
}

type listingReply struct {
	code int
	body map[string]any
	text string
}

func (api listingAPI) call(method, path, key string, body any) listingReply {
	api.t.Helper()
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	request := httptest.NewRequest(method, path, bytes.NewReader(payload))
	request.Header.Set("Authorization", "Bearer "+listingSecret)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response := httptest.NewRecorder()
	api.router.ServeHTTP(response, request)
	reply := listingReply{code: response.Code, text: response.Body.String()}
	_ = json.Unmarshal(response.Body.Bytes(), &reply.body)
	return reply
}

func (api listingAPI) payout(key string, asset uuid.UUID, amount string) listingReply {
	return api.call(http.MethodPost, "/api/v1/withdrawals", key, map[string]any{
		"source": "treasury", "asset_id": asset, "amount": amount, "fee_policy": "normal",
		"destination": map[string]any{"type": "address", "address": listingDestination},
	})
}

func (api listingAPI) wallet(key string, network, asset uuid.UUID) listingReply {
	return api.call(http.MethodPost, "/api/v1/wallets", key, map[string]any{
		"network_id": network, "external_id": key, "asset_ids": []uuid.UUID{asset},
	})
}

func (api listingAPI) withdrawable(network uuid.UUID) map[string]bool {
	api.t.Helper()
	reply := api.call(http.MethodGet, "/api/v1/assets?network_id="+network.String(), "", nil)
	if reply.code != http.StatusOK {
		api.t.Fatalf("GET /api/v1/assets = %d %s", reply.code, reply.text)
	}
	published := map[string]bool{}
	for _, raw := range reply.body["data"].([]any) {
		asset := raw.(map[string]any)
		capabilities := asset["capabilities"].(map[string]any)
		published[asset["asset_key"].(string)] = capabilities["withdraw"] == true && capabilities["deposit"] == true
	}
	return published
}

func requireAccepted(t *testing.T, what string, reply listingReply) uuid.UUID {
	t.Helper()
	if reply.code != http.StatusAccepted {
		t.Fatalf("%s = %d %s, want 202", what, reply.code, reply.text)
	}
	return uuid.MustParse(reply.body["id"].(string))
}

func taskByName(t *testing.T, bundle *evmruntime.Bundle, name string) func(context.Context) error {
	t.Helper()
	for _, task := range bundle.Tasks() {
		if task.Name == name {
			return task.Do
		}
	}
	t.Fatalf("the runtime schedules no %s", name)
	return nil
}

// The pilot finding PAYOUTS-1, end to end: BSC USDC listed with the CLI while the deployment runs.
func TestAListedTokenIsPaidAndCreditedWithoutARestart(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()
	ctx := context.Background()
	owner := testutil.NewPostgresDB(t)
	db := openRuntimeDatabase(t, owner)
	if err := constants.InitDatabaseData(ctx, repositories.NewRepositories(owner)); err != nil {
		t.Fatalf("seed built-in networks: %v", err)
	}
	network := constants.GetBSCBlockchainID(models.BSCMainnet)
	native := provisioning.DeriveCanonicalAssetID(network, "native")

	generator := wallet.NewBIP44KeyGenerator(listingMnemonic, "")
	manager := evmwallet.NewWalletManager(generator, nil, repositories.NewRepositories(db), network, utils.EthereumCoinType)
	treasury, err := manager.GetMainWallet()
	if err != nil {
		t.Fatal(err)
	}
	if err := provisioning.Seed(ctx, owner, []provisioning.Network{{
		BlockchainID: network, Namespace: "eip155", Reference: "56", NativeDecimals: 18, RequiredConfirmations: 2,
		ProvisioningReason: "listing while running", VerificationSource: "test",
		Signer: &provisioning.SignerBinding{
			Profile: "local", DerivationScheme: "bip44", CoinType: utils.EthereumCoinType,
			MainAddress: treasury.GetAddress().String(), MainDerivationPath: manager.MainDerivationPath(),
			ChangeReason: "listing while running",
		},
	}}, "listing-while-running"); err != nil {
		t.Fatalf("provision BSC: %v", err)
	}
	if err := manager.Init(); err != nil {
		t.Fatalf("initialize the BSC wallet manager: %v", err)
	}

	// As evm.go composes BSC, every part as fiatless_runtime.
	chain := newListingChain(20)
	history := historybackfill.DefaultConfig()
	history.WorkerID = "listing-while-running"
	bundle, err := evmruntime.NewBundle(ctx, db, []evmruntime.Network{{
		BlockchainID: network, ChainID: listingChainID, NodeProvider: "listing-node",
		Node: listingScanNode{chain}, History: historyevm.NoIndexer{}, TerminalVerifier: listingVerifier{},
	}}, evmruntime.Config{Owner: "listing-while-running", MaxReorgDepth: 8, History: history})
	if err != nil {
		t.Fatalf("compose the EVM runtime: %v", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision the EVM runtime: %v", err)
	}
	live := bundle.LiveRevisions()[network]
	var capabilities []repositories.RuntimeAssetCapability
	for _, standard := range []models.AssetStandard{models.AssetStandardNative, models.AssetStandardEVMERC20} {
		capabilities = append(capabilities, repositories.RuntimeAssetCapability{
			NetworkID: network, Standard: standard, AllowlistRevision: 1, LiveRevision: live,
			DepositEnabled: true, WithdrawalEnabled: true,
		})
	}
	store, err := repositories.NewExternalAPIStore(repositories.NewSQLBlockchainRepository(db),
		[]uuid.UUID{network}, map[uuid.UUID]string{network: "evm_hex"}, capabilities)
	if err != nil {
		t.Fatalf("compose the public API store: %v", err)
	}
	digest := sha256.Sum256([]byte(listingSecret))
	keys := fmt.Sprintf(`[{"id":"merchant","sha256":%q,"scopes":["ledger:read","wallets:write","withdrawals:write",
		"admin:metrics"]}]`, hex.EncodeToString(digest[:]))
	api := listingAPI{t: t, router: newRouter(&app.App{
		Config:       &config.Config{Mode: config.ModeMainnet, APIAuth: config.APIAuthConfig{KeysJSON: keys}},
		Repositories: repositories.NewRepositories(db),
	}, publicapi.NewHandler(store, config.WebhookConfig{}))}

	outboundStore, err := evmoutbound.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	lane, err := evmoutbound.NewWorkerWithConfig(outboundStore, evmoutbound.WorkerConfig{
		Owner: "listing-while-running", LeaseDuration: 2 * time.Minute, ObservationTimeout: 30 * time.Second,
		BroadcastTimeout: 30 * time.Second, RetryDelay: time.Second, ReorgDepth: 8,
	}, map[uuid.UUID]evmoutbound.Network{network: {
		Provider: "listing-node", Node: listingPayNode{chain}, Signer: treasury,
		Policy: evmoutbound.NetworkPolicy{
			GasHeadroomBPS: 12_000, BaseFeeHeadroomBPS: 20_000, SlowFeeMultiplierBPS: 10_000,
			NormalFeeMultiplierBPS: 12_500, FastFeeMultiplierBPS: 15_000, MaximumGasLimit: 500_000,
			MaximumFeePerGasAtomic: big.NewInt(200_000_000_000),
			MaximumTotalFeeAtomic:  big.NewInt(100_000_000_000_000_000),
		},
	}})
	if err != nil {
		t.Fatalf("compose the payout lane: %v", err)
	}
	allocator, err := walletallocation.NewManagerAllocator(network, "evm_hex",
		func(ctx context.Context, id uuid.UUID) (string, error) {
			created, err := manager.CreateWalletWithID(ctx, id)
			if err != nil {
				return "", err
			}
			return created.GetAddress().String(), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := walletallocation.NewRegistry(allocator)
	if err != nil {
		t.Fatal(err)
	}
	allocations, err := walletallocation.NewSQLStore(db, bundle.ActivationHook())
	if err != nil {
		t.Fatal(err)
	}
	allocation, err := walletallocation.NewWorker(allocations, registry,
		walletallocation.Config{Enabled: true, WorkerID: "listing-while-running"})
	if err != nil {
		t.Fatal(err)
	}
	scan := taskByName(t, bundle, "canonical-evm-live-"+network.String())
	confirm := taskByName(t, bundle, "canonical-evm-confirmation-"+network.String())
	tick := func(what string) {
		t.Helper()
		if err := scan(ctx); err != nil {
			t.Fatalf("live tick (%s): %v", what, err)
		}
		if err := confirm(ctx); err != nil {
			t.Fatalf("confirmation tick (%s): %v", what, err)
		}
	}
	tick("startup")

	before := requireAccepted(t, "a BNB payout before the listing", api.payout("before-listing", native, "0.5"))

	// The listing, as the CLI runs it on a live deployment.
	admitted, err := ops.AdmitAsset(ctx, db, ops.AdmitAssetRequest{
		BlockchainID: network, Standard: models.AssetStandardEVMERC20, Contract: listingUSDC, Decimals: 18,
		Describer: testutil.TokenContract{Decimals: 18}, Coin: "usdc",
		Operator: "listing@example.com", Reason: "the pilot lists BSC USDC",
	})
	if err != nil {
		t.Fatalf("admit BSC USDC: %v", err)
	}
	if _, err := ops.EnableAsset(ctx, db, ops.EnableAssetRequest{
		BlockchainID: network, ChainAssetID: admitted.ChainAssetID, Deposit: true, Withdraw: true,
		Operator: "listing@example.com", Reason: "the pilot lists BSC USDC", VerificationSource: "bscscan",
	}); err != nil {
		t.Fatalf("enable BSC USDC: %v", err)
	}
	usdc := admitted.ChainAssetID

	// Until the scanner's next tick it cannot decode USDC: the listing and the commands both say so.
	if published := api.withdrawable(network); published["native"] {
		t.Fatalf("GET /api/v1/assets advertised BNB before the scanner adopted the listing: %v", published)
	}
	if refused := api.payout("bnb-after-listing", native, "0.25"); refused.code != http.StatusUnprocessableEntity ||
		!strings.Contains(refused.text, `"code":"asset_unavailable"`) {
		t.Fatalf("a BNB payout before the scanner adopted the listing = %d %s, want 422 asset_unavailable",
			refused.code, refused.text)
	}

	tick("adopts the listing")
	if got := live(); got != admitted.Revision {
		t.Fatalf("the scanner decodes revision %d after its tick, want %d", got, admitted.Revision)
	}
	if published := api.withdrawable(network); !published["native"] || !published["evm:erc20:"+listingUSDC] {
		t.Fatalf("GET /api/v1/assets after the scanner adopted the listing = %v, want BNB and USDC", published)
	}
	// The refused request spent nothing: the merchant's retry with the same key is accepted.
	bnb := requireAccepted(t, "the BNB payout retried with its key", api.payout("bnb-after-listing", native, "0.25"))
	token := requireAccepted(t, "a USDC payout", api.payout("usdc-after-listing", usdc, "1.5"))
	bnbWallet := requireAccepted(t, "a BNB deposit wallet", api.wallet("bnb-wallet", network, native))
	usdcWallet := requireAccepted(t, "a USDC deposit wallet", api.wallet("usdc-wallet", network, usdc))

	// WithdrawalsNotLeavingTheQueue reads this series: the payouts are owed work it watches.
	scrape := api.call(http.MethodGet, "/api/v1/metrics", "", nil)
	for _, series := range []string{`fiatless_withdrawals{status="queued"} 3`, `fiatless_deposit_wallets{status="queued"} 2`} {
		if scrape.code != http.StatusOK || !strings.Contains(scrape.text, series) {
			t.Fatalf("the metrics scrape (%d) lacks %s:\n%s", scrape.code, series, scrape.text)
		}
	}

	// The allocation lane hands out both addresses; the customers pay them.
	for range 2 {
		if err := allocation.ProcessNext(ctx); err != nil {
			t.Fatalf("allocate a deposit wallet: %v", err)
		}
	}
	address := func(id uuid.UUID) common.Address {
		var row struct{ Address, Status string }
		if err := owner.Raw(`SELECT address, status FROM deposit_wallets WHERE id = ?`, id).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.Status != "active" || !common.IsHexAddress(row.Address) {
			t.Fatalf("deposit wallet %s is %s at %q, want an active address", id, row.Status, row.Address)
		}
		return common.HexToAddress(row.Address)
	}
	bnbDeposit := listingTransfer(t, address(bnbWallet), new(big.Int).Mul(big.NewInt(5), big.NewInt(1e18)), nil)
	usdcDeposit := listingTransfer(t, common.HexToAddress(listingUSDC), new(big.Int),
		erc20Transfer(address(usdcWallet), new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18))))
	chain.mine(bnbDeposit, usdcDeposit)
	tick("deposits included")
	chain.mine()
	tick("deposits confirmed")

	credited := func(what string, wallet, asset uuid.UUID, want string) {
		t.Helper()
		var row struct {
			Amount string
			Exact  bool
		}
		if err := owner.Raw(`
			SELECT COALESCE(sum(posting.amount), 0)::text AS amount, COALESCE(sum(posting.amount), 0) = ?::numeric AS exact
			  FROM project_asset_postings AS posting
			  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
			  JOIN deposit_wallets AS deposit ON deposit.wallet_id = effect.wallet_id
			 WHERE deposit.id = ? AND posting.chain_asset_id = ? AND posting.direction = 'credit'`,
			want, wallet, asset).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		if !row.Exact {
			t.Fatalf("%s is credited %s, want %s", what, row.Amount, want)
		}
	}
	credited("the USDC deposit to the new wallet", usdcWallet, usdc, "10")
	credited("the BNB deposit", bnbWallet, native, "5")
	listed := api.call(http.MethodGet, "/api/v1/transactions?wallet_id="+usdcWallet.String(), "", nil)
	if data, _ := listed.body["data"].([]any); listed.code != http.StatusOK || len(data) != 1 ||
		data[0].(map[string]any)["status"] != "confirmed" {
		t.Fatalf("GET /api/v1/transactions for the USDC wallet = %d %s, want one confirmed deposit",
			listed.code, listed.text)
	}

	// One payout in flight per treasury: each is sent, mined, confirmed and settled before the next.
	for round := 0; round < 3; round++ {
		if err := lane.ProcessNext(ctx); err != nil {
			t.Fatalf("payout round %d: %v", round, err)
		}
		chain.mine()
		tick("payout included")
		if err := lane.SettleNext(ctx); err != nil {
			t.Fatalf("link payout round %d: %v", round, err)
		}
		chain.mine()
		tick("payout confirmed")
		if err := lane.SettleNext(ctx); err != nil {
			t.Fatalf("settle payout round %d: %v", round, err)
		}
	}
	for _, payout := range []struct {
		what     string
		id       uuid.UUID
		revision int64
	}{
		{"the BNB payout created before the listing", before, 1},
		{"the BNB payout created after it", bnb, admitted.Revision},
		{"the USDC payout", token, admitted.Revision},
	} {
		var row struct {
			Status            string
			AllowlistRevision int64
			LastError         *string
		}
		if err := owner.Raw(`SELECT status, allowlist_revision, last_error FROM withdrawals WHERE id = ?`,
			payout.id).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.Status != string(models.WithdrawalStatusConfirmed) || row.AllowlistRevision != payout.revision {
			t.Fatalf("%s is %s at revision %d (last error %v), want confirmed at revision %d",
				payout.what, row.Status, row.AllowlistRevision, row.LastError, payout.revision)
		}
	}
}
