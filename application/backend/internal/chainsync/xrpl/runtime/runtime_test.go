package runtime_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	xrplruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// Repeated, not imported: a shared wrong value would pass unnoticed.
const rippleEpochOffset = 946684800

// Derived, not pasted, so each carries a real checksum on the ripple alphabet.
var (
	senderAddress    = testAddress(0x01)
	recipientAddress = testAddress(0x02)
)

func testAddress(seed byte) string {
	accountID := make([]byte, 20)
	accountID[19] = seed
	address, err := addresscodec.EncodeAccountIDToClassicAddress(accountID)
	if err != nil {
		panic(err)
	}
	return address
}

// Uppercase bare hex like rippled; pre-normalising would hide the decoder's own normalisation.
func nodeHash(seed byte) string {
	raw := make([]byte, 32)
	raw[31] = seed
	return strings.ToUpper(hex.EncodeToString(raw))
}

// XRPL hashes are stored as rippled spells them.
func canonicalHash(seed byte) string { return nodeHash(seed) }

// The transaction_hash of a ledger of count transactions: zero only for none.
func transactionTree(count int) string {
	if count == 0 {
		return strings.Repeat("0", 64)
	}
	return strings.Repeat("AB", 32)
}

// 1 XRP plus a 12-drop fee; the sender's AccountRoot delta is their sum.
func payment(hash string) string {
	return fmt.Sprintf(`{
		"Account": %[1]q,
		"Destination": %[2]q,
		"Fee": "12",
		"TransactionType": "Payment",
		"hash": %[3]q,
		"metaData": {
			"TransactionIndex": 0,
			"TransactionResult": "tesSUCCESS",
			"AffectedNodes": [
				{"ModifiedNode": {
					"LedgerEntryType": "AccountRoot",
					"FinalFields": {"Account": %[1]q, "Balance": "98999988"},
					"PreviousFields": {"Balance": "100000000"}
				}},
				{"ModifiedNode": {
					"LedgerEntryType": "AccountRoot",
					"FinalFields": {"Account": %[2]q, "Balance": "21000000"},
					"PreviousFields": {"Balance": "20000000"}
				}}
			]
		}
	}`, senderAddress, recipientAddress, hash)
}

type fakeLedger struct {
	hash         string
	parentHash   string
	transactions []string
}

// Real HTTP: the XRPL Source owns its JSON-RPC client, so there is no interface to stub.
type fakeRippled struct {
	mu      sync.Mutex
	ledgers map[uint64]fakeLedger
	head    uint64
	// nil is a rippled whose rippled.cfg sets no [network_id], which omits network_id.
	networkID *uint32
}

func newFakeRippled() *fakeRippled {
	return &fakeRippled{
		ledgers:   make(map[uint64]fakeLedger),
		networkID: networkOn(xrplruntime.TestnetReference),
	}
}

func networkOn(reference string) *uint32 {
	id, err := strconv.ParseUint(reference, 10, 32)
	if err != nil {
		panic(err)
	}
	value := uint32(id)
	return &value
}

func (f *fakeRippled) set(position uint64, ledger fakeLedger) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ledgers[position] = ledger
	if position > f.head {
		f.head = position
	}
}

func (f *fakeRippled) rewrite(position uint64, ledger fakeLedger) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ledgers[position] = ledger
}

