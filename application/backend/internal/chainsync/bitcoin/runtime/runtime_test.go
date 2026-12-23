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

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/bitcointest"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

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

// Another branch's block: its hash is not blockHash's, so the scanner sees a reorg at its position.
func branchJSON(position uint64, parent string) string {
	return fmt.Sprintf(`{"hash":"%064x","height":%d,"time":%d,"previousblockhash":%q,"tx":[%s]}`,
		0x2000+position, position, genesisTime+int64(position)*600, parent, coinbaseJSON(position))
}

// The hash a block names, so the node serves whichever branch the test installed.
func hashOf(body string) string {
	var block struct {
		Hash string `json:"hash"`
	}
	if json.Unmarshal([]byte(body), &block) != nil {
		return ""
	}
	return block.Hash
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
	body, known := n.blocks[position]
	if !known {
		return "", fmt.Errorf("block height %d out of range", position)
	}
	return hashOf(body), nil
}

func (n *fakeNode) Block(_ context.Context, hash string, _ int) (json.RawMessage, error) {
	if n.genesis != "" && hash == n.genesis {
		return json.RawMessage(n.blocks[0]), nil
	}
	for _, body := range n.blocks {
		if hashOf(body) == hash {
			return json.RawMessage(body), nil
		}
	}
	return nil, fmt.Errorf("block not found: %s", hash)
}

func (n *fakeNode) StreamBlock(ctx context.Context, hash string, read func(*httpclient.JSONStream) error) error {
	raw, err := n.Block(ctx, hash, 3)
	return bitcointest.Stream(raw, err, read)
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
			Name: "Bitcoin", Symbol: "BTC",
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
	// The scanner stores only tracked-address transactions.
	testutil.SeedCustodyRoot(t, db, uuid.New(), blockchainID, recipientAddress)
	return blockchainID
}

