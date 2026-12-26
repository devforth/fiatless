package chains

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	binarycodec "github.com/Peersyst/xrpl-go/binary-codec"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"
)

// A rippled whose validated ledgers hold the payments sent to it, and whose accounts hold what those ledgers moved.
type xrplLedgerNode struct {
	mu   sync.Mutex
	url  string
	head uint64
	// Every account's state after each ledger, so a past ledger answers as it stood.
	states map[uint64]map[string]xrplNodeAccount
	bodies map[uint64][]map[string]any
	open   []map[string]any
	// Why each refused submission was refused, by result code.
	refused []string
}

type xrplNodeAccount struct{ drops, sequence int64 }

const (
	xrplCustomer        = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	xrplNodeBaseReserve = 1_000_000
	xrplNodeFirstLedger = 1000
)

func newXRPLLedgerNode(t *testing.T) *xrplLedgerNode {
	t.Helper()
	node := &xrplLedgerNode{head: xrplNodeFirstLedger, bodies: map[uint64][]map[string]any{},
		states: map[uint64]map[string]xrplNodeAccount{
			xrplNodeFirstLedger: {xrplCustomer: {drops: 100_000_000_000, sequence: 1}},
		}}
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	node.url = server.URL
	return node
}

// A customer's payment from outside the install, in the next ledger.
func (n *xrplLedgerNode) pay(destination string, drops int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.open = append(n.open, map[string]any{
		"TransactionType": "Payment", "Account": xrplCustomer, "Destination": destination,
		"Amount": strconv.FormatInt(drops, 10), "Fee": "10",
		"Sequence": n.states[n.head][xrplCustomer].sequence, "hash": fmt.Sprintf("%064X", 0xC000+len(n.open)+int(n.head)),
	})
}

func (n *xrplLedgerNode) balance(address, _ string) *big.Int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return big.NewInt(n.states[n.head][address].drops)
}

func (n *xrplLedgerNode) mine() {
	n.mu.Lock()
	defer n.mu.Unlock()
	state, index := maps.Clone(n.states[n.head]), n.head+1
	for position, payment := range n.open {
		from, to := payment["Account"].(string), payment["Destination"].(string)
		amount, _ := strconv.ParseInt(payment["Amount"].(string), 10, 64)
		fee, _ := strconv.ParseInt(payment["Fee"].(string), 10, 64)
		sender, before := state[from], state[from].drops
		sender.drops, sender.sequence = before-amount-fee, sender.sequence+1
		state[from] = sender
		nodes := []any{map[string]any{"ModifiedNode": map[string]any{"LedgerEntryType": "AccountRoot",
			"FinalFields":    map[string]any{"Account": from, "Balance": strconv.FormatInt(sender.drops, 10)},
			"PreviousFields": map[string]any{"Balance": strconv.FormatInt(before, 10)}}}}
		receiver, funded := state[to]
		if funded {
			nodes = append(nodes, map[string]any{"ModifiedNode": map[string]any{"LedgerEntryType": "AccountRoot",
				"FinalFields":    map[string]any{"Account": to, "Balance": strconv.FormatInt(receiver.drops+amount, 10)},
				"PreviousFields": map[string]any{"Balance": strconv.FormatInt(receiver.drops, 10)}}})
		} else {
			// An account starts at the sequence of the ledger that created it.
			receiver.sequence = int64(index)
			nodes = append(nodes, map[string]any{"CreatedNode": map[string]any{"LedgerEntryType": "AccountRoot",
				"NewFields": map[string]any{"Account": to, "Balance": strconv.FormatInt(amount, 10)}}})
		}
		receiver.drops += amount
		state[to] = receiver
		entry := maps.Clone(payment)
		entry["metaData"] = map[string]any{"TransactionIndex": position, "TransactionResult": "tesSUCCESS",
			"AffectedNodes": nodes}
		n.bodies[index] = append(n.bodies[index], entry)
	}
	n.open, n.head, n.states[index] = nil, index, state
}

// The submitted blob's result, and the payment it queues for the next ledger once its account can send it now.
func (n *xrplLedgerNode) submit(blob string) (string, string) {
	raw, _ := hex.DecodeString(blob)
	payment, err := binarycodec.Decode(strings.ToUpper(blob))
	if err != nil {
		return "temMALFORMED", ""
	}
	hash, _ := xrploutbound.HashSignedBlob(raw)
	unsigned := maps.Clone(payment)
	delete(unsigned, "TxnSignature")
	delete(unsigned, "SigningPubKey")
	from, to := payment["Account"].(string), payment["Destination"].(string)
	amount, _ := strconv.ParseInt(payment["Amount"].(string), 10, 64)
	fee, _ := strconv.ParseInt(payment["Fee"].(string), 10, 64)
	state := n.states[n.head]
	_, funded := state[to]
	switch {
	case xrploutbound.VerifySignedPayment(raw, unsigned) != nil:
		return "tefBAD_AUTH", hash
	case fmt.Sprint(payment["Sequence"]) != strconv.FormatInt(state[from].sequence, 10):
		return "tefPAST_SEQ", hash
	case state[from].drops-amount-fee < xrplNodeBaseReserve:
		return "tecUNFUNDED_PAYMENT", hash
	case !funded && amount < xrplNodeBaseReserve:
		return "tecNO_DST_INSUF_XRP", hash
	}
	payment["hash"] = hash
	n.open = append(n.open, payment)
	return "tesSUCCESS", hash
}

