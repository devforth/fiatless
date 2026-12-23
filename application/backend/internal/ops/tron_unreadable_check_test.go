package ops

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
)

const (
	nileGenesisID    = "0000000000000000d698d4192c56cb6be724a558448e2684802de4d6cd8690dc"
	mainnetGenesisID = "00000000000000001ebf88508a03865c71d452e25f4d51194196a1d22b6653dc"
	nileBlock        = "0000000004515fa042ddbc45e4a8ab7950cd7f34f9f36010db9acd50135121bb"
	// The round 19c transfer java-tron reads as 1 SUN behind a five-byte tag, and a USDT payment in the same block.
	nileUnreadable = "9c78f385a8e3d6e80624089a3e57851f3db6fde3b587e810a4e7842a0f70a140"
	nileUSDT       = "a944281dc32a9a6cdb2192371c45b90b7bd8f1f0929e1a79559f6813fcfd9d32"
	// The USDT payment's parties: the recipient appears only in hex, in a topic and in the ABI data.
	nileUSDTSender    = "TG4vytbmJBvkrcvAsqQSqa2BzPggp8iYA9"
	nileUSDTRecipient = "41" + "1280a6c4cd2fe1e6bdf938cf7cb381091916c056"
	mainnetUSDT       = "2404b5f4df1fc9b7221e3a8dbfb2aee73dfa4e2e34e9101e97d2ccf864d56e10"
)

// Base58Check of a 41-prefixed hex address.
func tronBase58(t *testing.T, hexAddress string) string {
	t.Helper()
	raw, err := hex.DecodeString(hexAddress)
	if err != nil || len(raw) != 21 || raw[0] != 0x41 {
		t.Fatalf("%s is not a 41-prefixed address", hexAddress)
	}
	return base58.CheckEncode(raw[1:], 0x41)
}

// A Tron network on the genesis reference, whose treasury is the first address and whose deposits are the rest.
func seedTronPassNetwork(t *testing.T, db *gorm.DB, reference string, addresses ...string) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Tronix', 'TRX')`,
		coinID, "trx-"+suffix)
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'unreadable pass test', 'TRX', ?)`, blockchainID, chainID, string(models.TronTestnetNile))
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: reference, NativeDecimals: 6,
		RequiredConfirmations: 1, ProvisioningReason: "unreadable pass test", VerificationSource: "test",
	}}, "unreadable-pass-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, db, metaID, blockchainID, addresses[0])
	for index, address := range addresses[1:] {
		testutil.MustExec(t, db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
			VALUES (?, ?, ?, ?, ?)`, uuid.New(), address, metaID, index+1, fmt.Sprintf("m/44'/195'/0'/0/%d", index+1))
	}
	return blockchainID
}

// A java-tron HTTP API serving recorded answers; getblockbalance refuses a hash and number it does not hold, as java-tron.
type fakeTronHTTP struct {
	genesis string
	answers map[string]map[string]string // method -> transaction id or block hash -> answer
	mu      sync.Mutex
	asked   []string
	// Mainnet refuses a query over plain http, so its key rides in the path alone.
	pathKeyOnly bool
}

func (f *fakeTronHTTP) serve(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		_ = decoder.Decode(&body)
		// A provider's key rides in the path or the query and must reach it.
		method, keyed := strings.CutPrefix(r.URL.Path, "/secret-key-path/wallet/")
		if !keyed || (!f.pathKeyOnly && r.URL.Query().Get("apikey") != "secret-key-query") {
			http.Error(w, "no key", http.StatusForbidden)
			return
		}
		f.mu.Lock()
		f.asked = append(f.asked, fmt.Sprintf("%s %v", method, body))
		f.mu.Unlock()
		switch method {
		case "getblockbynum":
			fmt.Fprintf(w, `{"blockID":%q}`, f.genesis)
		case "getblockbalance":
			key := fmt.Sprintf("%v@%v", body["hash"], body["number"])
			if answer, ok := f.answers[method][key]; ok {
				fmt.Fprint(w, answer)
				return
			}
			fmt.Fprint(w, `{"Error":"class org.tron.core.exception.ItemNotFoundException : This block does not exist"}`)
		default:
			if answer, ok := f.answers[method][fmt.Sprint(body["value"])]; ok {
				fmt.Fprint(w, answer)
				return
			}
			fmt.Fprint(w, `{}`)
		}
	}))
	t.Cleanup(server.Close)
	if f.pathKeyOnly {
		return server.URL + "/secret-key-path"
	}
	// A path and a query, as a provider key would ride: never printed.
	return server.URL + "/secret-key-path?apikey=secret-key-query"
}

