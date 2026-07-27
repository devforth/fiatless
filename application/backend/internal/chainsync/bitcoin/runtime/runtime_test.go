package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	bitcoinlive "fiatless/internal/chainsync/bitcoin/live"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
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

// The spend below is written with values whose float64 round trip is off by a
// satoshi, so the fee assertion fails against any path that touches a float.
const (
	inputOneSat  = 814_115_487 // 8.14115487 BTC
	inputTwoSat  = 12_345      // 0.00012345 BTC
	outputOneSat = 481_188_671 // 4.81188671 BTC
	outputTwoSat = 332_934_161 // 3.32934161 BTC
	spendFeeSat  = inputOneSat + inputTwoSat - outputOneSat - outputTwoSat

	spenderAddress   = "1BvBMSEYstWetqTFn5Au4m4GFg7xJaNVN2"
	recipientAddress = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	minerAddress     = "3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy"

	genesisTime = 1_690_000_000

	// The node's block 0 is what proves which network it serves, so the fixture
	// serves signet's real genesis hash: bitcoinruntime.SignetReference is its
	// first 32 characters.
	signetGenesisHash = "00000008819873e925422c1ff0f99f7cc9bbb232af63a077a480a3633bee1ef6"
)

func blockHash(position uint64) string {
	if position == 0 {
		return signetGenesisHash
	}
	return fmt.Sprintf("%064x", 0x1000+position)
}
func txHash(seed uint64) string { return fmt.Sprintf("%064x", 0xc000+seed) }

// parentHash gives block 0 a fabricated ancestor. The Source refuses a header
// without previousblockhash, so the fixture cannot start at a real genesis.
func parentHash(position uint64) string {
	if position == 0 {
		return fmt.Sprintf("%064x", 0x0fff)
	}
	return blockHash(position - 1)
}

// coinbaseJSON is the block's first transaction, which creates value rather than
// moving it.
func coinbaseJSON(position uint64) string {
	return fmt.Sprintf(`{"txid":%q,
		"vin":[{"coinbase":"03a01f0c","sequence":4294967295}],
		"vout":[{"value":6.25000000,"n":0,"scriptPubKey":{"address":%q}}]}`,
		txHash(position), minerAddress)
}

func blockJSON(position uint64, transactions ...string) string {
	body := coinbaseJSON(position)
	for _, transaction := range transactions {
		body += "," + transaction
	}
	return fmt.Sprintf(`{"hash":%q,"height":%d,"time":%d,"previousblockhash":%q,"tx":[%s]}`,
		blockHash(position), position, genesisTime+int64(position)*600, parentHash(position), body)
}

// spendJSON is one 2-in-2-out payment with its prevouts inlined, which is what
// getblock verbosity 3 returns and nothing below it does.
func spendJSON() string {
	return fmt.Sprintf(`{"txid":%q,
		"vin":[
			{"txid":%q,"vout":0,"prevout":{"value":8.14115487,"scriptPubKey":{"address":%q}}},
			{"txid":%q,"vout":3,"prevout":{"value":0.00012345,"scriptPubKey":{"address":%q}}}
		],
		"vout":[
			{"value":4.81188671,"n":0,"scriptPubKey":{"address":%q}},
			{"value":3.32934161,"n":1,"scriptPubKey":{"address":%q}}
		]}`,
		txHash(0xdd), txHash(0xd0), spenderAddress, txHash(0xd1), spenderAddress,
		recipientAddress, minerAddress)
}

// fakeNode serves a small synthetic Bitcoin chain over the same RPC boundary the
// real node client implements.
type fakeNode struct {
	head uint64
	// genesis overrides the hash reported for block 0, which is how a node
	// serving a different network is impersonated.
	genesis string
	blocks  map[uint64]string
	info    chainbitcoin.ChainInfo
}

func newFakeNode() *fakeNode {
	return &fakeNode{
		head:   1,
		blocks: map[uint64]string{0: blockJSON(0), 1: blockJSON(1)},
		// Bitcoin Core 25.1.0, unpruned: the only shape that can serve prevouts.
		info: chainbitcoin.ChainInfo{Version: 250100},
	}
}

