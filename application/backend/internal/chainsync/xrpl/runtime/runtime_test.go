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

	"fiatless/internal/chainsync/provisioning"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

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

// rippleEpochOffset converts the Ripple epoch to Unix seconds. Repeated here
// rather than exported from the source: a fixture that got it wrong would
// produce a plausible block_time and nothing would notice.
const rippleEpochOffset = 946684800

// Addresses are derived so each carries a real base58check checksum on the
// ripple alphabet. A hand-typed literal would fail the decoder's canonical
// check and look like a runtime bug.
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

// nodeHash mimics rippled, which returns hashes as UPPERCASE bare hex. The
// fixture must not pre-normalise them, or it would hide the decoder's own
// normalisation from every assertion below.
func nodeHash(seed byte) string {
	raw := make([]byte, 32)
	raw[31] = seed
	return strings.ToUpper(hex.EncodeToString(raw))
}

func canonicalHash(seed byte) string { return "0x" + strings.ToLower(nodeHash(seed)) }

// payment is one expanded rippled transaction: a 1 XRP send costing a 12 drop
// fee. The sender's AccountRoot delta is amount+fee, which is the whole reason
// the XRPL decoder reads metadata rather than the Payment's Amount field.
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

// fakeRippled serves the `ledger` and `server_info` commands over real HTTP,
// because the XRPL Source owns its own JSON-RPC client: there is no node
// interface to stub.
type fakeRippled struct {
	mu      sync.Mutex
	ledgers map[uint64]fakeLedger
	head    uint64
	// networkID is what server_info reports. nil is a pre-1.11 rippled, which
	// omits the field entirely — a node the runtime must refuse rather than read
	// as Mainnet.
	networkID *uint32
}

// newFakeRippled is a node on Testnet, which is the reference every bundle
// below is configured for. A fixture on another network is not a shortcut: it
// is a node Provision is right to refuse.
func newFakeRippled() *fakeRippled {
	return &fakeRippled{
		ledgers:   make(map[uint64]fakeLedger),
		networkID: networkOn(xrplruntime.TestnetReference),
	}
}

// networkOn is the network_id a node on the given CAIP-2 reference reports.
// Derived from the reference rather than spelled separately, because on XRPL
// they are the same number and a fixture holding two copies could drift.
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

// rewrite replaces a ledger without moving the head, which is the shape of the
// impossibility this runtime is built around: a validated ledger changing.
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
	for _, transaction := range ledger.transactions {
		transactions = append(transactions, json.RawMessage(transaction))
	}
	_ = json.NewEncoder(writer).Encode(map[string]any{"result": map[string]any{
		"validated":    true,
		"ledger_hash":  ledger.hash,
		"ledger_index": position,
		"ledger": map[string]any{
			"ledger_hash": ledger.hash,
			// rippled quotes the sequence inside the ledger object and reports it
			// bare in the enclosing result. Spell both, as a real node does.
			"ledger_index": strconv.FormatUint(position, 10),
			"parent_hash":  ledger.parentHash,
			"close_time":   time.Now().Add(-time.Minute).Unix() - rippleEpochOffset,
			"closed":       true,
			"transactions": transactions,
		},
	}})
}

func seedNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	rows := []any{
		&models.Coin{
			ID: coinID, Code: "xrp-" + coinID.String(),
			Name: "XRP", Symbol: "XRP", IsActive: true,
		},
		&models.Chain{
			ID: chainID, Code: "xrpl-" + chainID.String(),
			Name: "XRPL", Symbol: "XRP", NativeCoinID: &coinID, IsActive: true,
		},
		&models.Blockchain{
			ID: blockchainID, ChainID: chainID, Name: "XRPL runtime test",
			Symbol: "XRP", Network: models.BlockchainNetwork(models.XRPLTestnet),
		},
		// The scanner stores only transactions a tracked address takes part
		// in; the recipient is this deployment's treasury.
		&models.WalletMeta{ID: uuid.New(), BlockchainID: blockchainID, MainWallet: recipientAddress},
	}
	for _, row := range rows {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed XRPL network %T: %v", row, err)
		}
	}
	return blockchainID
}