func recorded(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/tron-unreadable/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Nile's TronGrid answers for block 72441760, recorded byte for byte.
func nileNode(t *testing.T) *fakeTronHTTP {
	return &fakeTronHTTP{genesis: nileGenesisID, answers: map[string]map[string]string{
		"gettransactionbyid": {
			nileUnreadable: recorded(t, "nile-9c78f385-gettransactionbyid.json"),
			nileUSDT:       recorded(t, "nile-a944281d-gettransactionbyid.json"),
		},
		"gettransactioninfobyid": {
			nileUnreadable: recorded(t, "nile-9c78f385-gettransactioninfobyid.json"),
			nileUSDT:       recorded(t, "nile-a944281d-gettransactioninfobyid.json"),
		},
		"getblockbalance": {nileBlock + "@72441760": recorded(t, "nile-72441760-getblockbalance.json")},
	}}
}

// The deployment's configured node, recording a transaction as contract in block, or failing with err.
type configuredTron struct {
	contract string
	block    int64
	err      error
}

func (c configuredTron) TronTransaction(context.Context, string) (string, int64, error) {
	return c.contract, c.block, c.err
}

func (configuredTron) Describe(context.Context, string) (tokenmeta.Description, error) {
	return tokenmeta.Description{}, errors.New("no token here")
}

// As the CLI opens it for any network.
func (c configuredTron) readers() TokenReaders {
	return func(context.Context, uuid.UUID) (tokenmeta.Describer, func(), error) { return c, func() {}, nil }
}

func (c configuredTron) open(ctx context.Context, network uuid.UUID) (TronTransactionRecorder, func(), error) {
	return configuredTronNode(c.readers())(ctx, network)
}

// What the configured node records of the two Nile transactions.
var (
	configuredUnreadable = configuredTron{contract: "TransferContract", block: 72441760}
	configuredUSDT       = configuredTron{contract: "TriggerSmartContract", block: 72441760}
)

func checkAsRuntime(t *testing.T, db *gorm.DB, request TronUnreadableCheckRequest) (TronUnreadableCheckResult, error) {
	t.Helper()
	var result TronUnreadableCheckResult
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		result, err = CheckTronUnreadable(context.Background(), runtime, request)
	})
	return result, err
}

// The command the Halted scanner page runs, its continuation lines joined, with its placeholders filled.
func runbookUnreadableCheck(t *testing.T, txID, blockHash, node string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "docs-site", "operate", "incidents",
		"halted-scanner.md"))
	if err != nil {
		t.Fatalf("read the Halted scanner page: %v", err)
	}
	_, section, _ := strings.Cut(string(raw), "\n## A Tron contract the scanner cannot read\n")
	section, _, _ = strings.Cut(section, "\n## ")
	_, line, found := strings.Cut(strings.ReplaceAll(section, "\\\n", " "), "fiatless-cli tron-unreadable-check ")
	if !found {
		t.Fatal("the runbook's unreadable-contract section runs no tron-unreadable-check")
	}
	line, _, _ = strings.Cut(line, "\n")
	line = strings.NewReplacer("<transaction id>", txID, "<block hash>", blockHash, "<node HTTP API>", node).Replace(line)
	return append([]string{"tron-unreadable-check"}, strings.Fields(line)...)
}

