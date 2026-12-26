package chains

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A composed chain whose node can serve one transaction so that no release reads it.
type skipAcceptance struct {
	*sweepAcceptance
	// The treasury's address, one outside the install, and the listed token's contract.
	treasury, stranger, token string
	// One native coin, atomic: what every payout here asks for.
	unit int64
	// An outsider's payment in the next block, atomic; token "" is the native coin.
	pay func(address, token string, amount int64)
	// The treasury's payment in the next block, signed with its key outside the install.
	byHand func(address string, amount int64)
	// The head block's last transaction as a node that no release reads serves it, with hide spoiled of who signed it
	// too; mend serves it whole again.
	spoil func(hide string) (block, transaction string, mend func())
	// Blocks until nothing signed before them can still land.
	expire func()
}

// A treasury that can pay, and a customer's deposit in the next block, not swept yet.
func newTronSkip(t *testing.T) (*skipAcceptance, *tronLedgerNode) {
	t.Helper()
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	network := chainids.GetTronBlockchainID(models.TronTestnetNile)
	testutil.SeedConfirmationPolicy(t, owner, network, 2)
	db := runtimeRoleDB(t, owner)
	node, address := newTronLedgerNode(t)
	chain, err := provisionTronChain(t, db, address, map[string]string{"TRON_OUTBOUND_ENABLED": "true",
		"TRON_RPS": "1000", "TRONSCAN_BASE_URL": tronscanOf(t, nil), "TRON_CANONICAL_MAX_REORG_DEPTH": "4"})
	if err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	listWhileRunning(t, db, listedToken{name: "Tron USDT", networkID: network, coin: "usdt", decimals: 6,
		standard: models.AssetStandardTronTRC20, contract: tronUSDT})
	mainWallet, err := chain.manager.GetMainWallet()
	if err != nil {
		t.Fatal(err)
	}
	a := &skipAcceptance{sweepAcceptance: &sweepAcceptance{db: owner, node: node, chain: chain, network: network,
		store: publicAPIStore(t, db, []Chain{chain})}, treasury: mainWallet.GetAddress().String(),
		stranger: "TJRabPrwbZy45sbavfcjinPJC18kjpRTv8", token: tronUSDT, unit: 1_000_000,
		pay: func(address, token string, amount int64) { node.pay(t, address, token, amount) }}
	a.spoil = func(hide string) (string, string, func()) { return node.spoil(t, a.treasury, hide) }
	a.byHand = func(address string, amount int64) {
		node.byHand(t, mainWallet.GetPrivateKey(), a.treasury, address, amount)
	}
	a.expire = func() {
		node.ahead = 10 * time.Minute
		// The database's clock passes the expiry with the chain's.
		testutil.WithTriggersDisabled(t, owner, "signed_transaction_intents", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE signed_transaction_intents SET tron_expiration = tron_expiration - interval '10 minutes',
				signed_at = signed_at - interval '10 minutes', created_at = created_at - interval '10 minutes'`)
		})
	}
	a.round(t)
	deposit := a.address(t)
	a.round(t)
	a.pay(deposit, "", 500_000_000)
	return a, node
}

func newSolanaSkip(t *testing.T) *skipAcceptance {
	t.Helper()
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	network := chainids.GetSolanaBlockchainID(models.SolanaDevnet)
	testutil.SeedConfirmationPolicy(t, owner, network, 2)
	db := runtimeRoleDB(t, owner)
	node := newSolanaLedgerNode(t)
	chain, err := provisionSolanaChain(t, db, node.url, map[string]string{"SOLANA_RPS": "1000",
		"SOLANA_OUTBOUND_ENABLED": "true"})
	if err != nil {
		t.Fatalf("provision testnet Solana: %v", err)
	}
	listWhileRunning(t, db, listedToken{name: "Solana USDC", networkID: network, coin: "usdc", decimals: 6,
		standard: models.AssetStandardSolanaSPL, contract: splListingMint, tokenProgram: solana.TokenProgramID.String()})
	mainWallet, err := chain.manager.GetMainWallet()
	if err != nil {
		t.Fatal(err)
	}
	a := &skipAcceptance{sweepAcceptance: &sweepAcceptance{db: owner, node: node, chain: chain, network: network,
		store: publicAPIStore(t, db, []Chain{chain})}, treasury: mainWallet.GetAddress().String(),
		stranger: solana.NewWallet().PublicKey().String(), token: splListingMint, unit: 1_000_000_000,
		pay:   func(address, token string, amount int64) { node.pay(t, address, token, uint64(amount)) },
		spoil: func(hide string) (string, string, func()) { return node.spoil(t, hide) }}
	a.byHand = func(address string, amount int64) {
		customer := node.customer
		node.customer = solana.PrivateKey(*mainWallet.GetPrivateKey())
		node.pay(t, address, "", uint64(amount))
		node.customer = customer
	}
	a.expire = func() {
		for range 200 {
			node.mine()
		}
	}
	a.round(t)
	a.pay(a.treasury, "", 100_000_000)
	a.uncounted = 100_000_000
	deposit := a.address(t)
	a.round(t)
	a.pay(deposit, "", 5*a.unit)
	return a
}

// A payment of the treasury's in the next block, signed by key: its own, or one it gave the right to.
func (n *tronLedgerNode) byHand(t *testing.T, key *ecdsa.PrivateKey, treasury, address string, amount int64) {
	t.Helper()
	parameter, err := anypb.New(&core.TransferContract{OwnerAddress: tronRaw(treasury), ToAddress: tronRaw(address),
		Amount: amount})
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sign(t, key, &core.TransactionRaw{Timestamp: time.Now().UnixMilli(), Contract: []*core.Transaction_Contract{{
		Type: core.Transaction_Contract_TransferContract, Parameter: parameter}}})
}

func (n *tronLedgerNode) spoil(t *testing.T, treasury, hide string) (string, string, func()) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	block := n.blocks[n.head]
	if len(block.Transactions) == 0 {
		t.Fatalf("block %d carries nothing to make unreadable", n.head)
	}
	entry := block.Transactions[len(block.Transactions)-1]
	whole := entry.Transaction
	broken := proto.Clone(whole).(*core.Transaction)
	parameter, endOfNoGroup := broken.RawData.Contract[0].Parameter, []byte{0xc4, 0x06}
	parameter.Value = append(parameter.Value, endOfNoGroup...)
	switch hide {
	case "":
	case "a post-quantum signature":
		// Transaction.pq_auth_sig, which this release's java-tron does not have.
		broken.Signature = nil
		broken.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 6, protowire.BytesType), []byte("falcon")))
	case "a signature only java recovers":
		// s past the curve's order.
		past := new(big.Int).Add(big.NewInt(12345), crypto.S256().Params().N).FillBytes(make([]byte, 32))
		copy(broken.Signature[0][32:], past)
	case "one signature of two":
		broken.Signature = append(broken.Signature, make([]byte, 65))
	case "the owner":
		parameter.Value = append(endOfNoGroup, parameter.Value...)
	case "the owner, naming a stranger first":
		parameter.Value = slices.Concat(protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), tronCustomer),
			endOfNoGroup, parameter.Value)
	case "the owner, naming the treasury first":
		parameter.Value = slices.Concat(protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), tronRaw(treasury)),
			endOfNoGroup, parameter.Value)
	case "the contract's type":
		broken.RawData.Contract[0] = &core.Transaction_Contract{Type: 60, Parameter: whole.RawData.Contract[0].Parameter}
	default:
		t.Fatalf("no way to hide %q", hide)
	}
	entry.Transaction = broken
	return hex.EncodeToString(block.Blockid), hex.EncodeToString(entry.Txid), func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		entry.Transaction = whole
	}
}

func (n *solanaLedgerNode) spoil(t *testing.T, hide string) (string, string, func()) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	entries := n.blocks[n.head]
	if len(entries) == 0 {
		t.Fatalf("block %d carries nothing to make unreadable", n.head)
	}
	entry := entries[len(entries)-1]
	whole := entry.rendered["transaction"].(map[string]any)
	var keys []any
	for _, key := range whole["accountKeys"].([]any) {
		keys = append(keys, maps.Clone(key.(map[string]any)))
	}
	keys[len(keys)-1].(map[string]any)["pubkey"] = "not-a-key"
	for index, rendered := range keys {
		key := rendered.(map[string]any)
		switch hide {
		case "":
		case "the signer's key":
			if index == 0 {
				key["pubkey"] = "nor-is-this"
			}
		case "the marks":
			delete(key, "signer")
		case "the marks' type":
			key["signer"] = fmt.Sprint(key["signer"])
		case "the marks' place":
			key["signer"] = index == 1
		case "the keys' shape":
			keys[index] = key["pubkey"]
		default:
			t.Fatalf("no way to hide %q", hide)
		}
	}
	entry.rendered["transaction"] = map[string]any{"signatures": whole["signatures"], "accountKeys": keys}
	return solanaNodeBlockhash(n.head).String(), entry.signature, func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		entry.rendered["transaction"] = whole
	}
}

// Another chain from block first on: the same transactions, each block under another hash.
func (n *tronLedgerNode) fork(first int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for number := first; number <= n.head; number++ {
		block := proto.Clone(n.blocks[number]).(*api.BlockExtention)
		block.Blockid[0]++
		block.BlockHeader.RawData.ParentHash = n.blocks[number-1].Blockid
		n.blocks[number] = block
	}
}

// Tronscan past every block that knows no transaction but the ones listed for an address: a payout's second witness.
func tronscanOf(t *testing.T, listed map[string][]any) string {
	t.Helper()
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		rows := listed[r.URL.Query().Get("address")]
		answer := map[string]any{"total": len(rows), "data": append([]any{}, rows...)}
		switch {
		case r.URL.Path == "/api/block" && r.URL.Query().Get("number") != "":
			answer = map[string]any{"data": []any{map[string]any{"number": 0,
				"hash": strings.Repeat("0", 56) + strings.TrimPrefix(tronruntime.NileReference, "0x")}}}
		case r.URL.Path == "/api/block":
			answer = map[string]any{"data": []any{map[string]any{"number": 1 << 40}}}
		case r.URL.Path == "/api/transaction-info":
			answer = map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(index.Close)
	return index.URL
}

// The scanner's answer to one run of the schedule, whatever the lanes beside it said.
func (a *skipAcceptance) live() (scanner error) {
	a.run(func(task string, err error) {
		if strings.Contains(task, "-live-") {
			scanner = err
		}
	})
	return scanner
}

// The next block's last transaction unreadable, and the scanner standing on it.
func (a *skipAcceptance) stand(t *testing.T, hide string) (block, transaction string, mend func()) {
	t.Helper()
	a.node.mine()
	block, transaction, mend = a.spoil(hide)
	a.standing(t)
	return block, transaction, mend
}

func (a *skipAcceptance) standing(t *testing.T) {
	t.Helper()
	if err := a.live(); err == nil || !strings.Contains(err.Error(), "_unreadable") {
		t.Fatalf("the scanner answered %v, want it standing on the unreadable transaction", err)
	}
}

// A person's press on the network's page; "" when it is skipped, the refusal's code when not.
func (a *skipAcceptance) skip(t *testing.T, db *gorm.DB, block, transaction string) string {
	t.Helper()
	const reason = "looked up in an explorer"
	_, err := ops.SkipUnreadable(t.Context(), db, ops.SkipUnreadableRequest{NetworkID: a.network, BlockHash: block,
		TxHash: transaction, NothingLeftOwnAddresses: true, Operator: "operator:console", Reason: reason,
		ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, a.db, "admin_console.scanners.skip_unreadable", "blockchain",
			a.network.String(), map[string]any{"reason": reason, "block": block, "transaction": transaction,
				"nothing_left_own_addresses": true})})
	if refusal, refused := errors.AsType[*ops.DoorRefusal](err); refused {
		return refusal.Code
	}
	if err != nil {
		t.Fatalf("skip %s: %v", transaction, err)
	}
	return ""
}

func (a *skipAcceptance) requireSkip(t *testing.T, block, transaction, want string) {
	t.Helper()
	if code := a.skip(t, a.db, block, transaction); code != want {
		t.Errorf("the door answered %q, want %q", code, want)
	}
}

// What the network's page lists, and whether it calls it ours; want "" lists nothing.
func (a *skipAcceptance) requirePage(t *testing.T, want string) {
	t.Helper()
	var listed string
	if err := a.db.Raw(`SELECT COALESCE(string_agg(tx_hash || ' ' || COALESCE(ours::text, 'unknown'), ','), '')
		FROM unreadable_transactions_waiting`).Scan(&listed).Error; err != nil || listed != want {
		t.Errorf("the page lists %q (%v), want %q", listed, err, want)
	}
}

// One native coin queued to the stranger.
func (a *skipAcceptance) payout(t *testing.T) {
	t.Helper()
	if _, err := a.store.CreateQueuedWithdrawal(t.Context(), repositories.CreateWithdrawalParams{
		ExternalID: testutil.NewExternalID(), AssetID: nativeAssetID(a.network), Amount: testutil.MustParseExactAmount("1"),
		DestinationAddress: a.stranger, FeePolicy: "normal", RequestedBy: "test"}); err != nil {
		t.Fatal(err)
	}
}

// Blocks until the network's next move of kind is sent, and the block that carries it unreadable.
func (a *skipAcceptance) landUnreadable(t *testing.T, kind string) (block, transaction string, mend func()) {
	t.Helper()
	for range 30 {
		a.round(t)
		if slices.Contains(a.moves(t), kind+":broadcast") {
			block, transaction, mend = a.stand(t, "")
			var carried string
			if err := a.db.Raw(`SELECT kind FROM withdrawals WHERE tx_hash = ?`, transaction).Scan(&carried).Error; err != nil ||
				carried != kind {
				t.Fatalf("the unreadable transaction is a %q (%v), want the %s", carried, err, kind)
			}
			return block, transaction, mend
		}
	}
	t.Fatalf("no %s was sent in 30 blocks: %v", kind, a.moves(t))
	return "", "", nil
}

// The door calls it ours by the id we signed alone, and by who signed it alone; with neither it is the person's word.
func (a *skipAcceptance) requireOurs(t *testing.T, block, transaction string) {
	t.Helper()
	for _, known := range []struct {
		by, forget string
		want       string
	}{
		{"both", "", ops.TransactionIsOurs},
		{"its id alone", `UPDATE unreadable_transactions SET signers = '{}'`, ops.TransactionIsOurs},
		{"its signer alone", `UPDATE signed_transaction_intents SET tx_hash = reverse(tx_hash)`, ops.TransactionIsOurs},
		{"neither", `UPDATE unreadable_transactions SET signers = '{}';
			UPDATE signed_transaction_intents SET tx_hash = reverse(tx_hash)`, ""},
	} {
		undone := errors.New("undone")
		if err := a.db.Transaction(func(tx *gorm.DB) error {
			testutil.MustExec(t, tx, `ALTER TABLE signed_transaction_intents DISABLE TRIGGER USER`)
			for statement := range strings.SplitSeq(known.forget, ";") {
				testutil.MustExec(t, tx, statement)
			}
			if code := a.skip(t, tx, block, transaction); code != known.want {
				t.Errorf("known by %s: the door answered %q, want %q", known.by, code, known.want)
			}
			return undone
		}); !errors.Is(err, undone) {
			t.Fatal(err)
		}
	}
	a.standing(t)
}

// Every kind of transaction we send, unreadable where it landed, is refused and settles once a release reads it.
func TestNothingWeSignedIsEverSkipped(t *testing.T) {
	t.Parallel()
	t.Run("tron", func(t *testing.T) {
		t.Parallel()
		a, _ := newTronSkip(t)
		a.refuseEach(t, "sweep", "payout", "gas_top_up")
	})
	t.Run("solana", func(t *testing.T) {
		t.Parallel()
		newSolanaSkip(t).refuseEach(t, "sweep", "payout")
	})
}

func (a *skipAcceptance) refuseEach(t *testing.T, kinds ...string) {
	t.Helper()
	var done []string
	for _, kind := range kinds {
		switch kind {
		case "payout":
			a.payout(t)
		case "gas_top_up":
			tokens := a.address(t)
			a.round(t)
			a.pay(tokens, a.token, 100_000_000)
		}
		block, transaction, mend := a.landUnreadable(t, kind)
		a.requireOurs(t, block, transaction)
		mend()
		if done = append(done, kind+":confirmed"); kind == "gas_top_up" {
			done = append(done, "sweep:confirmed")
		}
		a.until(t, done...)
	}
	a.requireHeld(t, a.stranger, "", a.unit)
	a.requireLedgerIsTheChain(t)
}

// A payout of ours that landed unreadable stands until a release reads it: past its expiry it is never sent again.
func TestOurOwnUnreadablePayoutIsNeverPaidTwice(t *testing.T) {
	t.Parallel()
	for family, a := range skipFamilies(t) {
		t.Run(family, func(t *testing.T) {
			t.Parallel()
			a := a(t)
			a.until(t, "sweep:confirmed")
			a.payout(t)
			block, transaction, mend := a.landUnreadable(t, "payout")
			if code := a.skip(t, a.db, block, transaction); code != ops.TransactionIsOurs {
				t.Errorf("the door answered %q, want %s", code, ops.TransactionIsOurs)
			}
			a.expire()
			for range 80 {
				a.node.mine()
				_ = a.live()
				// A send proven absent waits its retry out: no wait here hides a second one.
				testutil.MustExec(t, a.db, `UPDATE withdrawals SET next_attempt_at = now() WHERE next_attempt_at > now()`)
			}
			a.requireHeld(t, a.stranger, "", a.unit)
			mend()
			for range 80 {
				a.node.mine()
				_ = a.live()
			}
			a.until(t, "sweep:confirmed", "payout:confirmed")
			a.requireHeld(t, a.stranger, "", a.unit)
			a.requireLedgerIsTheChain(t)
		})
	}
}

func skipFamilies(t *testing.T) map[string]func(*testing.T) *skipAcceptance {
	t.Helper()
	return map[string]func(*testing.T) *skipAcceptance{
		"tron":   func(t *testing.T) *skipAcceptance { a, _ := newTronSkip(t); return a },
		"solana": newSolanaSkip,
	}
}

// The treasury pays the stranger one native coin by hand while a queued payout asks for the same; pay is the payment.
func (a *skipAcceptance) repeatByHand(t *testing.T, pay func()) {
	t.Helper()
	a.until(t, "sweep:confirmed")
	// As a Count opens it: until then nothing names what leaves the treasury by hand.
	testutil.MustExec(t, a.db, `INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
		SELECT blockchain_id, ?, next_position - 1 FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream LIKE 'live:%' ON CONFLICT DO NOTHING`, nativeAssetID(a.network), a.network)
	pay()
	a.payout(t)
}

// Nothing went out behind the refused skip, and once the payment is read the payout is held for a person.
func (a *skipAcceptance) requirePaidOnce(t *testing.T, mend func()) {
	t.Helper()
	for range 8 {
		a.node.mine()
		_ = a.live()
	}
	a.requireHeld(t, a.stranger, "", a.unit)
	mend()
	for range 8 {
		a.round(t)
	}
	// Held for a person: the incident names the payment it repeats.
	if moves := a.moves(t); !slices.Equal(moves, []string{"sweep:confirmed", "payout:queued"}) {
		t.Errorf("the moves are %v, want the payout still queued", moves)
	}
	a.requireHeld(t, a.stranger, "", a.unit)
}

// Every way an answer can leave out who sent a transaction, by family; proof, when it proves a signer all the same.
var (
	hiddenSenders = map[string][]string{
		"tron": {"a post-quantum signature", "a signature only java recovers", "one signature of two", "the owner",
			"the owner, naming the treasury first", "the contract's type"},
		"solana": {"the signer's key", "the marks", "the marks' type", "the marks' place", "the keys' shape"},
	}
	hiddenButProven = []string{"one signature of two", "the owner", "the owner, naming the treasury first", "the contract's type"}
)

// A payment by hand with the treasury's key carries no id of ours; skipped, the queued payout it repeats would go out.
// Its signature proves it ours from the first answer that shows it on, before a person's skip or after.
func TestAPaymentByHandIsNotLeftOutOnceAnAnswerShowsItsSignature(t *testing.T) {
	t.Parallel()
	for family, a := range skipFamilies(t) {
		for _, hide := range append([]string{""}, hiddenSenders[family]...) {
			t.Run(strings.TrimSpace(family+" "+hide), func(t *testing.T) {
				t.Parallel()
				a := a(t)
				a.repeatByHand(t, func() { a.byHand(a.stranger, a.unit) })
				block, transaction, mend := a.stand(t, hide)
				if hide != "" && !slices.Contains(hiddenButProven, hide) {
					a.requirePage(t, transaction+" unknown")
					a.requireSkip(t, block, transaction, "")
					mend()
					_, _, mend = a.spoil("")
					a.standing(t)
					a.requirePage(t, transaction+" true")
					mend()
					_, _, mend = a.spoil(hide)
					a.standing(t)
				} else {
					a.requireSkip(t, block, transaction, ops.TransactionIsOurs)
				}
				a.requirePage(t, transaction+" true")
				a.requirePaidOnce(t, mend)
			})
		}
	}
}

// One transaction in two blocks of a reorg, its signature shown in one of them only: it is ours in both.
func TestAProofShownInOneBlockHoldsWhereAReorgPutsTheTransaction(t *testing.T) {
	t.Parallel()
	const hidden = "a post-quantum signature"
	stand := func(t *testing.T, hide string) (*skipAcceptance, *tronLedgerNode, string, string, func()) {
		t.Parallel()
		a, node := newTronSkip(t)
		a.repeatByHand(t, func() { a.byHand(a.stranger, a.unit) })
		block, transaction, mend := a.stand(t, hide)
		return a, node, block, transaction, mend
	}
	t.Run("a new block", func(t *testing.T) {
		a, node, _, transaction, mend := stand(t, "")
		mend()
		node.fork(node.head)
		block, _, mend := a.spoil(hidden)
		a.standing(t)
		a.requirePage(t, transaction+" true")
		a.requireSkip(t, block, transaction, ops.TransactionIsOurs)
		a.requirePaidOnce(t, mend)
	})
	t.Run("back to the block a person skipped it in", func(t *testing.T) {
		a, node, block, transaction, mend := stand(t, hidden)
		a.requireSkip(t, block, transaction, "")
		mend()
		first := node.blocks[node.head]
		node.fork(node.head)
		a.spoil("")
		a.standing(t)
		node.mu.Lock()
		node.blocks[node.head] = first
		node.mu.Unlock()
		_, _, mend = a.spoil(hidden)
		a.standing(t)
		a.requirePage(t, transaction+" true")
		a.requirePaidOnce(t, mend)
	})
}

// A key the treasury gave the right to spend signs a payment of the treasury's: nothing proves it ours, so the page
// never says that it is not.
func TestAPaymentOfTheTreasurysUnderASecondKeyIsNeverCalledAStrangers(t *testing.T) {
	t.Parallel()
	a, node := newTronSkip(t)
	second, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	a.repeatByHand(t, func() { node.byHand(t, second, a.treasury, a.stranger, a.unit) })
	_, transaction, mend := a.stand(t, "")
	for _, hide := range append([]string{"the owner, naming a stranger first"}, hiddenSenders["tron"]...) {
		a.requirePage(t, transaction+" unknown")
		mend()
		_, _, mend = a.spoil(hide)
		a.standing(t)
	}
	a.requirePage(t, transaction+" unknown")
	a.requirePaidOnce(t, mend)
}

// However a stranger writes a transaction, the scanner goes on past it once a person skips it, and the payout that
// waits behind it finishes.
func TestAStrangersTransactionIsSkippedHoweverItHidesItsSender(t *testing.T) {
	t.Parallel()
	for family, a := range skipFamilies(t) {
		t.Run(family, func(t *testing.T) {
			t.Parallel()
			a := a(t)
			a.until(t, "sweep:confirmed")
			a.payout(t)
			a.until(t, "sweep:confirmed", "payout:confirming")
			for _, hide := range hiddenSenders[family] {
				a.pay(a.stranger, "", a.unit)
				block, transaction, _ := a.stand(t, hide)
				a.requirePage(t, transaction+" unknown")
				a.requireSkip(t, block, transaction, "")
				a.round(t)
				a.requirePage(t, "")
			}
			a.until(t, "sweep:confirmed", "payout:confirmed")
			a.requireHeld(t, a.stranger, "", int64(1+len(hiddenSenders[family]))*a.unit)
			a.requireLedgerIsTheChain(t)
		})
	}
}

// A payout one block short of its count when a stranger's unreadable transaction stops the scanner: the skip lets it
// finish, once. A reorg that moves such a transaction to another block asks for it there, and for the old one no more.
func TestAPayoutBehindAStrangersUnreadableTransactionFinishesOnceItIsSkipped(t *testing.T) {
	t.Parallel()
	a, node := newTronSkip(t)
	a.until(t, "sweep:confirmed")
	a.payout(t)
	a.until(t, "sweep:confirmed", "payout:confirming")
	a.pay(a.stranger, "", 5*a.unit)
	block, transaction, _ := a.stand(t, "")
	for range 5 {
		a.node.mine()
		a.standing(t)
	}
	if moves := a.moves(t); moves[1] != "payout:confirming" {
		t.Fatalf("the payout is %s behind the block, want confirming", moves[1])
	}
	if code := a.skip(t, a.db, block, transaction); code != "" {
		t.Fatalf("the door answered %q, want it skipped", code)
	}
	for range 3 {
		a.round(t)
	}
	if moves := a.moves(t); !slices.Equal(moves, []string{"sweep:confirmed", "payout:confirmed"}) {
		t.Fatalf("the moves are %v, want the payout confirmed", moves)
	}
	a.requireHeld(t, a.stranger, "", 6*a.unit)
	a.requireLedgerIsTheChain(t)

	a.pay(a.stranger, "", 5*a.unit)
	block, transaction, _ = a.stand(t, "")
	first := node.head
	for range 2 {
		node.fork(first)
		a.node.mine()
		a.standing(t)
		a.requireSkip(t, block, transaction, ops.TransactionNotWaiting)
		moved := hex.EncodeToString(node.blocks[first].Blockid)
		a.requirePage(t, transaction+" unknown")
		a.requireSkip(t, moved, transaction, "")
		a.round(t)
	}
}

func (a *skipAcceptance) beginRecovery(t *testing.T) {
	t.Helper()
	if _, err := ops.BeginRecovery(t.Context(), a.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "op", Reason: "restore"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.SetRecoveryIndexFloor(t.Context(), a.db, ops.SetRecoveryIndexFloorRequest{
		BlockchainID: a.network, Index: 50, Operator: "op", Reason: "floor"}); err != nil {
		t.Fatal(err)
	}
}

// As if the recovery were opened ten minutes ago.
func (a *skipAcceptance) passRecoveryPoint(t *testing.T) {
	t.Helper()
	testutil.MustExec(t, a.db, `UPDATE recovery_holds SET opened_at = opened_at - interval '10 minutes',
		restored_through = restored_through - interval '10 minutes'`)
}

func acceptRecovery(t *testing.T, db *gorm.DB) error {
	t.Helper()
	_, _, err := ops.AcceptRecovery(t.Context(), db, ops.AcceptRecoveryRequest{Operator: "op", Reason: "done"})
	return err
}

// A database restored to before the skip holds no decision: the scanner stops there again, the skip is asked for
// while the recovery is open, and the recovery, which waits for the scanner, is accepted after it.
func TestARecoveryIsAcceptedOnceTheTransactionItsScannerStandsOnIsSkipped(t *testing.T) {
	t.Parallel()
	a, node := newTronSkip(t)
	a.until(t, "sweep:confirmed")
	a.pay(a.stranger, "", 5*a.unit)
	block, transaction, _ := a.stand(t, "")
	a.beginRecovery(t)
	node.ahead = 10 * time.Minute
	for range 3 {
		a.node.mine()
		a.standing(t)
	}
	a.passRecoveryPoint(t)
	if err := acceptRecovery(t, a.db); err == nil || !strings.Contains(err.Error(), "recovery_not_settled") {
		t.Fatalf("the accept while the scanner stands: %v, want recovery_not_settled", err)
	}
	if code := a.skip(t, a.db, block, transaction); code != "" {
		t.Fatalf("the door answered %q, want it skipped while the recovery is open", code)
	}
	for range 5 {
		a.node.mine()
		if err := a.live(); err != nil {
			t.Fatalf("the scanner after the skip: %v", err)
		}
	}
	if err := acceptRecovery(t, a.db); err != nil {
		t.Fatalf("the accept after the skip: %v", err)
	}
}

// What the node shows at each address, read at the scanner's last block.
func (a *skipAcceptance) readings(_ context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
	var position int64
	if err := a.db.Raw(`SELECT next_position - 1 FROM chain_sync_checkpoints WHERE blockchain_id = ?
		AND stream LIKE 'live:%'`, a.network).Scan(&position).Error; err != nil {
		return nil, err
	}
	var readings []depositrecon.Reading
	for _, wallet := range wallets {
		for _, asset := range wallet.Assets {
			token := ""
			if !asset.Native {
				token = a.token
			}
			balance, err := ledger.ExactAmountFromAtomic(a.node.balance(wallet.Address, token), *asset.Decimals)
			if err != nil {
				return nil, err
			}
			readings = append(readings, depositrecon.Reading{DepositWalletID: wallet.DepositWalletID,
				ChainAssetID: asset.ID, From: position, To: position, Balance: balance})
		}
	}
	return readings, nil
}

// Two readings a cycle apart and the block that lets them be compared; the network's incidents after it.
func (a *skipAcceptance) requireIncidents(t *testing.T, want ...string) {
	t.Helper()
	for _, age := range []string{"1 day", "2 minutes", "0"} {
		testutil.MustExec(t, a.db, `UPDATE deposit_balance_readings SET read_at = read_at - ?::interval`, age)
		if err := depositrecon.Run(t.Context(), a.db, a.network, a.readings); err != nil {
			t.Fatal(err)
		}
		a.round(t)
	}
	var rows []string
	if err := a.db.Raw(`SELECT kind || ' ' || status || ' ' || trim_scale(delta) FROM deposit_gap_incidents
		WHERE blockchain_id = ? ORDER BY detected_at`, a.network).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rows, want) {
		t.Fatalf("the network's deposit incidents are %q, want %q", rows, want)
	}
}

func (a *skipAcceptance) incident(t *testing.T, kind string) (id uuid.UUID) {
	t.Helper()
	if err := a.db.Raw(`SELECT id FROM deposit_gap_incidents WHERE blockchain_id = ? AND kind = ?`, a.network, kind).
		Row().Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A token payment to a customer inside a skipped transaction shows as a deposit gap of exactly that amount, which a
// person credits once. A release that reads the transaction later posts it: a credit that named it is taken back by
// itself, one that did not raises the alarm the reversal door settles.
func TestAPaymentInsideASkippedTransactionIsCreditedOnceAsADepositGap(t *testing.T) {
	t.Parallel()
	for name, named := range map[string]bool{"naming the transaction": true, "naming none": false} {
		t.Run("tron, "+name, func(t *testing.T) {
			t.Parallel()
			a, node := newTronSkip(t)
			a.until(t, "sweep:confirmed")
			transaction, mend := a.creditSkipped(t, named)
			first := node.head
			for ; node.infos[first] == nil || hex.EncodeToString(node.infos[first][0].Id) != transaction; first-- {
			}
			mend()
			node.fork(first)
			for range 5 {
				a.round(t)
			}
			if named {
				a.requireIncidents(t, "deposit_gap superseded 100")
			} else {
				a.requireIncidents(t, "deposit_gap credited 100", "ledger_above_chain open -100")
				if _, reversed, err := ops.ReverseGapCredit(t.Context(), a.db, ops.ReverseGapCreditRequest{
					IncidentID: a.incident(t, "ledger_above_chain"), CreditID: a.incident(t, "deposit_gap"), Amount: "100",
					Operator: "op", Reason: "the scanner reads it now"}); err != nil || !reversed {
					t.Fatalf("reverse the credit: %v %v", reversed, err)
				}
			}
			a.requireLedgerIsTheChain(t)
		})
	}
	t.Run("solana", func(t *testing.T) {
		t.Parallel()
		a := newSolanaSkip(t)
		a.until(t, "sweep:confirmed")
		a.creditSkipped(t, true)
		a.round(t)
		a.requireLedgerIsTheChain(t)
	})
}

// A customer's 100 tokens in a transaction a person skips, found and credited.
func (a *skipAcceptance) creditSkipped(t *testing.T, named bool) (transaction string, mend func()) {
	t.Helper()
	customer := a.address(t)
	a.round(t)
	a.pay(customer, a.token, 100_000_000)
	block, transaction, mend := a.stand(t, "")
	if code := a.skip(t, a.db, block, transaction); code != "" {
		t.Fatalf("the door answered %q for a stranger's payment to a customer, want it skipped", code)
	}
	a.requireIncidents(t, "deposit_gap open 100")
	const reason = "the skipped transaction paid it"
	recorded := map[string]any{"expected_delta": "100", "reason": reason, "transaction": nil}
	request := ops.CreditDepositGapRequest{ExpectedDelta: "100", Reason: reason, Operator: "operator:console"}
	if named {
		recorded["transaction"], request.TxHash = transaction, transaction
	}
	request.IncidentID = a.incident(t, "deposit_gap")
	for _, first := range []bool{true, false} {
		request.ConsoleAuditEventID = testutil.ConsoleAuditEvent(t, a.db, "admin_console.deposit_gaps.credit",
			"deposit_gap_incident", request.IncidentID.String(), recorded)
		if _, credited, err := ops.CreditDepositGap(t.Context(), a.db, request); err != nil || credited != first {
			t.Fatalf("credit the gap: %v %v, want credited %v", credited, err, first)
		}
	}
	a.requireLedgerIsTheChain(t)
	return transaction, mend
}

// The treasury's history walk stands on a transaction in a block the live scanner never read: the network's page
// names it while the scanner is healthy, and after the skip the walk completes.
func TestTheTreasurysWalkGoesOnOnceItsUnreadableTransactionIsSkipped(t *testing.T) {
	t.Parallel()
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	network := chainids.GetTronBlockchainID(models.TronTestnetNile)
	testutil.SeedConfirmationPolicy(t, owner, network, 2)
	db := runtimeRoleDB(t, owner)
	node, address := newTronLedgerNode(t)
	listed := map[string][]any{}
	chain := loadTronChain(t, db, address, map[string]string{"TRON_RPS": "1000",
		"TRONSCAN_BASE_URL": tronscanOf(t, listed), "TRON_CANONICAL_MAX_REORG_DEPTH": "4"}, config.ModeTestnet)
	mainWallet, err := chain.manager.GetMainWallet()
	if err != nil {
		t.Fatal(err)
	}
	treasury := mainWallet.GetAddress().String()
	node.pay(t, treasury, "", 7_000_000)
	node.mine()
	listed[treasury] = []any{map[string]any{"block": node.head, "timestamp": node.blocks[node.head].BlockHeader.RawData.Timestamp}}
	block, transaction, _ := node.spoil(t, treasury, "")
	for range 4 {
		node.mine()
	}
	if err := chain.Provision(t.Context()); err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	a := &skipAcceptance{sweepAcceptance: &sweepAcceptance{db: owner, node: node, chain: chain, network: network}}
	walked := func() (state string) {
		for range 4 {
			node.mine()
			if err := a.live(); err != nil {
				t.Fatalf("the live scanner: %v", err)
			}
			testutil.MustExec(t, owner, `UPDATE history_backfill_jobs SET next_attempt_at = now() WHERE next_attempt_at IS NOT NULL`)
		}
		if err := owner.Raw(`
			SELECT meta.history_sync_status || ' ' || walk.attempt_count || ' ' ||
			       COALESCE((SELECT string_agg(block_hash || ' ' || tx_hash || ' ' || COALESCE(ours::text, 'unknown'), ',')
			                   FROM unreadable_transactions_waiting), 'none')
			  FROM wallet_meta AS meta JOIN history_backfill_jobs AS walk ON walk.blockchain_id = meta.blockchain_id
			 WHERE meta.blockchain_id = ?`, network).Row().Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	if state, want := walked(), "running 0 "+block+" "+transaction+" unknown"; state != want {
		t.Fatalf("the walk is %q, want %q", state, want)
	}
	if code := a.skip(t, owner, block, transaction); code != "" {
		t.Fatalf("the door answered %q, want it skipped", code)
	}
	if state := walked(); !strings.HasPrefix(state, "completed ") || !strings.HasSuffix(state, " none") {
		t.Fatalf("the walk after the skip is %q, want it completed and nothing waiting", state)
	}
}