func (n *fakeNode) BlockCount(context.Context) (uint64, error) { return n.head, nil }

func (n *fakeNode) BlockHash(_ context.Context, position uint64) (string, error) {
	if position == 0 && n.genesis != "" {
		return n.genesis, nil
	}
	if _, known := n.blocks[position]; !known {
		return "", fmt.Errorf("block height %d out of range", position)
	}
	return blockHash(position), nil
}

func (n *fakeNode) Block(_ context.Context, hash string, _ int) (json.RawMessage, error) {
	// A node on the wrong network answers every call happily — that is the whole
	// problem — so the impersonated genesis serves a block too.
	if n.genesis != "" && hash == n.genesis {
		return json.RawMessage(n.blocks[0]), nil
	}
	for position, body := range n.blocks {
		if blockHash(position) == hash {
			return json.RawMessage(body), nil
		}
	}
	return nil, fmt.Errorf("block not found: %s", hash)
}

func (n *fakeNode) ChainInfo(context.Context) (chainbitcoin.ChainInfo, error) {
	return n.info, nil
}

func seedNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	rows := []any{
		&models.Coin{
			ID: coinID, Code: "btc-" + coinID.String(),
			Name: "Bitcoin", Symbol: "BTC", IsActive: true,
		},
		&models.Chain{
			ID: chainID, Code: "bitcoin-" + chainID.String(),
			Name: "Bitcoin", Symbol: "BTC", NativeCoinID: &coinID, IsActive: true,
		},
		&models.Blockchain{
			ID: blockchainID, ChainID: chainID, Name: "Bitcoin runtime test",
			Symbol: "BTC", Network: models.BlockchainNetwork(models.BitcoinSignet),
		},
	}
	for _, row := range rows {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed Bitcoin network %T: %v", row, err)
		}
	}
	return blockchainID
}

func testConfig(owner string) bitcoinruntime.Config {
	return bitcoinruntime.Config{
		Enabled: true, Owner: owner,
		// The depth stays below the confirmation count, which the runtime
		// enforces: a rewind that deep would reverse a confirmed transaction.
		RequiredConfirmations: 2, MaxReorgDepth: 1,
		ScannerPollInterval: 30 * time.Second, ScannerDrainTimeout: 10 * time.Second,
		ScannerLeaseDuration: time.Minute, ScannerStaleAfter: 10 * time.Minute,
		LiveDrainMaxSteps:        10,
		ConfirmationPollInterval: time.Minute, ConfirmationTimeout: 10 * time.Second,
		ConfirmationDrainMaxTransactions: 50,
		WatchdogPollInterval:             time.Minute, WatchdogTimeout: 30 * time.Second,
	}
}

func tasksByName(t *testing.T, bundle *bitcoinruntime.Bundle, blockchainID uuid.UUID,
) map[string]func(context.Context) error {
	t.Helper()
	byName := map[string]func(context.Context) error{}
	for _, task := range bundle.Tasks() {
		byName[strings.SplitN(task.Name, "-"+blockchainID.String(), 2)[0]] = task.Do
	}
	return byName
}

