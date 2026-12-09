package chains

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
	associatedtokenaccount "github.com/gagliardetto/solana-go/programs/associated-token-account"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"

	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const (
	solanaNodeFirstSlot   = 1000
	solanaNodeFee         = 5_000
	solanaNodeAccountRent = 890_880
	solanaNodeTokenRent   = 2_039_280
)

// Where the fake cluster's burnt fees go.
var solanaNodeBurnt = solana.MustPublicKeyFromBase58("1nc1nerator11111111111111111111111111111111")

// A Solana cluster whose blocks hold what was sent to it, and whose accounts hold what those blocks moved.
type solanaLedgerNode struct {
	mu       sync.Mutex
	url      string
	customer solana.PrivateKey
	head     uint64
	accounts solanaNodeAccounts
	blocks   map[uint64][]solanaNodeEntry
	open     []*solana.Transaction
	// Why each refused transaction was refused.
	refused []string
}

type solanaNodeEntry struct {
	signature string
	keys      []solana.PublicKey
	rendered  map[string]any
}

type solanaNodeAccounts struct {
	lamports map[solana.PublicKey]uint64
	tokens   map[solana.PublicKey]solanaNodeToken
}

// A token account's data, as the SPL Token program lays it out.
type solanaNodeToken struct {
	mint, owner solana.PublicKey
	amount      uint64
}

func newSolanaLedgerNode(t *testing.T) *solanaLedgerNode {
	t.Helper()
	customer, err := solana.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	mint := solana.MustPublicKeyFromBase58(splListingMint)
	held := solanaNodeTokenAddress(customer.PublicKey(), mint)
	node := &solanaLedgerNode{customer: customer, head: solanaNodeFirstSlot, blocks: map[uint64][]solanaNodeEntry{},
		accounts: solanaNodeAccounts{
			lamports: map[solana.PublicKey]uint64{customer.PublicKey(): 1_000_000_000_000, held: solanaNodeTokenRent},
			tokens:   map[solana.PublicKey]solanaNodeToken{held: {mint, customer.PublicKey(), 1_000_000_000_000}},
		}}
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	node.url = server.URL
	return node
}

func solanaNodeTokenAddress(owner, mint solana.PublicKey) solana.PublicKey {
	address, _, err := solana.FindAssociatedTokenAddress(owner, mint)
	if err != nil {
		panic(err)
	}
	return address
}

func solanaNodeBlockhash(slot uint64) solana.Hash {
	return solana.Hash(sha256.Sum256(binary.BigEndian.AppendUint64(nil, slot)))
}

func (n *solanaLedgerNode) balance(address, mint string) *big.Int {
	n.mu.Lock()
	defer n.mu.Unlock()
	owner := solana.MustPublicKeyFromBase58(address)
	if mint == "" {
		return new(big.Int).SetUint64(n.accounts.lamports[owner])
	}
	account := solanaNodeTokenAddress(owner, solana.MustPublicKeyFromBase58(mint))
	return new(big.Int).SetUint64(n.accounts.tokens[account].amount)
}