func TestTheUnreadableCheckPassesATransferThatNamesNoTrackedAddress(t *testing.T) {
	db := testutilDB(t)
	network := seedTronPassNetwork(t, db, "0xcd8690dc", nileUSDTSender, tronBase58(t, nileUSDTRecipient))
	node := nileNode(t)
	var out strings.Builder
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = Run(context.Background(), runtime, Dependencies{TokenReaders: configuredUnreadable.readers()}, &out,
			runbookUnreadableCheck(t, nileUnreadable, nileBlock, node.serve(t)))
	})
	output := out.String()
	if err != nil {
		t.Fatalf("a transfer between two strangers was refused: %v\n%s", err, output)
	}
	for _, want := range []string{
		"TDk9Xo9B18po7We4ZGVVBX2juegZwGrqZW  gettransactionbyid.raw_data.contract[0].parameter.value.owner_address",
		"TEKofWkJRL1sf9hfEGTtaK73yxxSAThKHH  gettransactionbyid.raw_data.contract[0].parameter.value.to_address",
		"names no address this deployment tracks", "TransferContract", "block 72441760", network.String(),
		"2 tracked address(es)", "3 balance operation(s)", nileUnreadable + "@" + nileBlock,
		"up -d --force-recreate api", "genesis block id ends 0xcd8690dc",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("the output lacks %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "secret-key") {
		t.Errorf("the output prints the node URL's path or query:\n%s", output)
	}
	for _, asked := range node.asked {
		if !strings.HasPrefix(asked, "getblockbynum") && !strings.Contains(asked, "visible:true") {
			t.Errorf("asked %s without visible:true", asked)
		}
	}
}

// The runbook's old proof compared Base58 with answers that name a TRC-20 recipient only in hex, so it passed this.
func TestTheUnreadableCheckRefusesATokenPaymentToATrackedAddress(t *testing.T) {
	db := testutilDB(t)
	recipient := tronBase58(t, nileUSDTRecipient)
	for _, name := range []string{"nile-a944281d-gettransactionbyid.json", "nile-a944281d-gettransactioninfobyid.json",
		"nile-72441760-getblockbalance.json"} {
		if strings.Contains(recorded(t, name), recipient) {
			t.Fatalf("%s names the recipient in Base58: this fixture no longer shows the hex-only case", name)
		}
	}
	seedTronPassNetwork(t, db, "0xcd8690dc", "TDk9Xo9B18po7We4ZGVVBX2juegZwGrqZW", recipient)
	result, err := checkAsRuntime(t, db, TronUnreadableCheckRequest{
		TxID: nileUSDT, BlockHash: nileBlock, NodeURL: nileNode(t).serve(t)})
	if !errors.Is(err, ErrTronPassMovesTracked) || !strings.Contains(err.Error(), recipient) ||
		!strings.Contains(err.Error(), "do not pass it") {
		t.Fatalf("a USDT payment to a tracked address: %v, want it refused naming %s", err, recipient)
	}
	var where []string
	for _, seen := range result.Seen {
		if seen.Address == recipient && seen.Tracked {
			where = append(where, seen.Where)
		}
	}
	if len(where) != 1 || !strings.Contains(where[0], "gettransactionbyid.raw_data.contract[0].parameter.value.data") {
		t.Errorf("the recipient was listed at %v, want the call data where it is first read", where)
	}
}

// Rewrites one recorded answer as JSON.
func rewriteAnswer(t *testing.T, node *fakeTronHTTP, method, key string, edit func(map[string]any)) {
	t.Helper()
	var answer map[string]any
	if err := json.Unmarshal([]byte(node.answers[method][key]), &answer); err != nil {
		t.Fatal(err)
	}
	edit(answer)
	rewritten, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	node.answers[method][key] = string(rewritten)
}