func (f *fakeRippled) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	var envelope struct {
		Method string           `json:"method"`
		Params []map[string]any `json:"params"`
	}
	if err := json.NewDecoder(request.Body).Decode(&envelope); err != nil ||
		len(envelope.Params) != 1 {
		http.Error(writer, "bad request", http.StatusBadRequest)
		return
	}
	if envelope.Method == "server_info" {
		f.mu.Lock()
		id := f.networkID
		f.mu.Unlock()
		// build_version is always present; network_id only from rippled 1.11.
		info := map[string]any{"build_version": "2.2.0"}
		if id != nil {
			info["network_id"] = *id
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(
			map[string]any{"result": map[string]any{"info": info, "status": "success"}})
		return
	}
	if envelope.Method != "ledger" {
		http.Error(writer, "bad request", http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	position := f.head
	switch value := envelope.Params[0]["ledger_index"].(type) {
	case string:
		if value != "validated" {
			f.mu.Unlock()
			http.Error(writer, "unsupported ledger_index", http.StatusBadRequest)
			return
		}
	case float64:
		position = uint64(value)
	}
	ledger, found := f.ledgers[position]
	f.mu.Unlock()

	writer.Header().Set("Content-Type", "application/json")
	if !found {
		// rippled reports command failures inside a 200 response.
		_, _ = writer.Write([]byte(`{"result":{"status":"error","error":"lgrNotFound"}}`))
		return
	}
	transactions := make([]json.RawMessage, 0, len(ledger.transactions))
	// Like rippled, a header read carries no transactions.
	for _, transaction := range ledger.transactions {
		if envelope.Params[0]["transactions"] == true {
			transactions = append(transactions, json.RawMessage(transaction))
		}
	}
	_ = json.NewEncoder(writer).Encode(map[string]any{"result": map[string]any{
		"validated":    true,
		"ledger_hash":  ledger.hash,
		"ledger_index": position,
		"ledger": map[string]any{
			"ledger_hash": ledger.hash,
			// Quoted in the ledger object, bare in the result, as a real node spells it.
			"ledger_index": strconv.FormatUint(position, 10),
			"parent_hash":  ledger.parentHash,
			"close_time":   time.Now().Add(-time.Minute).Unix() - rippleEpochOffset,
			"closed":       true,
			// The transaction tree's root: zero only for a ledger of none.
			"transaction_hash": transactionTree(len(ledger.transactions)),
			"transactions":     transactions,
		},
	}})
}

func seedNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	rows := []any{
		&models.Coin{
			ID: coinID, Code: "xrp-" + coinID.String(),
			Name: "XRP", Symbol: "XRP",
		},
		&models.Chain{
			ID: chainID, Code: "xrpl-" + chainID.String(),
			Name: "XRPL", Symbol: "XRP", NativeCoinID: &coinID, IsActive: true,
		},
		&models.Blockchain{
			ID: blockchainID, ChainID: chainID, Name: "XRPL runtime test",
			Symbol: "XRP", Network: models.BlockchainNetwork(models.XRPLTestnet),
		},
	}
	for _, row := range rows {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed XRPL network %T: %v", row, err)
		}
	}
	// The scanner stores only tracked-address transactions.
	testutil.SeedCustodyRoot(t, db, uuid.New(), blockchainID, recipientAddress)
	return blockchainID
}

func testConfig(owner string) xrplruntime.Config {
	return xrplruntime.Config{
		Owner: owner,
	}
}

func newBundle(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, node *fakeRippled, owner string,
) *xrplruntime.Bundle {
	t.Helper()
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)

	bundle, err := xrplruntime.New(db, chainxrpl.SourceConfig{
		URL: server.URL, Client: server.Client(),
	}, xrplruntime.Network{
		BlockchainID: blockchainID, Reference: xrplruntime.TestnetReference,
	}, testConfig(owner))
	if err != nil {
		t.Fatalf("compose XRPL runtime: %v", err)
	}
	if bundle == nil {
		t.Fatal("enabled XRPL runtime composed nothing")
	}
	return bundle
}

func tasksByName(t *testing.T, bundle *xrplruntime.Bundle, blockchainID uuid.UUID) map[string]func(context.Context) error {
	t.Helper()
	byName := map[string]func(context.Context) error{}
	for _, task := range bundle.Tasks() {
		byName[strings.SplitN(task.Name, "-"+blockchainID.String(), 2)[0]] = task.Do
	}
	return byName
}