// TestRuntimeProvisionsAndIngestsToAConfirmedBalance is the whole Bitcoin
// deposit path: the runtime seeds its own canonical configuration, establishes a
// checkpoint, ingests a block from the node, and drives the transaction to
// confirmed — all on machinery shared with EVM and Tron.
func TestRuntimeProvisionsAndIngestsToAConfirmedBalance(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	// Bitcoin reports no safe or finalized tag, so the scanner deliberately
	// anchors behind the accepted reorg window rather than at the head. The node
	// therefore has to serve that far back.
	node := newFakeNode()
	bundle, err := bitcoinruntime.New(db, node, bitcoinruntime.Network{
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference,
	}, testConfig("bitcoin-runtime-test"))
	if err != nil {
		t.Fatalf("compose Bitcoin runtime: %v", err)
	}
	if bundle == nil {
		t.Fatal("enabled Bitcoin runtime composed nothing")
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("unprovisioned Bitcoin runtime contributed tasks")
	}

	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision Bitcoin runtime: %v", err)
	}
	if !bundle.Ready() || len(bundle.Tasks()) != 3 {
		t.Fatalf("provisioned Bitcoin runtime tasks = %d, want live, confirmation and watchdog",
			len(bundle.Tasks()))
	}

	var identity models.ChainRuntimeIdentity
	if err := db.First(&identity, "blockchain_id = ?", blockchainID).Error; err != nil {
		t.Fatalf("load Bitcoin runtime identity: %v", err)
	}
	if identity.Namespace != bitcoinruntime.Namespace ||
		identity.Reference != bitcoinruntime.SignetReference {
		t.Fatalf("Bitcoin CAIP-2 identity = %s:%s", identity.Namespace, identity.Reference)
	}
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	var asset models.CanonicalAsset
	if err := db.First(&asset, "id = ?", assetID).Error; err != nil {
		t.Fatalf("load Bitcoin canonical asset: %v", err)
	}
	if asset.Decimals == nil || *asset.Decimals != bitcoinruntime.NativeDecimals {
		t.Fatalf("Bitcoin native decimals = %v, want 8", asset.Decimals)
	}

	// Now give the node a real payment and run the live task. The drain walks
	// from the anchor to the head in one invocation.
	node.blocks[2] = blockJSON(2, spendJSON())
	node.blocks[3] = blockJSON(3)
	node.blocks[4] = blockJSON(4)
	node.head = 4

	byName := tasksByName(t, bundle, blockchainID)
	if err := byName["canonical-bitcoin-live"](context.Background()); err != nil {
		t.Fatalf("run Bitcoin live task: %v", err)
	}

	spendHash := "0x" + txHash(0xdd)
	var transaction models.ChainTransaction
	if err := db.First(&transaction,
		"blockchain_id = ? AND tx_hash = ?", blockchainID, spendHash).Error; err != nil {
		t.Fatalf("load ingested Bitcoin transaction: %v", err)
	}
	// The fee is inputs minus outputs, to the satoshi. A float64 anywhere on this
	// path lands a satoshi away from it.
	if transaction.RawFee == nil || *transaction.RawFee != fmt.Sprint(spendFeeSat) {
		t.Fatalf("fee = %v, want %d sat", transaction.RawFee, spendFeeSat)
	}
	// A Bitcoin transaction has no single sender, and the decoder says so rather
	// than naming an input.
	if transaction.SenderAddress != nil {
		t.Fatalf("sender address = %q, want NULL on a UTXO chain", *transaction.SenderAddress)
	}

	// N debits and M credits, not a matched pair: this is the shape no
	// account-model decoder produces, so it is what proves the Bitcoin decoder
	// actually ran.
	var effects []models.ChainEffect
	if err := db.Joins("JOIN chain_events ON chain_events.id = chain_effects.event_id").
		Where("chain_events.tx_id = ?", spendHash).
		Order("chain_effects.effect_index").Find(&effects).Error; err != nil {
		t.Fatalf("load Bitcoin chain effects: %v", err)
	}
	if len(effects) != 4 {
		t.Fatalf("effects = %d, want two debits and two credits", len(effects))
	}
	for index, want := range []struct {
		address string
		raw     string
	}{
		{spenderAddress, fmt.Sprintf("-%d", inputOneSat)},
		{spenderAddress, fmt.Sprintf("-%d", inputTwoSat)},
		{recipientAddress, fmt.Sprint(outputOneSat)},
		{minerAddress, fmt.Sprint(outputTwoSat)},
	} {
		if effects[index].Address != want.address || effects[index].RawAmount != want.raw {
			t.Fatalf("effect %d = %s %s, want %s %s", index,
				effects[index].Address, effects[index].RawAmount, want.address, want.raw)
		}
	}

	// Two more blocks are already ingested above the payment, so the confirmation
	// task can satisfy the two-confirmation policy.
	if err := byName["canonical-bitcoin-confirmation"](context.Background()); err != nil {
		t.Fatalf("run Bitcoin confirmation task: %v", err)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed {
		t.Fatalf("Bitcoin transaction state = %s, want confirmed", transaction.State)
	}

	// Provisioning is idempotent: a restart must not attempt to rewrite an
	// immutable identity or allowlist revision.
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("re-provision Bitcoin runtime: %v", err)
	}
}