func testConfig(owner string) xrplruntime.Config {
	return xrplruntime.Config{
		Enabled: true, Owner: owner,
	}
}

// newBundle provisions a runtime against a node that already serves ledger 100
// as its validated head, which is where the checkpoint anchors.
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

// TestRuntimeProvisionsAndIngestsToAConfirmedBalance is the whole XRPL deposit
// path: the runtime seeds its own canonical configuration, establishes a
// checkpoint, ingests a validated ledger from a rippled endpoint, and drives
// the transaction to confirmed — all on machinery shared with EVM and Tron.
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
	if !bundle.Ready() || len(bundle.Tasks()) != 3 {
		t.Fatalf("provisioned XRPL runtime tasks = %d, want live, confirmation and watchdog",
			len(bundle.Tasks()))
	}

	// The seeder must have written the canonical configuration this runtime reads.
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

	// A validated ledger carrying one payment.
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
	// Three rows across two events: the transfer's two sides, and the payer's
	// burn in its own `xrpl_transaction_fee` event as on Tron and Solana.
	//
	// The fee used to be left inside the sender's one delta (-1000012), on the
	// reasoning that reporting it twice would debit those 12 drops twice. The
	// arithmetic was right and the shape was not: ingestion mints the project's
	// network_fee posting from a `fee`-KIND effect, and the consolidation
	// settlement charges its fee hold against exactly that posting — so with no
	// such effect every XRP sweep sat in `broadcast` with its hold active and
	// the lane reported no work. The fee is subtracted from the transfer here,
	// so what must not change is the SUM, which is asserted below.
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
	// The invariant the split must not break: everything the sender was charged
	// still sums to the one number its AccountRoot reported.
	if sent.String() != "-1000012" {
		t.Fatalf("the sender's effects sum to %s drops, want the -1000012 its AccountRoot reported",
			sent)
	}

	// One confirmation is finality on XRPL: the transaction's own validated
	// ledger is already committed, so no further ledger is needed.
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

	// Provisioning is idempotent: a restart must not attempt to rewrite an
	// immutable identity or allowlist revision.
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("re-provision XRPL runtime: %v", err)
	}
}

// TestRuntimeHaltsRatherThanRewritingValidatedLedgers is the reason
// MaxReorgDepth is 1. A validated ledger cannot change, so a node that reports
// a different history for ledgers this runtime already committed is not a
// reorg — it is a wrong or forked node, and the lane must stop.
//
// This test goes red on a "safer looking" larger depth: with room to search
// back to the provisioning anchor the scanner would find a common ancestor,
// quietly rewind two ledgers it had already called final, and carry on.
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

	// The node now contradicts both committed ledgers and builds a third on top.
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
	// The halt is what closes the withdrawal spend gate in migration 31, so the
	// checkpoint must also be visibly unhealthy.
	if !checkpoint.ScannerStale {
		t.Fatal("halted XRPL checkpoint still reports a healthy scanner")
	}
}