func TestRuntimeProvisionsAndIngestsToAConfirmedBalance(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	node := newFakeRippled()
	node.set(100, fakeLedger{hash: nodeHash(100), parentHash: nodeHash(99)})
	bundle := newBundle(t, db, blockchainID, node, "xrpl-runtime-test")

	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("unprovisioned XRPL runtime contributed tasks")
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision XRPL runtime: %v", err)
	}
	if !bundle.Ready() || len(bundle.Tasks()) != 5 {
		t.Fatalf("provisioned XRPL runtime tasks = %d, want live, confirmation, watchdog, custody evaluation and retention",
			len(bundle.Tasks()))
	}
	for _, task := range bundle.Tasks() {
		if strings.Contains(task.Name, "-confirmation-") && task.Again == nil {
			t.Fatalf("task %q waits out its poll after a full run, behind any dust", task.Name)
		}
	}

	var identity models.ChainRuntimeIdentity
	if err := db.First(&identity, "blockchain_id = ?", blockchainID).Error; err != nil {
		t.Fatalf("load XRPL runtime identity: %v", err)
	}
	if identity.Namespace != xrplruntime.Namespace ||
		identity.Reference != xrplruntime.TestnetReference {
		t.Fatalf("XRPL CAIP-2 identity = %s:%s", identity.Namespace, identity.Reference)
	}
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	var asset models.CanonicalAsset
	if err := db.First(&asset, "id = ?", assetID).Error; err != nil {
		t.Fatalf("load XRPL canonical asset: %v", err)
	}
	if asset.Decimals == nil || *asset.Decimals != xrplruntime.NativeDecimals {
		t.Fatalf("XRPL native decimals = %v, want 6 (drops)", asset.Decimals)
	}

	txHash := nodeHash(0x21)
	node.set(101, fakeLedger{
		hash: nodeHash(101), parentHash: nodeHash(100),
		transactions: []string{payment(txHash)},
	})

	tasks := tasksByName(t, bundle, blockchainID)
	if err := tasks["canonical-xrpl-live"](context.Background()); err != nil {
		t.Fatalf("run XRPL live task: %v", err)
	}

	var transaction models.ChainTransaction
	if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?",
		blockchainID, canonicalHash(0x21)).Error; err != nil {
		t.Fatalf("load ingested XRPL transaction (node spelled it %s): %v", txHash, err)
	}
	if transaction.RawFee == nil || *transaction.RawFee != "12" {
		t.Fatalf("canonical raw fee = %v, want 12 drops", transaction.RawFee)
	}
	if transaction.Fee == nil || transaction.Fee.String() != "0.000012" {
		t.Fatalf("canonical display fee = %v", transaction.Fee)
	}

	type effectRow struct {
		EventKind string `gorm:"column:event_kind"`
		Address   string `gorm:"column:address"`
		RawAmount string `gorm:"column:raw_amount"`
		Kind      string `gorm:"column:kind"`
	}
	var effects []effectRow
	if err := db.Raw(`
		SELECT event.event_kind, effect.address, effect.raw_amount, effect.kind
		  FROM chain_effects effect
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ?
		 ORDER BY event.event_kind, effect.address
	`, transaction.ID).Scan(&effects).Error; err != nil {
		t.Fatal(err)
	}
	if len(effects) != 3 {
		t.Fatalf("canonical effects = %#v, want the transfer's two sides and the fee", effects)
	}
	byRow := map[string]string{}
	sent := big.NewInt(0)
	for _, effect := range effects {
		byRow[effect.EventKind+"/"+effect.Kind+"/"+effect.Address] = effect.RawAmount
		if effect.Address != senderAddress {
			continue
		}
		drops, ok := new(big.Int).SetString(effect.RawAmount, 10)
		if !ok {
			t.Fatalf("effect %#v carries no drops", effect)
		}
		sent.Add(sent, drops)
	}
	balance, fee := string(models.ChainEffectKindBalanceDelta), string(models.ChainEffectKindFee)
	if byRow[chainxrpl.EventKindBalanceChange+"/"+balance+"/"+senderAddress] != "-1000000" ||
		byRow[chainxrpl.EventKindBalanceChange+"/"+balance+"/"+recipientAddress] != "1000000" ||
		byRow[chainxrpl.EventKindTransactionFee+"/"+fee+"/"+senderAddress] != "-12" {
		t.Fatalf("canonical effects = %#v", byRow)
	}
	if sent.String() != "-1000012" {
		t.Fatalf("the sender's effects sum to %s drops, want the -1000012 its AccountRoot reported",
			sent)
	}

	if err := tasks["canonical-xrpl-confirmation"](context.Background()); err != nil {
		t.Fatalf("run XRPL confirmation task: %v", err)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed {
		t.Fatalf("XRPL transaction state = %s, want confirmed in its own ledger",
			transaction.State)
	}

	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("re-provision XRPL runtime: %v", err)
	}
}