// A customer's payment from outside the install, in the next block: units of mint, or lamports when it is "". The
// customer's wallet opens the token account it pays, as every wallet does.
func (n *solanaLedgerNode) pay(t *testing.T, destination, mint string, amount uint64) {
	t.Helper()
	from, to := n.customer.PublicKey(), solana.MustPublicKeyFromBase58(destination)
	instructions := []solana.Instruction{system.NewTransferInstruction(amount, from, to).Build()}
	if mint != "" {
		key := solana.MustPublicKeyFromBase58(mint)
		instructions = []solana.Instruction{
			associatedtokenaccount.NewCreateIdempotentInstruction(from, to, key).Build(),
			token.NewTransferCheckedInstruction(amount, 6, solanaNodeTokenAddress(from, key), key,
				solanaNodeTokenAddress(to, key), from, nil).Build(),
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	transaction, err := solana.NewTransaction(instructions, solanaNodeBlockhash(n.head), solana.TransactionPayer(from))
	if err == nil {
		_, err = transaction.Sign(func(solana.PublicKey) *solana.PrivateKey { return &n.customer })
	}
	if err != nil {
		t.Fatal(err)
	}
	n.open = append(n.open, transaction)
}

func (n *solanaLedgerNode) mine() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.head++
	for _, transaction := range n.open {
		after, fee, err := n.accounts.run(transaction)
		if err != nil {
			n.refused = append(n.refused, err.Error())
			continue
		}
		keys, signatures, rendered := transaction.Message.AccountKeys, []string{}, []any{}
		for _, signature := range transaction.Signatures {
			signatures = append(signatures, signature.String())
		}
		for _, key := range keys {
			rendered = append(rendered, map[string]any{"pubkey": key.String()})
		}
		before, beforeTokens := n.accounts.rendered(keys)
		balances, tokens := after.rendered(keys)
		n.blocks[n.head] = append(n.blocks[n.head], solanaNodeEntry{signatures[0], keys, map[string]any{
			"transaction": map[string]any{"signatures": signatures, "accountKeys": rendered},
			"meta": map[string]any{"err": nil, "fee": fee, "preBalances": before, "postBalances": balances,
				"preTokenBalances": beforeTokens, "postTokenBalances": tokens},
		}})
		n.accounts = after
	}
	n.open = nil
}

func (a solanaNodeAccounts) rendered(keys []solana.PublicKey) ([]uint64, []any) {
	lamports, tokens := make([]uint64, len(keys)), []any{}
	for index, key := range keys {
		lamports[index] = a.lamports[key]
		if held, open := a.tokens[key]; open {
			tokens = append(tokens, map[string]any{"accountIndex": index, "mint": held.mint.String(),
				"owner":         held.owner.String(),
				"uiTokenAmount": map[string]any{"amount": strconv.FormatUint(held.amount, 10), "decimals": 6}})
		}
	}
	return lamports, tokens
}

// The accounts after the transaction, and its fee: a SOL transfer, a token account opened, or a token transfer, each
// refused as the runtime refuses it.
func (a solanaNodeAccounts) run(transaction *solana.Transaction) (solanaNodeAccounts, uint64, error) {
	after := solanaNodeAccounts{lamports: maps.Clone(a.lamports), tokens: maps.Clone(a.tokens)}
	keys := transaction.Message.AccountKeys
	fee := solanaNodeFee * uint64(transaction.Message.Header.NumRequiredSignatures)
	var err error
	move := func(from, to solana.PublicKey, amount uint64) {
		if after.lamports[from] < amount {
			err = errors.Join(err, fmt.Errorf("%s holds %d lamports, not %d", from, after.lamports[from], amount))
		}
		after.lamports[from] -= amount
		after.lamports[to] += amount
	}
	move(keys[0], solanaNodeBurnt, fee)
	for _, instruction := range transaction.Message.Instructions {
		account := func(index int) solana.PublicKey { return keys[instruction.Accounts[index]] }
		switch program := keys[instruction.ProgramIDIndex]; program {
		case solana.SystemProgramID:
			move(account(0), account(1), binary.LittleEndian.Uint64(instruction.Data[4:]))
		case solana.SPLAssociatedTokenAccountProgramID:
			if _, open := after.tokens[account(1)]; !open {
				move(account(0), account(1), solanaNodeTokenRent)
				after.tokens[account(1)] = solanaNodeToken{mint: account(3), owner: account(2)}
			}
		case solana.TokenProgramID:
			amount, from, to := binary.LittleEndian.Uint64(instruction.Data[1:]), after.tokens[account(0)], after.tokens[account(2)]
			if from.amount < amount || from.owner != account(3) || from.mint != account(1) || to.mint != account(1) {
				err = errors.Join(err, fmt.Errorf("%s cannot move %d of %s", account(0), amount, account(1)))
				continue
			}
			from.amount -= amount
			to.amount += amount
			after.tokens[account(0)], after.tokens[account(2)] = from, to
		default:
			err = errors.Join(err, fmt.Errorf("no program %s", program))
		}
	}
	for _, key := range keys {
		if held := after.lamports[key]; held > 0 && held < solanaNodeAccountRent {
			err = errors.Join(err, fmt.Errorf("%s would hold %d lamports, below its rent-exempt minimum", key, held))
		}
	}
	return after, fee, err
}

// Signed by every key it names, under one of the last 150 blockhashes, and one that runs; or refused.
func (n *solanaLedgerNode) send(transaction *solana.Transaction) error {
	recent := false
	for slot := n.head; slot > n.head-150 && !recent; slot-- {
		recent = transaction.Message.RecentBlockhash == solanaNodeBlockhash(slot)
	}
	_, _, err := n.accounts.run(transaction)
	if err = errors.Join(err, transaction.VerifySignatures()); !recent {
		err = errors.Join(err, errors.New("Blockhash not found"))
	}
	if err != nil {
		n.refused = append(n.refused, err.Error())
		return err
	}
	n.open = append(n.open, transaction)
	return nil
}

func (n *solanaLedgerNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Method string `json:"method"`
		ID     any    `json:"id"`
		Params []any  `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	n.mu.Lock()
	result, err := n.answer(request.Method, request.Params)
	n.mu.Unlock()
	answer := map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}
	if err != nil {
		answer = map[string]any{"jsonrpc": "2.0", "id": request.ID,
			"error": map[string]any{"code": -32002, "message": err.Error()}}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

func (n *solanaLedgerNode) answer(method string, params []any) (any, error) {
	at := func(value any) any { return map[string]any{"context": map[string]any{"slot": n.head}, "value": value} }
	text, number := "", uint64(0)
	if len(params) > 0 {
		text, _ = params[0].(string)
		if asked, ok := params[0].(float64); ok {
			number = uint64(asked)
		}
	}
	key, _ := solana.PublicKeyFromBase58(text)
	switch method {
	case "getGenesisHash":
		return solanaDevnetGenesis, nil
	case "getFirstAvailableBlock":
		return 0, nil
	case "getLatestBlockhash":
		return at(map[string]any{"blockhash": solanaNodeBlockhash(n.head), "lastValidBlockHeight": n.head + 150}), nil
	case "getMinimumBalanceForRentExemption":
		return (128 + number) * 6_960, nil
	case "getBalance":
		return at(n.accounts.lamports[key]), nil
	case "getAccountInfo":
		return at(n.accounts.info(key)), nil
	case "getTokenAccountBalance":
		return at(map[string]any{"amount": strconv.FormatUint(n.accounts.tokens[key].amount, 10), "decimals": 6}), nil
	case "getTokenAccountsByOwner":
		listed, mint := []any{}, params[1].(map[string]any)["mint"]
		for address, held := range n.accounts.tokens {
			if held.owner == key && held.mint.String() == mint {
				listed = append(listed, map[string]any{"pubkey": address, "account": n.accounts.info(address)})
			}
		}
		return at(listed), nil
	case "getSignaturesForAddress":
		// Newest first.
		listed := []any{}
		for slot := n.head; slot > solanaNodeFirstSlot; slot-- {
			for _, entry := range slices.Backward(n.blocks[slot]) {
				if slices.Contains(entry.keys, key) {
					listed = append(listed, map[string]any{"signature": entry.signature, "slot": slot, "err": nil})
				}
			}
		}
		return listed, nil
	case "simulateTransaction", "sendTransaction":
		transaction, err := solana.TransactionFromBase64(text)
		if err != nil {
			return nil, err
		}
		if method == "sendTransaction" {
			return transaction.Signatures[0], n.send(transaction)
		}
		if _, _, err := n.accounts.run(transaction); err != nil {
			n.refused = append(n.refused, err.Error())
			return at(map[string]any{"err": "AccountNotFound"}), nil
		}
		return at(map[string]any{"err": nil}), nil
	case "getBlocks":
		slots := []uint64{}
		for slot := number; slot <= min(n.head, uint64(params[1].(float64))); slot++ {
			slots = append(slots, slot)
		}
		return slots, nil
	case "getBlock":
		if number > n.head {
			return nil, fmt.Errorf("Block not available for slot %d", number)
		}
		listed := []any{}
		for _, entry := range n.blocks[number] {
			listed = append(listed, entry.rendered)
		}
		return map[string]any{"blockhash": solanaNodeBlockhash(number), "previousBlockhash": solanaNodeBlockhash(number - 1),
			"parentSlot": number - 1, "blockHeight": number, "blockTime": time.Now().Unix(), "transactions": listed}, nil
	}
	return nil, fmt.Errorf("the fake cluster has no %s", method)
}

func (a solanaNodeAccounts) info(address solana.PublicKey) any {
	lamports := a.lamports[address]
	if lamports == 0 {
		return nil
	}
	program, data := solana.SystemProgramID, []byte{}
	if held, isToken := a.tokens[address]; isToken {
		program, data = solana.TokenProgramID, make([]byte, 165)
		copy(data, held.mint[:])
		copy(data[32:], held.owner[:])
		binary.LittleEndian.PutUint64(data[64:], held.amount)
		data[108] = byte(token.Initialized)
	}
	return map[string]any{"lamports": lamports, "owner": program, "executable": false, "rentEpoch": 0, "space": len(data),
		"data": []any{base64.StdEncoding.EncodeToString(data), "base64"}}
}

// SWEEP-E2E on Solana: the treasury pays the fee of every sweep, and the rent of its own token account with the first
// sweep of a token, so each deposit arrives whole; and the ledger moves exactly what the blocks did.
func TestSolanaDepositsReachTheTreasuryThroughItsComposedSchedule(t *testing.T) {
	t.Parallel()
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	db := runtimeRoleDB(t, owner)
	node := newSolanaLedgerNode(t)
	chain, err := provisionSolanaChain(t, db, node.url, map[string]string{
		"SOLANA_RPS": "1000", "SOLANA_CANONICAL_CONFIRMATIONS": "2",
	})
	if err != nil {
		t.Fatalf("provision testnet Solana: %v", err)
	}
	network := constants.GetSolanaBlockchainID(models.SolanaDevnet)
	listWhileRunning(t, db, listedToken{name: "Solana USDC", networkID: network, coin: "usdc", decimals: 6,
		standard: models.AssetStandardSolanaSPL, contract: splListingMint, tokenProgram: solana.TokenProgramID.String()})
	a := &sweepAcceptance{db: owner, node: node, chain: chain, network: network, store: publicAPIStore(t, db, []Chain{chain})}
	mainWallet, err := chain.manager.GetMainWallet()
	if err != nil {
		t.Fatal(err)
	}
	treasury := mainWallet.GetAddress().String()
	a.round(t)

	// The operator's SOL for fees and rent: a treasury that holds none sweeps nothing.
	a.uncounted = 100_000_000
	node.pay(t, treasury, "", 100_000_000)
	sol := a.address(t, nativeAssetID(network))
	a.round(t)
	node.pay(t, sol, "", 1_000_000_000)
	a.until(t, "sweep:confirmed")
	// An address for every asset: a wallet that pays USDC there opens its token account itself.
	tokens := a.address(t)
	a.round(t)
	node.pay(t, tokens, splListingMint, 100_000_000)
	a.until(t, "sweep:confirmed", "sweep:confirmed")
	if len(node.refused) > 0 {
		t.Fatalf("the node refused: %v", node.refused)
	}
	// The deposits arrive whole: the treasury pays 10,000 lamports a sweep and, once, its USDC account's rent.
	a.requireHeld(t, treasury, "", 1_097_940_720)
	a.requireHeld(t, treasury, splListingMint, 100_000_000)
	a.requireHeld(t, sol, "", 0)
	a.requireHeld(t, tokens, splListingMint, 0)
	a.requireSettled(t, map[string]string{sol: "sol", tokens: "tokens", treasury: "treasury",
		"solana:" + solana.TokenProgramID.String() + ":" + splListingMint: "usdc"},
		"sweep sol native -1", "sweep tokens usdc -100", "sweep treasury native -0.00001", "sweep treasury native -0.00001",
		"sweep treasury native -0.00203928", "sweep treasury native 1", "sweep treasury usdc 100")
}