// TestRuntimeIsDisabledByDefault proves a deployment that has not opted in
// composes nothing at all, so an unconfigured XRPL cannot start scanning.
func TestRuntimeIsDisabledByDefault(t *testing.T) {
	bundle, err := xrplruntime.New(
		nil, chainxrpl.SourceConfig{}, xrplruntime.Network{}, xrplruntime.Config{})
	if err != nil || bundle != nil {
		t.Fatalf("disabled XRPL runtime = %v, %v", bundle, err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a nil XRPL bundle reported readiness or tasks")
	}
	if err := bundle.Provision(context.Background()); !errors.Is(err, xrplruntime.ErrDisabled) {
		t.Fatalf("provisioning a disabled runtime = %v", err)
	}
}

// TestRuntimeRefusesUnsafeConfiguration proves the relationships that can lose
// money or stall the cursor are enforced at startup, not discovered mid-ledger.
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

	// An unrecognised network reference is refused: a wrong CAIP-2 identity would
	// be written to an immutable row.
	_, err := xrplruntime.New(db, node, xrplruntime.Network{
		BlockchainID: blockchainID, Reference: "mainnet",
	}, testConfig("xrpl-runtime-test"))
	if err == nil || !strings.Contains(err.Error(), "does not recognise network reference") {
		t.Fatalf("unknown network reference error = %v", err)
	}

	// A node with no rate-limited client is refused by the Source rather than
	// defaulted: an unlimited scanner against a public rippled gets banned.
	_, err = xrplruntime.New(db, chainxrpl.SourceConfig{URL: server.URL}, network,
		testConfig("xrpl-runtime-test"))
	if err == nil || !strings.Contains(err.Error(), "HTTP client") {
		t.Fatalf("missing HTTP client error = %v", err)
	}
}

// TestProvisionRefusesANodeOnAnotherNetwork closes a fail-open that nothing else
// on the path catches.
//
// A mainnet-configured deployment pointed at Testnet — a copy-pasted node URL,
// or a provider endpoint that changed — would provision a mainnet CAIP-2
// identity, ingest testnet ledgers into it, and credit worthless testnet XRP as
// real deposits. There is no error anywhere in that sequence, and the identity
// row is immutable once written, so the check has to run BEFORE anything
// durable exists.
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

// TestProvisionRefusesANodeThatCannotNameItsNetwork is the XRPL-specific half of
// the same fail-open, and the case a naive implementation gets exactly wrong.
//
// server_info only reports network_id from rippled 1.11. An older node omits
// the field, an omitted field decodes to zero, and zero is Mainnet's own id —
// so an old TESTNET node would pass a mainnet check by saying nothing at all.
// Absence must be refused, not defaulted.
func TestProvisionRefusesANodeThatCannotNameItsNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	node := newFakeRippled()
	node.networkID = nil // a pre-1.11 rippled
	node.set(100, fakeLedger{hash: nodeHash(100), parentHash: nodeHash(99)})
	// Configured for Testnet, which is what this node actually serves: the
	// refusal must come from the silence, not from a mismatch.
	bundle := newBundle(t, db, blockchainID, node, "xrpl-silent-node")

	err := bundle.Provision(context.Background())
	if !errors.Is(err, chainxrpl.ErrNetworkIDUnavailable) {
		t.Fatalf("provision returned %v, want ErrNetworkIDUnavailable", err)
	}
	// The one fix is an operational one, so the error has to say which.
	if !strings.Contains(err.Error(), "1.11") {
		t.Fatalf("error %q does not name the rippled version requirement", err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a runtime that refused its node still contributed tasks")
	}
	assertNothingDurable(t, db, blockchainID)
}

// assertNothingDurable proves a refused node left no trace. The CAIP-2 identity
// in particular is immutable, so writing it before the check would be
// unrecoverable.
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

// TestStreamIsSpendGateShaped pins the one string that silently un-gates money.
// Migration 31 recognises a canonical lane only by this pattern; a stream that
// misses it leaves an XRPL network with a runtime identity, zero matching
// checkpoints, and therefore no admissible withdrawals at all.
func TestStreamIsSpendGateShaped(t *testing.T) {
	if !regexp.MustCompile(`^live:[a-z0-9-]+:canonical:v1$`).MatchString(chainxrpl.Stream) {
		t.Fatalf("XRPL stream %q does not match migration 31's canonical lane pattern",
			chainxrpl.Stream)
	}
	if chainxrpl.Stream != "live:xrpl:canonical:v1" {
		t.Fatalf("XRPL stream = %q, which is persisted checkpoint identity", chainxrpl.Stream)
	}
}