func (n *xrplLedgerNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Method string           `json:"method"`
		Params []map[string]any `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	params := map[string]any{}
	if len(request.Params) == 1 {
		params = request.Params[0]
	}
	n.mu.Lock()
	result := n.answer(request.Method, params)
	n.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
}

func (n *xrplLedgerNode) answer(method string, params map[string]any) map[string]any {
	index := n.head
	if asked, ok := params["ledger_index"].(float64); ok {
		index = uint64(asked)
	}
	account, _ := params["account"].(string)
	switch method {
	case "server_info":
		return map[string]any{"status": "success", "info": map[string]any{"build_version": "2.6.0", "network_id": 1}}
	case "server_state":
		return map[string]any{"status": "success", "state": map[string]any{"load_base": 256, "load_factor": 256,
			"validated_ledger": map[string]any{"base_fee": 10, "reserve_base": xrplNodeBaseReserve, "reserve_inc": 200_000}}}
	case "simulate":
		return map[string]any{"status": "success", "engine_result": "tesSUCCESS"}
	case "submit":
		code, hash := n.submit(params["tx_blob"].(string))
		if code != "tesSUCCESS" {
			n.refused = append(n.refused, code)
		}
		return map[string]any{"status": "success", "engine_result": code, "tx_json": map[string]any{"hash": hash}}
	case "account_tx":
		// The payments of the account in the ledgers asked for, oldest first.
		from, to := uint64(params["ledger_index_min"].(float64)), uint64(params["ledger_index_max"].(float64))
		listed := []any{}
		for ledger := from; ledger <= min(to, n.head); ledger++ {
			for _, entry := range n.bodies[ledger] {
				if entry["Account"] == account || entry["Destination"] == account {
					listed = append(listed, map[string]any{"ledger_index": ledger})
				}
			}
		}
		return map[string]any{"status": "success", "transactions": listed, "ledger_index_min": from, "ledger_index_max": to}
	}
	state, held := n.states[index]
	if !held {
		return map[string]any{"status": "error", "error": "lgrNotFound"}
	}
	if method == "account_info" {
		found, ok := state[account]
		if !ok {
			return map[string]any{"status": "error", "error": "actNotFound", "validated": true, "ledger_index": index}
		}
		return map[string]any{"status": "success", "validated": true, "ledger_index": index, "account_data": map[string]any{
			"Account": account, "Balance": strconv.FormatInt(found.drops, 10), "Sequence": found.sequence, "OwnerCount": 0,
			"Flags": 0,
		}}
	}
	tree, listed := strings.Repeat("0", 64), []any{}
	if len(n.bodies[index]) > 0 {
		tree = fmt.Sprintf("%064X", 0xB000+index)
	}
	for _, entry := range n.bodies[index] {
		if params["transactions"] == true {
			listed = append(listed, entry)
		}
	}
	hash := fmt.Sprintf("%064X", index)
	return map[string]any{"status": "success", "validated": true, "ledger_hash": hash, "ledger_index": index,
		"ledger": map[string]any{
			"ledger_hash": hash, "ledger_index": strconv.FormatUint(index, 10), "parent_hash": fmt.Sprintf("%064X", index-1),
			"closed": true, "close_time": time.Now().Unix() - xrplRippleEpochOffset, "transaction_hash": tree,
			"transactions": listed,
		}}
}

// On XRPL, a customer's 100 XRP is credited, the planner sweeps all of it above the account's reserve, the
// deposit's own account pays the fee, and the ledger moves exactly what the ledgers did.
func TestAnXRPLDepositReachesTheTreasuryThroughItsComposedSchedule(t *testing.T) {
	t.Parallel()
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	db := runtimeRoleDB(t, owner)
	node := newXRPLLedgerNode(t)
	chain := provisionedXRPLChain(t, db, node.url, map[string]string{"XRPL_RPS": "1000"})
	network := chainids.GetXRPLBlockchainID(models.XRPLTestnet)
	a := &sweepAcceptance{db: owner, node: node, chain: chain, network: network, store: publicAPIStore(t, db, []Chain{chain})}
	treasury := chain.reserveTreasury(t, owner, network)

	deposit := a.address(t)
	a.round(t)
	node.pay(deposit, 100_000_000)
	a.until(t, "sweep:confirmed")
	if len(node.refused) > 0 {
		t.Fatalf("the node refused submissions: %v", node.refused)
	}

	a.requireHeld(t, treasury, "", 98_999_980)
	a.requireHeld(t, deposit, "", xrplNodeBaseReserve)
	a.requireSettled(t, map[string]string{deposit: "deposit", treasury: "treasury"},
		"sweep deposit native -0.00002", "sweep deposit native -98.99998", "sweep treasury native 98.99998")
}