// Fails on a larger depth: the scanner would find an ancestor and rewind ledgers it called final.
func TestRuntimeHaltsRatherThanRewritingValidatedLedgers(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	node := newFakeRippled()
	node.set(100, fakeLedger{hash: nodeHash(100), parentHash: nodeHash(99)})
	bundle := newBundle(t, db, blockchainID, node, "xrpl-halt-test")
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision XRPL runtime: %v", err)
	}
	tasks := tasksByName(t, bundle, blockchainID)

	node.set(101, fakeLedger{hash: nodeHash(101), parentHash: nodeHash(100)})
	node.set(102, fakeLedger{hash: nodeHash(102), parentHash: nodeHash(101)})
	if err := tasks["canonical-xrpl-live"](context.Background()); err != nil {
		t.Fatalf("ingest the ledgers that will later be contradicted: %v", err)
	}
	var checkpoint models.ChainSyncCheckpoint
	if err := db.First(&checkpoint,
		"blockchain_id = ? AND stream = ?", blockchainID, chainxrpl.Stream).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.NextPosition != 103 {
		t.Fatalf("checkpoint next position = %d, want 103", checkpoint.NextPosition)
	}

	node.rewrite(101, fakeLedger{hash: nodeHash(201), parentHash: nodeHash(100)})
	node.rewrite(102, fakeLedger{hash: nodeHash(202), parentHash: nodeHash(201)})
	node.set(103, fakeLedger{hash: nodeHash(203), parentHash: nodeHash(202)})

	if err := tasks["canonical-xrpl-live"](context.Background()); err == nil {
		t.Fatal("the live lane accepted a rewritten validated ledger without erroring")
	}
	if err := db.First(&checkpoint, "id = ?", checkpoint.ID).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.HaltedAt == nil || checkpoint.HaltReason == nil ||
		*checkpoint.HaltReason != "reorg_depth_exceeded" {
		t.Fatalf("checkpoint halt = %v/%v, want reorg_depth_exceeded",
			checkpoint.HaltedAt, checkpoint.HaltReason)
	}
	if checkpoint.NextPosition != 103 {
		t.Fatalf("halted checkpoint moved to %d", checkpoint.NextPosition)
	}
	if !checkpoint.ScannerStale {
		t.Fatal("halted XRPL checkpoint still reports a healthy scanner")
	}
}