// What it prints for a token payment between strangers: each party in Base58, those named only in hex included.
func TestTheUnreadableCheckListsATokenPaymentsPartiesInBase58(t *testing.T) {
	db := testutilDB(t)
	seedTronPassNetwork(t, db, "0xcd8690dc", "TDk9Xo9B18po7We4ZGVVBX2juegZwGrqZW")
	node := nileNode(t)
	// As a node without visible:true spells an internal transfer and a log's contract.
	internal, logContract := "41"+strings.Repeat("7a", 20), strings.Repeat("6b", 20)
	rewriteAnswer(t, node, "gettransactioninfobyid", nileUSDT, func(info map[string]any) {
		info["internal_transactions"] = []any{map[string]any{"transferTo_address": internal}}
		info["log"] = append(info["log"].([]any), map[string]any{"address": logContract})
	})
	result, err := checkAsRuntime(t, db, TronUnreadableCheckRequest{
		TxID: nileUSDT, BlockHash: nileBlock, NodeURL: node.serve(t), Configured: configuredUSDT.open})
	if err != nil {
		t.Fatalf("a USDT payment between strangers: %v", err)
	}
	listed := map[string]string{}
	for _, seen := range result.Seen {
		listed[seen.Address] = seen.Where
	}
	for address, where := range map[string]string{
		nileUSDTSender:                       "gettransactionbyid.raw_data.contract[0].parameter.value.owner_address",
		"TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf": "gettransactionbyid.raw_data.contract[0].parameter.value.contract_address",
		tronBase58(t, nileUSDTRecipient):     "gettransactionbyid.raw_data.contract[0].parameter.value.data word 0",
		tronBase58(t, internal):              "gettransactioninfobyid.internal_transactions[0].transferTo_address",
		tronBase58(t, "41"+logContract):      "gettransactioninfobyid.log[1].address",
	} {
		if listed[address] != where {
			t.Errorf("%s listed at %q, want %q (all: %v)", address, listed[address], where, listed)
		}
	}
	if len(listed) != 5 {
		t.Errorf("listed %v, want the sender, the token, the recipient, the internal recipient and the log's contract",
			listed)
	}
}

// On mainnet, as for every node: plain http over a public network lets any hop rewrite the proof.
func TestTheUnreadableCheckReadsMainnetOnlyOverTLSOrAPrivateNetwork(t *testing.T) {
	if tronMainnetReference != tronruntime.MainnetReference {
		t.Fatalf("the check gates %s, the runtime calls mainnet %s", tronMainnetReference, tronruntime.MainnetReference)
	}
	for name, c := range map[string]struct {
		reference, node string
		gated           bool
	}{
		"mainnet over plain http to a public address": {"0x2b6653dc", "http://203.0.113.10:8090", true},
		"mainnet over plain http with a query":        {"0x2b6653dc", "http://10.0.3.9:8090/?apikey=k", true},
		"mainnet over https":                          {"0x2b6653dc", "https://tron-node.invalid", false},
		"Nile over plain http":                        {"0xcd8690dc", "http://tron-node.invalid:8090", false},
	} {
		t.Run(name, func(t *testing.T) {
			db := testutilDB(t)
			seedTronPassNetwork(t, db, c.reference, nileUSDTSender)
			_, err := checkAsRuntime(t, db, TronUnreadableCheckRequest{
				TxID: nileUnreadable, BlockHash: nileBlock, NodeURL: c.node})
			gated := err != nil && strings.Contains(err.Error(), "must be an https:// URL")
			if gated != c.gated || (!c.gated && !errors.Is(err, ErrTronPassUnproven)) {
				t.Fatalf("%v, want gated=%v", err, c.gated)
			}
		})
	}
}