func testConfig(owner string) bitcoinruntime.Config {
	return bitcoinruntime.Config{
		Owner:                 owner,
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

// The runtime holds each block to its network's work, signet's anchor too: an invented one is refused by name and
// nothing is kept.
func TestTheComposedRuntimeReadsNoInventedBlock(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := newFakeNode()
	bundle, err := bitcoinruntime.New(db, node, bitcoinruntime.Network{
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference,
	}, testConfig("bitcoin-runtime-test"))
	if err != nil {
		t.Fatalf("compose Bitcoin runtime: %v", err)
	}
	err = bundle.Provision(context.Background())
	var failure *scan.ReadFailure
	if !errors.As(err, &failure) || failure.Reason != chainbitcoin.NodeBlockUnproven {
		t.Fatalf("provision on an invented anchor = %v, want %s", err, chainbitcoin.NodeBlockUnproven)
	}
	var stored int64
	if err := db.Raw(`SELECT (SELECT count(*) FROM chain_transactions WHERE blockchain_id = ?) +
		(SELECT count(*) FROM chain_blocks WHERE blockchain_id = ?)`, blockchainID, blockchainID).
		Row().Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("%d blocks and transactions kept from an invented anchor, want none", stored)
	}
}

func TestRuntimeProvisionsAndIngestsToAConfirmedBalance(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	// No finalized tag: the scanner anchors behind the reorg window, so the node serves that far back.
	node := newFakeNode()
	bundle, err := bitcoinruntime.New(db, node, bitcoinruntime.Network{
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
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
	if !bundle.Ready() || len(bundle.Tasks()) != 5 {
		t.Fatalf("provisioned Bitcoin runtime tasks = %d, want live, confirmation, watchdog, custody evaluation and retention",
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

	spendHash := txHash(0xdd)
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

// Moves the head to a new policy version, as the console door writes one.
func setCount(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, version, count int64) {
	t.Helper()
	policyID := provisioning.ConfirmationPolicyID(blockchainID, version)
	testutil.MustExec(t, db, `
		INSERT INTO confirmation_policies (id, blockchain_id, version, required_confirmation_count,
			created_by, change_reason, activated_at)
		VALUES (?, ?, ?, ?, 'operator-console', 'a new count', now())`, policyID, blockchainID, version, count)
	testutil.MustExec(t, db, `UPDATE confirmation_policy_heads SET policy_id = ?, policy_version = ?
		 WHERE blockchain_id = ?`, policyID, version, blockchainID)
}

// A restart at depth as the runtime role, whose env count is above it: the stored rows decide.
func restartAt(t *testing.T, db *gorm.DB, node *fakeNode, network bitcoinruntime.Network, depth uint64) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		config := testConfig("bitcoin-depth-test")
		config.RequiredConfirmations, config.MaxReorgDepth = int64(depth)+1, depth
		_, err = bitcoinruntime.New(runtime, node, network, config)
	})
	return err
}

// The spend's state and the count it was detected under; empty before the scanner stores it.
func spendState(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var state string
	if err := db.Raw(`SELECT state || '/' || required_confirmation_count FROM chain_transactions WHERE tx_hash = ?`,
		txHash(0xdd)).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func capturedRefusal(depth uint64, count int64) string {
	return fmt.Sprintf("BITCOIN_CANONICAL_MAX_REORG_DEPTH %d reaches transactions detected under an earlier count of %d",
		depth, count)
}

// Runs the live task until the spend reads want.
func scanUntil(t *testing.T, db *gorm.DB, live func(context.Context) error, want string) {
	t.Helper()
	for run := 0; run < 5 && spendState(t, db) != want; run++ {
		if err := live(context.Background()); err != nil {
			t.Fatalf("run Bitcoin live task: %v", err)
		}
	}
	if got := spendState(t, db); got != want {
		t.Fatalf("premise: the spend is %q, want %q", got, want)
	}
}

// A restart that raises both env values keeps the count the first provisioning stored: the env count alone would let
// the depth reach it, so the stored count decides, and the runtime refuses until the depth is lowered or the count raised.
func TestARestartFollowingReorgsAsDeepAsTheStoredCountIsRefused(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	network := bitcoinruntime.Network{
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
	}
	node := newFakeNode()
	first, err := bitcoinruntime.New(db, node, network, testConfig("bitcoin-depth-test"))
	if err != nil {
		t.Fatalf("compose Bitcoin runtime: %v", err)
	}
	if err := first.Provision(context.Background()); err != nil {
		t.Fatalf("provision Bitcoin runtime: %v", err)
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		compose := func(confirmations int64, depth uint64) error {
			config := testConfig("bitcoin-depth-test")
			config.RequiredConfirmations, config.MaxReorgDepth = confirmations, depth
			_, err := bitcoinruntime.New(runtime, node, network, config)
			return err
		}
		for _, depth := range []uint64{4, 2} {
			want := fmt.Sprintf("BITCOIN_CANONICAL_MAX_REORG_DEPTH %d must be below the 2 confirmations "+
				"the network's confirmation policy requires", depth)
			if err := compose(int64(depth)+1, depth); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("a restart at depth %d over a stored count of 2 = %v, want %q", depth, err, want)
			}
		}
		if err := compose(5, 1); err != nil {
			t.Fatalf("the runbook's exit, a depth below the stored count, is refused: %v", err)
		}
		// The other exit: the count raised above the depth, as the console's door writes it.
		setCount(t, db, blockchainID, 2, 5)
		if err := compose(2, 4); err != nil {
			t.Fatalf("a depth below the raised count of 5 is refused: %v", err)
		}
		if err := compose(9, 5); err == nil || !strings.Contains(err.Error(), "5 must be below the 5 confirmations") {
			t.Fatalf("a depth equal to the raised count = %v, want the refusal", err)
		}
	})
}

// A transaction keeps the count it was detected under, so a raised depth waits until those are deeper than it, even
// once the head's count is above it.
func TestARestartWaitsForTransactionsDetectedUnderALowerCountToPassTheDepth(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	network := bitcoinruntime.Network{
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
	}
	node := newFakeNode()
	first, err := bitcoinruntime.New(db, node, network, testConfig("bitcoin-depth-test"))
	if err != nil {
		t.Fatalf("compose Bitcoin runtime: %v", err)
	}
	if err := first.Provision(context.Background()); err != nil {
		t.Fatalf("provision Bitcoin runtime: %v", err)
	}
	tasks := tasksByName(t, first, blockchainID)
	advance := func(next int64) {
		t.Helper()
		for position := uint64(2); position < uint64(next); position++ {
			if _, ok := node.blocks[position]; !ok {
				node.blocks[position] = blockJSON(position)
			}
		}
		node.head = uint64(next) - 1
		at := int64(0)
		for run := 0; run < 5 && at != next; run++ {
			if err := tasks["canonical-bitcoin-live"](context.Background()); err != nil {
				t.Fatalf("run Bitcoin live task: %v", err)
			}
			if err := db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
				blockchainID, chainbitcoin.Stream).Row().Scan(&at); err != nil {
				t.Fatal(err)
			}
		}
		if err := tasks["canonical-bitcoin-confirmation"](context.Background()); err != nil {
			t.Fatalf("run Bitcoin confirmation task: %v", err)
		}
		if at != next {
			t.Fatalf("premise: the scanner's next position is %d, want %d", at, next)
		}
	}
	spend := func() string { return spendState(t, db) }
	node.blocks[2] = blockJSON(2, spendJSON())
	advance(3)
	if got := spend(); got != "confirming/2" {
		t.Fatalf("premise: the spend is %s, want one confirmation of the 2 it was detected under", got)
	}
	setCount(t, db, blockchainID, 2, 5)

	restart := func(depth uint64) error { return restartAt(t, db, node, network, depth) }
	refused := func(depth uint64) string { return capturedRefusal(depth, 2) }
	for _, depth := range []uint64{4, 2} {
		if err := restart(depth); err == nil || !strings.Contains(err.Error(), refused(depth)) {
			t.Fatalf("depth %d over a spend detected under 2 = %v, want %q", depth, err, refused(depth))
		}
	}
	if err := restart(1); err != nil {
		t.Fatalf("depth 1 below the spend's count of 2 is refused: %v", err)
	}
	// Confirmed at 2 when the scanner reaches 3; a four-deep reorg reaches it until the scanner passes 5.
	advance(6)
	if got := spend(); got != "confirmed/2" {
		t.Fatalf("premise: the spend is %s, want confirmed under the count of 2", got)
	}
	if err := restart(4); err == nil || !strings.Contains(err.Error(), refused(4)) {
		t.Fatalf("depth 4 with the spend four blocks deep = %v, want %q", err, refused(4))
	}
	advance(7)
	if err := restart(4); err != nil {
		t.Fatalf("depth 4 with the spend five blocks deep is refused: %v", err)
	}
	// A rewind lowers the scanner's tip to the spend's block while the node's head stays: a restart then must not
	// leave Bitcoin out, or the scanner never re-imports.
	testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints SET next_position = 3 WHERE blockchain_id = ? AND stream = ?`,
		blockchainID, chainbitcoin.Stream)
	if err := restart(4); err != nil {
		t.Fatalf("depth 4 after a rewind to the spend's block, the node still five blocks above it, is refused: %v", err)
	}
}

// A reverted transaction lands again under the count it was detected under, so it holds a raised depth below that
// count as an unconfirmed one does: else a reorg as deep as that count takes it back once it confirms again.
func TestARestartWaitsForARevertedTransactionDetectedUnderALowerCount(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	network := bitcoinruntime.Network{
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
	}
	node := newFakeNode()
	first, err := bitcoinruntime.New(db, node, network, testConfig("bitcoin-depth-test"))
	if err != nil {
		t.Fatalf("compose Bitcoin runtime: %v", err)
	}
	if err := first.Provision(context.Background()); err != nil {
		t.Fatalf("provision Bitcoin runtime: %v", err)
	}
	live := tasksByName(t, first, blockchainID)["canonical-bitcoin-live"]
	node.blocks[2] = blockJSON(2, spendJSON())
	node.head = 2
	scanUntil(t, db, live, "detected/2")
	// A one-block reorg, which a depth of 1 follows: the longer branch leaves the spend out.
	node.blocks[2] = branchJSON(2, blockHash(1))
	node.blocks[3] = branchJSON(3, hashOf(node.blocks[2]))
	node.head = 3
	scanUntil(t, db, live, "reverted/2")
	setCount(t, db, blockchainID, 2, 5)
	for _, depth := range []uint64{4, 2} {
		if err := restartAt(t, db, node, network, depth); err == nil ||
			!strings.Contains(err.Error(), capturedRefusal(depth, 2)) {
			t.Fatalf("depth %d over a reverted spend detected under 2 = %v, want %q", depth, err, capturedRefusal(depth, 2))
		}
	}
	if err := restartAt(t, db, node, network, 1); err != nil {
		t.Fatalf("depth 1 below the reverted spend's count of 2 is refused: %v", err)
	}
}

// The head names a version, not only a policy: an earlier version under the same id does not decide the depth.
func TestTheDepthIsHeldBelowTheVersionThePolicyHeadNames(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	network := bitcoinruntime.Network{
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
	}
	node := newFakeNode()
	first, err := bitcoinruntime.New(db, node, network, testConfig("bitcoin-depth-test"))
	if err != nil {
		t.Fatalf("compose Bitcoin runtime: %v", err)
	}
	if err := first.Provision(context.Background()); err != nil {
		t.Fatalf("provision Bitcoin runtime: %v", err)
	}
	testutil.NextVersionOfThePolicy(t, db, blockchainID, 6)
	if err := restartAt(t, db, node, network, 5); err != nil {
		t.Fatalf("a depth of 5 below the version in force, 6, is refused: %v", err)
	}
	testutil.NextVersionOfThePolicy(t, db, blockchainID, 3)
	want := "BITCOIN_CANONICAL_MAX_REORG_DEPTH 5 must be below the 3 confirmations"
	if err := restartAt(t, db, node, network, 5); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("a depth of 5 over the version in force, 3 = %v, want %q", err, want)
	}
}

// No depth is below a count of 1, which the console door set before it compared counts with the depth: once the door
// raises the count, the transactions detected under 1 must not leave Bitcoin out for good.
func TestTransactionsDetectedUnderACountOfOneNeverLeaveBitcoinOut(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	network := bitcoinruntime.Network{
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
	}
	node := newFakeNode()
	first, err := bitcoinruntime.New(db, node, network, testConfig("bitcoin-depth-test"))
	if err != nil {
		t.Fatalf("compose Bitcoin runtime: %v", err)
	}
	if err := first.Provision(context.Background()); err != nil {
		t.Fatalf("provision Bitcoin runtime: %v", err)
	}
	setCount(t, db, blockchainID, 2, 1)
	tasks := tasksByName(t, first, blockchainID)
	node.blocks[2] = blockJSON(2, spendJSON())
	node.head = 2
	scanUntil(t, db, tasks["canonical-bitcoin-live"], "detected/1")
	if err := tasks["canonical-bitcoin-confirmation"](context.Background()); err != nil {
		t.Fatalf("run Bitcoin confirmation task: %v", err)
	}
	if got := spendState(t, db); got != "confirmed/1" {
		t.Fatalf("premise: the spend is %q, want confirmed under a count of 1", got)
	}
	want := "BITCOIN_CANONICAL_MAX_REORG_DEPTH 5 must be below the 1 confirmations"
	if err := restartAt(t, db, node, network, 5); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("depth 5 over a stored count of 1 = %v, want %q", err, want)
	}
	setCount(t, db, blockchainID, 3, 6)
	if err := restartAt(t, db, node, network, 5); err != nil {
		t.Fatalf("the door's exit leaves Bitcoin out over a spend detected under 1, one block deep: %v", err)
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
				BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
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
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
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

// No switch: the runtime composes whenever it has a database and a node.
func TestRuntimeRefusesToComposeWithoutItsDatabase(t *testing.T) {
	bundle, err := bitcoinruntime.New(nil, nil, bitcoinruntime.Network{}, bitcoinruntime.Config{})
	if err == nil || !strings.Contains(err.Error(), "requires a database") || bundle != nil {
		t.Fatalf("Bitcoin runtime without a database = %v, %v", bundle, err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a nil Bitcoin bundle reported readiness or tasks")
	}
}

func TestRuntimeRefusesUnsafeConfiguration(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := newFakeNode()
	network := bitcoinruntime.Network{
		BlockchainID: blockchainID, Reference: bitcoinruntime.SignetReference, TestBlocksWithoutProof: true,
	}

	for _, test := range []struct {
		name   string
		mutate func(*bitcoinruntime.Config)
		want   string
	}{
		{"no lease owner", func(c *bitcoinruntime.Config) { c.Owner = "" }, "lease owner"},
		{"no confirmations", func(c *bitcoinruntime.Config) {
			c.RequiredConfirmations = 0
		}, "correct BITCOIN_CANONICAL_CONFIRMATIONS and recreate the api"},
		{"no reorg bound", func(c *bitcoinruntime.Config) {
			c.MaxReorgDepth = 0
		}, "correct BITCOIN_CANONICAL_MAX_REORG_DEPTH and recreate the api"},
		// A key of digits pasted there: named, never quoted.
		{"a reorg bound past the ceiling", func(c *bitcoinruntime.Config) {
			c.MaxReorgDepth = 2525839104729384710
		}, "correct BITCOIN_CANONICAL_MAX_REORG_DEPTH and recreate the api"},
		{"reorg window reaches confirmed coins", func(c *bitcoinruntime.Config) {
			c.RequiredConfirmations, c.MaxReorgDepth = 6, 6
		}, "6 must be below BITCOIN_CANONICAL_CONFIRMATIONS 6: lower the depth, or raise the count, and recreate"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := testConfig("bitcoin-runtime-test")
			test.mutate(&config)
			_, err := bitcoinruntime.New(db, node, network, config)
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "2525839") {
				t.Fatalf("error = %v, want one mentioning %q", err, test.want)
			}
		})
	}

	defaults := bitcoinruntime.Config{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target:   &defaults,
		Lookuper: envconfig.MapLookuper(map[string]string{}),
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
		t.Fatalf("Bitcoin stream %q is not matched by the schema's spend gate",
			chainbitcoin.Stream)
	}
	if chainbitcoin.Stream == "live:evm:canonical:v1" ||
		chainbitcoin.Stream == "live:tron:canonical:v1" {
		t.Fatalf("Bitcoin shares another chain's canonical stream: %q", chainbitcoin.Stream)
	}
}