// No switch: the runtime composes whenever it has a database and a node.
func TestRuntimeRefusesToComposeWithoutItsDatabase(t *testing.T) {
	bundle, err := xrplruntime.New(
		nil, chainxrpl.SourceConfig{}, xrplruntime.Network{}, xrplruntime.Config{})
	if err == nil || !strings.Contains(err.Error(), "requires a database") || bundle != nil {
		t.Fatalf("XRPL runtime without a database = %v, %v", bundle, err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a nil XRPL bundle reported readiness or tasks")
	}
}

func TestRuntimeRefusesUnsafeConfiguration(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	server := httptest.NewServer(newFakeRippled())
	defer server.Close()
	node := chainxrpl.SourceConfig{URL: server.URL, Client: server.Client()}
	network := xrplruntime.Network{
		BlockchainID: blockchainID, Reference: xrplruntime.TestnetReference,
	}

	for _, test := range []struct {
		name   string
		mutate func(*xrplruntime.Config)
		want   string
	}{
		{"no lease owner", func(c *xrplruntime.Config) { c.Owner = "" }, "lease owner"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := testConfig("xrpl-runtime-test")
			test.mutate(&config)
			_, err := xrplruntime.New(db, node, network, config)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want one mentioning %q", err, test.want)
			}
		})
	}

	_, err := xrplruntime.New(db, node, xrplruntime.Network{
		BlockchainID: blockchainID, Reference: "mainnet",
	}, testConfig("xrpl-runtime-test"))
	if err == nil || !strings.Contains(err.Error(), "does not recognise network reference") {
		t.Fatalf("unknown network reference error = %v", err)
	}

	// A missing rate-limited client is refused, not defaulted: public rippled bans unlimited scanners.
	_, err = xrplruntime.New(db, chainxrpl.SourceConfig{URL: server.URL}, network,
		testConfig("xrpl-runtime-test"))
	if err == nil || !strings.Contains(err.Error(), "HTTP client") {
		t.Fatalf("missing HTTP client error = %v", err)
	}
}

func TestProvisionRefusesANodeOnAnotherNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	// A node serving Testnet, configured as if it were mainnet.
	node := newFakeRippled()
	node.set(100, fakeLedger{hash: nodeHash(100), parentHash: nodeHash(99)})
	server := httptest.NewServer(node)
	defer server.Close()

	bundle, err := xrplruntime.New(db, chainxrpl.SourceConfig{
		URL: server.URL, Client: server.Client(),
	}, xrplruntime.Network{
		BlockchainID: blockchainID, Reference: xrplruntime.MainnetReference,
	}, testConfig("xrpl-wrong-network"))
	if err != nil {
		t.Fatalf("compose XRPL runtime: %v", err)
	}

	err = bundle.Provision(context.Background())
	if !errors.Is(err, xrplruntime.ErrNetworkMismatch) {
		t.Fatalf("provision returned %v, want ErrNetworkMismatch", err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a runtime that refused its node still contributed tasks")
	}
	assertNothingDurable(t, db, blockchainID)
}

func TestProvisionRefusesANodeThatCannotNameItsNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	node := newFakeRippled()
	node.networkID = nil // rippled.cfg sets no [network_id]
	node.set(100, fakeLedger{hash: nodeHash(100), parentHash: nodeHash(99)})
	// Configured for the network it serves, so the refusal comes from the silence, not a mismatch.
	bundle := newBundle(t, db, blockchainID, node, "xrpl-silent-node")

	err := bundle.Provision(context.Background())
	if !errors.Is(err, chainxrpl.ErrNetworkIDUnavailable) {
		t.Fatalf("provision returned %v, want ErrNetworkIDUnavailable", err)
	}
	if !strings.Contains(err.Error(), "rippled.cfg sets [network_id]") {
		t.Fatalf("error %q does not name rippled.cfg's [network_id]", err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a runtime that refused its node still contributed tasks")
	}
	assertNothingDurable(t, db, blockchainID)
}

func assertNothingDurable(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) {
	t.Helper()
	for table, query := range map[string]string{
		"runtime identity": `SELECT count(*) FROM chain_runtime_identities WHERE blockchain_id = ?`,
		"checkpoint":       `SELECT count(*) FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
	} {
		var count int64
		if err := db.Raw(query, blockchainID).Row().Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s rows = %d after a refused node, want 0", table, count)
		}
	}
}

func TestStreamIsSpendGateShaped(t *testing.T) {
	if !regexp.MustCompile(`^live:[a-z0-9-]+:canonical:v1$`).MatchString(chainxrpl.Stream) {
		t.Fatalf("XRPL stream %q does not match migration 31's canonical lane pattern",
			chainxrpl.Stream)
	}
	if chainxrpl.Stream != "live:xrpl:canonical:v1" {
		t.Fatalf("XRPL stream = %q, which is persisted checkpoint identity", chainxrpl.Stream)
	}
}