// A node that never answers is named by its host alone: the URL's path or query may carry a provider key.
func TestTheUnreadableCheckNeverPrintsTheNodeURL(t *testing.T) {
	db := testutilDB(t)
	seedTronPassNetwork(t, db, "0xcd8690dc", nileUSDTSender)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	_, err := checkAsRuntime(t, db, TronUnreadableCheckRequest{TxID: nileUnreadable, BlockHash: nileBlock,
		NodeURL: closed.URL + "/secret-key-path?apikey=secret-key-query"})
	if !errors.Is(err, ErrTronPassUnproven) || !strings.Contains(err.Error(), "getblockbynum") ||
		strings.Contains(err.Error(), "secret-key") {
		t.Fatalf("an unreachable node: %v, want it named without its path or query", err)
	}
	// A node that sends the proof elsewhere is refused, not followed: the answers would come from another host.
	elsewhere := strings.TrimSuffix(nileNode(t).serve(t), "/secret-key-path?apikey=secret-key-query")
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)
	_, err = checkAsRuntime(t, db, TronUnreadableCheckRequest{TxID: nileUnreadable, BlockHash: nileBlock,
		NodeURL: redirecting.URL + "/secret-key-path?apikey=secret-key-query"})
	if !errors.Is(err, ErrTronPassUnproven) || !strings.Contains(err.Error(), "refused redirect") ||
		strings.Contains(err.Error(), "secret-key") {
		t.Fatalf("a redirecting node: %v, want the redirect refused without a URL", err)
	}
}

func TestTheUnreadableCheckRefusesWhenATrackedAddressPaysOrIsPaid(t *testing.T) {
	// Paid TRX inside the contract call: a node that saves no internal transactions records it in the trace alone.
	traced := tronBase58(t, "41"+"7e5f4552091a69125d5dfcb7b8c2659029395bdf")
	cases := map[string]struct {
		tx        string
		addresses []string
		want      string
	}{
		"the token's sender is the treasury": {nileUSDT, []string{nileUSDTSender},
			"gettransactionbyid.raw_data.contract[0].parameter.value.owner_address"},
		"the unreadable transfer pays a deposit address": {nileUnreadable,
			[]string{nileUSDTSender, "TEKofWkJRL1sf9hfEGTtaK73yxxSAThKHH"}, "to_address"},
		"only the balance trace names it": {nileUSDT, []string{"TDk9Xo9B18po7We4ZGVVBX2juegZwGrqZW", traced},
			"getblockbalance.transaction_balance_trace[8].operation[1].address"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			db := testutilDB(t)
			seedTronPassNetwork(t, db, "0xcd8690dc", c.addresses...)
			node := nileNode(t)
			rewriteAnswer(t, node, "getblockbalance", nileBlock+"@72441760", func(block map[string]any) {
				entry := block["transaction_balance_trace"].([]any)[8].(map[string]any)
				if entry["transaction_identifier"] != nileUSDT {
					t.Fatalf("trace entry 8 is %v", entry["transaction_identifier"])
				}
				entry["operation"] = append(entry["operation"].([]any),
					map[string]any{"operation_identifier": 1, "address": traced, "amount": 5})
			})
			_, err := checkAsRuntime(t, db, TronUnreadableCheckRequest{
				TxID: c.tx, BlockHash: nileBlock, NodeURL: node.serve(t)})
			if !errors.Is(err, ErrTronPassMovesTracked) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want it refused at %s", err, c.want)
			}
		})
	}
}

