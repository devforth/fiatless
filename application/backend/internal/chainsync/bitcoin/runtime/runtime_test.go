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

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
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

// Amounts whose float64 round trip is off by a satoshi, so a float path fails the fee check.
const (
	inputOneSat  = 814_115_487
	inputTwoSat  = 12_345
	outputOneSat = 481_188_671
	outputTwoSat = 332_934_161
	spendFeeSat  = inputOneSat + inputTwoSat - outputOneSat - outputTwoSat

	spenderAddress   = "1BvBMSEYstWetqTFn5Au4m4GFg7xJaNVN2"
	recipientAddress = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	minerAddress     = "3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy"

	genesisTime = 1_690_000_000

	// Signet's real genesis: the runtime identifies the network by it.
	signetGenesisHash = "00000008819873e925422c1ff0f99f7cc9bbb232af63a077a480a3633bee1ef6"
)

func blockHash(position uint64) string {
	if position == 0 {
		return signetGenesisHash
	}
	return fmt.Sprintf("%064x", 0x1000+position)
}
func txHash(seed uint64) string { return fmt.Sprintf("%064x", 0xc000+seed) }

// The Source refuses a header without previousblockhash, so block 0 gets a fake parent.
func parentHash(position uint64) string {
	if position == 0 {
		return fmt.Sprintf("%064x", 0x0fff)
	}
	return blockHash(position - 1)
}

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

type fakeNode struct {
	head    uint64
	genesis string
	blocks  map[uint64]string
	info    chainbitcoin.ChainInfo
}