// TestProvisionRefusesANodeThatCannotServePrevouts is the reason the preflight
// exists. Core omits per-input prevout SILENTLY on a pre-25.0 or over-pruned
// node, so without this gate the first sign of trouble is a ledger that has been
// dropping every debit and overstating every fee. The checkpoint must not exist
// afterwards: the gate runs before the persistence transaction, so a bad node
// leaves no cursor claiming to have scanned anything.
func TestProvisionRefusesANodeThatCannotServePrevouts(t *testing.T) {
	for _, test := range []struct {
		name string
		info chainbitcoin.ChainInfo
	}{
		{"pre-25.0 Core", chainbitcoin.ChainInfo{Version: 240001}},
		{"pruned past the scan range", chainbitcoin.ChainInfo{
			Version: 250100, Pruned: true, PruneHeight: 500,
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			blockchainID := seedNetwork(t, db)
			node := newFakeNode()
			node.info = test.info

			bundle, err := bitcoinruntime.New(db, node, bitcoinruntime.Network{
				BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference,
			}, testConfig("bitcoin-runtime-test"))
			if err != nil {
				t.Fatalf("compose Bitcoin runtime: %v", err)
			}
			err = bundle.Provision(context.Background())
			if !errors.Is(err, chainbitcoin.ErrPrevoutUnavailable) {
				t.Fatalf("provision error = %v, want ErrPrevoutUnavailable", err)
			}
			if bundle.Ready() || len(bundle.Tasks()) != 0 {
				t.Fatal("a runtime that failed its node preflight contributed tasks")
			}
			var checkpoints int64
			if err := db.Table("chain_sync_checkpoints").
				Where("blockchain_id = ? AND stream = ?", blockchainID, bitcoinlive.Stream).
				Count(&checkpoints).Error; err != nil {
				t.Fatal(err)
			}
			if checkpoints != 0 {
				t.Fatalf("checkpoints = %d, want none written before the node was proven usable",
					checkpoints)
			}
		})
	}
}

// TestProvisionRefusesANodeOnAnotherNetwork is the other half of the same
// admission gate. A node serving a different Bitcoin network answers every call
// happily, so without this the deployment provisions its configured CAIP-2
// identity and then credits that node's coins as deposits under it — no error,
// no mismatch anywhere downstream. The genesis hash is the reference, so the
// node proves its own identity.
func TestProvisionRefusesANodeOnAnotherNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := newFakeNode()
	// Bitcoin mainnet's genesis, served to a signet-configured runtime.
	node.genesis = "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f"

	bundle, err := bitcoinruntime.New(db, node, bitcoinruntime.Network{
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference,
	}, testConfig("bitcoin-runtime-test"))
	if err != nil {
		t.Fatalf("compose Bitcoin runtime: %v", err)
	}
	err = bundle.Provision(context.Background())
	if !errors.Is(err, bitcoinruntime.ErrNetworkMismatch) {
		t.Fatalf("provision error = %v, want ErrNetworkMismatch", err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a runtime on the wrong network contributed tasks")
	}
	var checkpoints int64
	if err := db.Table("chain_sync_checkpoints").
		Where("blockchain_id = ? AND stream = ?", blockchainID, bitcoinlive.Stream).
		Count(&checkpoints).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoints != 0 {
		t.Fatalf("checkpoints = %d, want none written for a wrong-network node", checkpoints)
	}
}