// An address packed into data off every word boundary is still found.
func TestTheUnreadableCheckFindsAnAddressPackedAnywhere(t *testing.T) {
	db := testutilDB(t)
	tracked := "41" + "7e5f4552091a69125d5dfcb7b8c2659029395bdf"
	seedTronPassNetwork(t, db, "0xcd8690dc", nileUSDTSender, tronBase58(t, tracked))
	node := nileNode(t)
	var info map[string]any
	if err := json.Unmarshal([]byte(node.answers["gettransactioninfobyid"][nileUnreadable]), &info); err != nil {
		t.Fatal(err)
	}
	info["log"] = []any{map[string]any{"address": "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf", "topics": []any{},
		"data": "AB" + strings.ToUpper(tracked[2:]) + strings.Repeat("00", 13)}}
	packed, _ := json.Marshal(info)
	node.answers["gettransactioninfobyid"][nileUnreadable] = string(packed)
	_, err := checkAsRuntime(t, db, TronUnreadableCheckRequest{
		TxID: nileUnreadable, BlockHash: nileBlock, NodeURL: node.serve(t)})
	if !errors.Is(err, ErrTronPassMovesTracked) || !strings.Contains(err.Error(), "gettransactioninfobyid.log[0].data") {
		t.Fatalf("an address packed at an odd offset: %v, want it found in the log data", err)
	}
}

func TestTheUnreadableCheckRefusesWithoutEveryAnswer(t *testing.T) {
	otherBlock := strings.Repeat("0", 8) + "04515fa0" + strings.Repeat("ab", 24)
	for name, c := range map[string]struct {
		mutate             func(*fakeTronHTTP)
		reference, tx, blk string
		want               string
	}{
		// round 22b: api.trongrid.io answered no getblockbalance for any block probed.
		"mainnet TronGrid keeps no balance trace": {func(node *fakeTronHTTP) {
			node.genesis, node.pathKeyOnly = mainnetGenesisID, true
			node.answers = map[string]map[string]string{
				"gettransactionbyid":     {mainnetUSDT: recorded(t, "mainnet-2404b5f4-gettransactionbyid.json")},
				"gettransactioninfobyid": {mainnetUSDT: recorded(t, "mainnet-2404b5f4-gettransactioninfobyid.json")},
			}
		}, "0x2b6653dc", mainnetUSDT, "00000000053cc292" + strings.Repeat("ab", 24),
			"storage.balance.history.lookup was true when it processed block 87868050"},
		"another block than the node holds it in": {nil, "0xcd8690dc", nileUnreadable, otherBlock,
			"This block does not exist"},
		"a transaction the node does not know": {nil, "0xcd8690dc", strings.Repeat("ab", 32), nileBlock,
			"gettransactionbyid gave no transaction"},
		"a node of another network": {func(node *fakeTronHTTP) { node.genesis = mainnetGenesisID }, "0xcd8690dc",
			nileUnreadable, nileBlock, `genesis block id ends "0x2b6653dc"`},
		"a trace without the transaction": {func(node *fakeTronHTTP) {
			node.answers["getblockbalance"][nileBlock+"@72441760"] = fmt.Sprintf(
				`{"block_identifier":{"hash":%q,"number":72441760},"transaction_balance_trace":[]}`, nileBlock)
		}, "0xcd8690dc", nileUnreadable, nileBlock, "has no entry for transaction"},
		"a trace of another block": {func(node *fakeTronHTTP) {
			node.answers["getblockbalance"][nileBlock+"@72441760"] = fmt.Sprintf(
				`{"block_identifier":{"hash":%q,"number":72441760},"transaction_balance_trace":[]}`, otherBlock)
		}, "0xcd8690dc", nileUnreadable, nileBlock, "does not hold the transaction in the block"},
		"an execution record without its block": {func(node *fakeTronHTTP) {
			node.answers["gettransactioninfobyid"][nileUnreadable] = fmt.Sprintf(`{"id":%q}`, nileUnreadable)
		}, "0xcd8690dc", nileUnreadable, nileBlock, "gettransactioninfobyid gave no record"},
	} {
		t.Run(name, func(t *testing.T) {
			db := testutilDB(t)
			seedTronPassNetwork(t, db, c.reference, nileUSDTSender)
			node := nileNode(t)
			if c.mutate != nil {
				c.mutate(node)
			}
			_, err := checkAsRuntime(t, db, TronUnreadableCheckRequest{TxID: c.tx, BlockHash: c.blk,
				NodeURL: node.serve(t)})
			if !errors.Is(err, ErrTronPassUnproven) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want it refused as unproven naming %q", err, c.want)
			}
			if strings.Contains(err.Error(), "secret-key") {
				t.Errorf("the refusal prints the node URL's path or query: %v", err)
			}
		})
	}
}