func newFakeNode() *fakeNode {
	return &fakeNode{
		head:   1,
		blocks: map[uint64]string{0: blockJSON(0), 1: blockJSON(1)},
		info:   chainbitcoin.ChainInfo{Version: 250100},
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
		// The scanner stores only tracked-address transactions.
		&models.WalletMeta{ID: uuid.New(), BlockchainID: blockchainID, MainWallet: recipientAddress},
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
		RequiredConfirmations: 2, MaxReorgDepth: 1,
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

func TestRuntimeProvisionsAndIngestsToAConfirmedBalance(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	// No finalized tag: the scanner anchors behind the reorg window, so the node serves that far back.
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
	if transaction.RawFee == nil || *transaction.RawFee != fmt.Sprint(spendFeeSat) {
		t.Fatalf("fee = %v, want %d sat", transaction.RawFee, spendFeeSat)
	}
	if transaction.SenderAddress != nil {
		t.Fatalf("sender address = %q, want NULL on a UTXO chain", *transaction.SenderAddress)
	}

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

	if err := byName["canonical-bitcoin-confirmation"](context.Background()); err != nil {
		t.Fatalf("run Bitcoin confirmation task: %v", err)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed {
		t.Fatalf("Bitcoin transaction state = %s, want confirmed", transaction.State)
	}

	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("re-provision Bitcoin runtime: %v", err)
	}
}

// A restart may raise the reorg depth past the count the first provisioning wrote into the policy, which it keeps:
// the confirmation task still reads the treasury below the deepest reorg the runtime now follows.
func TestTheTreasuryIsReadBelowTheReorgDepthWhateverThePolicyCounts(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	network := bitcoinruntime.Network{BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference}
	node := newFakeNode()
	first, err := bitcoinruntime.New(db, node, network, testConfig("bitcoin-depth-test"))
	if err != nil {
		t.Fatalf("compose Bitcoin runtime: %v", err)
	}
	if err := first.Provision(context.Background()); err != nil {
		t.Fatalf("provision Bitcoin runtime: %v", err)
	}
	for position := uint64(2); position <= 12; position++ {
		node.blocks[position] = blockJSON(position)
	}
	node.head = 12
	live := tasksByName(t, first, blockchainID)["canonical-bitcoin-live"]
	next := int64(0)
	for run := 0; run < 5 && next != 13; run++ {
		if err := live(context.Background()); err != nil {
			t.Fatalf("run Bitcoin live task: %v", err)
		}
		if err := db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
			blockchainID, chainbitcoin.Stream).Row().Scan(&next); err != nil {
			t.Fatal(err)
		}
	}
	if next != 13 {
		t.Fatalf("premise: the scanner's next position is %d, want 13", next)
	}

	config := testConfig("bitcoin-depth-test")
	config.RequiredConfirmations, config.MaxReorgDepth = 5, 4
	restarted, err := bitcoinruntime.New(db, node, network, config)
	if err != nil {
		t.Fatalf("compose the restarted Bitcoin runtime: %v", err)
	}
	if err := restarted.Provision(context.Background()); err != nil {
		t.Fatalf("provision the restarted Bitcoin runtime: %v", err)
	}
	var required int64
	if err := db.Raw(`
		SELECT policy.required_confirmation_count
		  FROM confirmation_policy_heads AS head JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?`, blockchainID).Row().Scan(&required); err != nil || required != 2 {
		t.Fatalf("premise: the policy counts %d (%v), want the 2 the first provisioning wrote", required, err)
	}
	if err := db.Exec(`UPDATE wallet_meta SET history_sync_status = 'completed', history_sync_completed_at = now()
		 WHERE blockchain_id = ?`, blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	confirmation := tasksByName(t, restarted, blockchainID)["canonical-bitcoin-confirmation"]
	if err := confirmation(context.Background()); err != nil {
		t.Fatalf("run Bitcoin confirmation task: %v", err)
	}
	var position int64
	if err := db.Raw(`SELECT position FROM treasury_custody WHERE blockchain_id = ?`, blockchainID).
		Row().Scan(&position); err != nil {
		t.Fatalf("read the treasury's custody: %v", err)
	}
	if position != 8 {
		t.Fatalf("custody is read at %d, want 8: five blocks below the scanner's next, not the policy's two", position)
	}
}

// The gate runs before persistence, so no checkpoint may exist afterwards.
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
				Where("blockchain_id = ? AND stream = ?", blockchainID, chainbitcoin.Stream).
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
		Where("blockchain_id = ? AND stream = ?", blockchainID, chainbitcoin.Stream).
		Count(&checkpoints).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoints != 0 {
		t.Fatalf("checkpoints = %d, want none written for a wrong-network node", checkpoints)
	}
}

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
		{"no confirmations", func(c *bitcoinruntime.Config) {
			c.RequiredConfirmations = 0
		}, "confirmations"},
		{"no reorg bound", func(c *bitcoinruntime.Config) { c.MaxReorgDepth = 0 }, "reorg depth"},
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

	defaults := bitcoinruntime.Config{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: &defaults,
		Lookuper: envconfig.MapLookuper(map[string]string{
			"BITCOIN_CANONICAL_ENABLED": "true",
		}),
	}); err != nil {
		t.Fatalf("load the shipped Bitcoin defaults: %v", err)
	}
	defaults.Owner = "bitcoin-runtime-test"
	if _, err := bitcoinruntime.New(db, node, network, defaults); err != nil {
		t.Fatalf("the shipped Bitcoin defaults are refused: %v", err)
	}

	_, err := bitcoinruntime.New(db, node, bitcoinruntime.Network{
		BlockchainID: blockchainID,
		Reference:    "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f",
	}, testConfig("bitcoin-runtime-test"))
	if err == nil || !strings.Contains(err.Error(), "does not recognise network reference") {
		t.Fatalf("unknown network reference error = %v", err)
	}
}

func TestRuntimeOwnsAGatedDistinctStream(t *testing.T) {
	gated := regexp.MustCompile(`^live:[a-z0-9-]+:canonical:v1$`)
	if !gated.MatchString(chainbitcoin.Stream) {
		t.Fatalf("Bitcoin stream %q is not matched by the migration 31 spend gate",
			chainbitcoin.Stream)
	}
	if chainbitcoin.Stream == "live:evm:canonical:v1" ||
		chainbitcoin.Stream == "live:tron:canonical:v1" {
		t.Fatalf("Bitcoin shares another chain's canonical stream: %q", chainbitcoin.Stream)
	}
}