// TestRuntimeIsDisabledByDefault proves a deployment that has not opted in
// composes nothing at all, so an unconfigured Bitcoin cannot start scanning.
func TestRuntimeIsDisabledByDefault(t *testing.T) {
	bundle, err := bitcoinruntime.New(nil, nil, bitcoinruntime.Network{}, bitcoinruntime.Config{})
	if err != nil || bundle != nil {
		t.Fatalf("disabled Bitcoin runtime = %v, %v", bundle, err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a nil Bitcoin bundle reported readiness or tasks")
	}
	if err := bundle.Provision(context.Background()); !errors.Is(err, bitcoinruntime.ErrDisabled) {
		t.Fatalf("provisioning a disabled runtime = %v", err)
	}
}

// TestRuntimeRefusesUnsafeConfiguration proves the relationships that can lose
// money or stall the cursor are enforced at startup, not discovered mid-block.
func TestRuntimeRefusesUnsafeConfiguration(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := newFakeNode()
	network := bitcoinruntime.Network{
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference,
	}

	for _, test := range []struct {
		name   string
		mutate func(*bitcoinruntime.Config)
		want   string
	}{
		{"no lease owner", func(c *bitcoinruntime.Config) { c.Owner = "" }, "lease owner"},
		{"drain outlives its lease", func(c *bitcoinruntime.Config) {
			c.ScannerDrainTimeout = c.ScannerLeaseDuration
		}, "shorter than"},
		{"stale threshold below poll", func(c *bitcoinruntime.Config) {
			c.ScannerStaleAfter = c.ScannerPollInterval
		}, "must exceed"},
		{"unbounded live drain", func(c *bitcoinruntime.Config) {
			c.LiveDrainMaxSteps = 0
		}, "DRAIN_MAX_STEPS"},
		{"no confirmations", func(c *bitcoinruntime.Config) {
			c.RequiredConfirmations = 0
		}, "confirmations"},
		{"no reorg bound", func(c *bitcoinruntime.Config) { c.MaxReorgDepth = 0 }, "reorg depth"},
		// A rewind of d blocks reverses one that had d confirmations. At or above
		// the policy that is a confirmed transaction, and on Bitcoin its coins are
		// already in the spendable set — possibly reserved, signed, or spent by a
		// transaction out on the network, none of which a rewind can undo.
		{"reorg window reaches confirmed coins", func(c *bitcoinruntime.Config) {
			c.RequiredConfirmations, c.MaxReorgDepth = 6, 6
		}, "6 must be below BITCOIN_CANONICAL_CONFIRMATIONS 6"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := testConfig("bitcoin-runtime-test")
			test.mutate(&config)
			_, err := bitcoinruntime.New(db, node, network, config)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want one mentioning %q", err, test.want)
			}
		})
	}

	// And the shipped defaults satisfy the relationships they describe. The
	// numbers live only in the struct tags, so they are loaded the way the
	// process loads them rather than restated here where they could drift.
	defaults := bitcoinruntime.Config{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: &defaults,
		Lookuper: envconfig.MapLookuper(map[string]string{
			"BITCOIN_CANONICAL_ENABLED": "true",
			"BITCOIN_CANONICAL_OWNER":   "bitcoin-runtime-test",
		}),
	}); err != nil {
		t.Fatalf("load the shipped Bitcoin defaults: %v", err)
	}
	if _, err := bitcoinruntime.New(db, node, network, defaults); err != nil {
		t.Fatalf("the shipped Bitcoin defaults are refused: %v", err)
	}

	// An unrecognised network reference is refused too: a wrong CAIP-2 identity
	// would be written to an immutable row. Bitcoin's references are truncated
	// genesis hashes, so a plausible-looking full hash is exactly the mistake.
	_, err := bitcoinruntime.New(db, node, bitcoinruntime.Network{
		BlockchainID: blockchainID,
		Reference:    "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f",
	}, testConfig("bitcoin-runtime-test"))
	if err == nil || !strings.Contains(err.Error(), "does not recognise network reference") {
		t.Fatalf("unknown network reference error = %v", err)
	}
}

// TestRuntimeOwnsAGatedDistinctStream pins the stream against migration 31's own
// pattern. A name outside it does not fail loudly — it silently un-gates every
// Bitcoin withdrawal from the canonical checkpoint.
func TestRuntimeOwnsAGatedDistinctStream(t *testing.T) {
	gated := regexp.MustCompile(`^live:[a-z0-9-]+:canonical:v1$`)
	if !gated.MatchString(bitcoinlive.Stream) {
		t.Fatalf("Bitcoin stream %q is not matched by the migration 31 spend gate",
			bitcoinlive.Stream)
	}
	if bitcoinlive.Stream == "live:evm:canonical:v1" ||
		bitcoinlive.Stream == "live:tron:canonical:v1" {
		t.Fatalf("Bitcoin shares another chain's canonical stream: %q", bitcoinlive.Stream)
	}
}