func TestTheUnreadableCheckRefusesATrackedAddressItCannotRead(t *testing.T) {
	db := testutilDB(t)
	seedTronPassNetwork(t, db, "0xcd8690dc", nileUSDTSender, nileUSDTRecipient)
	_, err := checkAsRuntime(t, db, TronUnreadableCheckRequest{
		TxID: nileUnreadable, BlockHash: nileBlock, NodeURL: nileNode(t).serve(t)})
	if err == nil || !strings.Contains(err.Error(), nileUSDTRecipient) {
		t.Fatalf("a tracked address stored in hex: %v, want it named", err)
	}
}

// One transaction at a size its sender chooses: logs and internal transfers to the energy limit, a block trace to
// match, against a deployment with many addresses and statistics that never saw them.
func TestTheUnreadableCheckReadsAnAttackerSizedTransaction(t *testing.T) {
	db := testutilDB(t)
	for _, table := range []string{"wallets", "wallet_meta"} {
		testutil.MustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	const tracked, logs, internals, operations = 100_000, 40_000, 40_000, 40_000
	addresses := make([]string, tracked)
	for index := range addresses {
		payload := make([]byte, 20)
		copy(payload, fmt.Sprintf("tracked-%012d", index))
		addresses[index] = base58.CheckEncode(payload, 0x41)
	}
	network := seedTronPassNetwork(t, db, "0xcd8690dc", nileUSDTSender)
	var meta string
	if err := db.Raw(`SELECT id::text FROM wallet_meta WHERE blockchain_id = ?`, network).Scan(&meta).Error; err != nil {
		t.Fatal(err)
	}
	for start := 0; start < tracked; start += 10_000 {
		testutil.MustExec(t, db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
			SELECT gen_random_uuid(), address, ?, ordinality::int + ?, 'm/44h/195h/0h/0/' || ordinality
			  FROM unnest(?::text[]) WITH ORDINALITY AS address`, meta, start, "{"+strings.Join(addresses[start:start+10_000], ",")+"}")
	}
	stranger := strings.Repeat("ab", 20)
	topic := strings.Repeat("0", 24) + stranger
	// The last log pays the last tracked address, behind everything else.
	payload, _, _ := base58.CheckDecode(addresses[tracked-1])
	last := strings.Repeat("0", 24) + hex.EncodeToString(payload)
	var info strings.Builder
	// 3 MB of data in Base58's alphabet first, which a decoder reads in quadratic time.
	fmt.Fprintf(&info, `{"id":%q,"blockNumber":72441760,"log":[{"data":%q},`, nileUnreadable,
		strings.Repeat("f", 3<<20))
	for index := range logs {
		if index > 0 {
			info.WriteByte(',')
		}
		to := topic
		if index == logs-1 {
			to = "LAST"
		}
		fmt.Fprintf(&info, `{"address":"TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf","topics":[%q,%q,%q],"data":%q}`,
			"ddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef", topic, to, strings.Repeat("0", 62)+"01")
	}
	info.WriteString(`],"internal_transactions":[`)
	for index := range internals {
		if index > 0 {
			info.WriteByte(',')
		}
		fmt.Fprintf(&info, `{"hash":%q,"caller_address":"41%s","transferTo_address":"41%s","callValueInfo":[{"callValue":1}],"note":"63616c6c"}`,
			strings.Repeat("cd", 32), stranger, stranger)
	}
	info.WriteString(`]}`)
	var trace strings.Builder
	fmt.Fprintf(&trace, `{"block_identifier":{"hash":%q,"number":72441760},"transaction_balance_trace":[{"transaction_identifier":%q,"operation":[`,
		nileBlock, nileUnreadable)
	for index := range operations {
		if index > 0 {
			trace.WriteByte(',')
		}
		fmt.Fprintf(&trace, `{"operation_identifier":%d,"address":"TDk9Xo9B18po7We4ZGVVBX2juegZwGrqZW","amount":1}`,
			index)
	}
	trace.WriteString(`]}]}`)
	previous := reanchorCallTimeout
	reanchorCallTimeout = time.Minute
	t.Cleanup(func() { reanchorCallTimeout = previous })
	for _, c := range []struct {
		last string
		want error
	}{{topic, nil}, {last, ErrTronPassMovesTracked}} {
		node := nileNode(t)
		node.answers["gettransactioninfobyid"][nileUnreadable] = strings.Replace(info.String(), "LAST", c.last, 1)
		node.answers["getblockbalance"][nileBlock+"@72441760"] = trace.String()
		started := time.Now()
		result, err := checkAsRuntime(t, db, TronUnreadableCheckRequest{
			TxID: nileUnreadable, BlockHash: nileBlock, NodeURL: node.serve(t), Configured: configuredUnreadable.open})
		elapsed := time.Since(started)
		t.Logf("%d tracked, %d logs, %d internal transfers, %d operations (%d MB of answers): %s, %v",
			tracked, logs, internals, operations, (info.Len()+trace.Len())>>20, elapsed, err)
		if !errors.Is(err, c.want) || result.Tracked != tracked+1 || result.Operations != operations {
			t.Fatalf("%d tracked, %d operations, %v; want %v", result.Tracked, result.Operations, err, c.want)
		}
		// Well inside one call's minute, so the operator waits seconds. The race detector slows the decoding several times.
		if elapsed > 20*time.Second && !raceDetector {
			t.Errorf("the check took %s", elapsed)
		}
	}
}

// -node is the operator's to choose, so its answers alone cleared a skip. The network's configured node must record
// the transaction alike, in the same block, or the pass is refused.
func TestTheUnreadableCheckPassesOnlyWhatTheConfiguredNodeRecordsAlike(t *testing.T) {
	db := testutilDB(t)
	seedTronPassNetwork(t, db, "0xcd8690dc", nileUSDTSender, tronBase58(t, nileUSDTRecipient))
	url := nileNode(t).serve(t)
	unreachable := func(context.Context, uuid.UUID) (TronTransactionRecorder, func(), error) {
		return nil, nil, errors.New("dial tcp: connection refused")
	}
	for name, tc := range map[string]struct {
		configured func(context.Context, uuid.UUID) (TronTransactionRecorder, func(), error)
		want       string
	}{
		"another block": {configuredTron{contract: "TransferContract", block: 72441761}.open,
			"records transaction " + nileUnreadable + " as TransferContract in block 72441761, and -node as " +
				"TransferContract in block 72441760"},
		"another contract": {configuredTron{contract: "TriggerSmartContract", block: 72441760}.open,
			"as TriggerSmartContract in block 72441760, and -node as TransferContract"},
		"no record": {configuredTron{err: errors.New("GetTransactionInfoById gave no record")}.open,
			"gave no record of transaction " + nileUnreadable},
		"no answer":     {unreachable, "could not be read to confirm"},
		"not consulted": {nil, "was not read to confirm -node's answers"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := checkAsRuntime(t, db, TronUnreadableCheckRequest{
				TxID: nileUnreadable, BlockHash: nileBlock, NodeURL: url, Configured: tc.configured})
			if !errors.Is(err, ErrTronPassUnproven) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("check = %v, want the pass refused: %q", err, tc.want)
			}
		})
	}
	if _, err := checkAsRuntime(t, db, TronUnreadableCheckRequest{
		TxID: nileUnreadable, BlockHash: nileBlock, NodeURL: url, Configured: configuredUnreadable.open}); err != nil {
		t.Fatalf("the pass with the configured node agreeing: %v", err)
	}
}
