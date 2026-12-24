package runtime_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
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

type fakeNode struct {
	head   int64
	blocks map[int64]*api.BlockExtention
	infos  map[int64][]*core.TransactionInfo
}

func (n *fakeNode) GetNowBlock(context.Context) (*api.BlockExtention, error) {
	return n.blocks[n.head], nil
}

func (n *fakeNode) GetBlockByNum(_ context.Context, number int64) (*api.BlockExtention, error) {
	block, ok := n.blocks[number]
	if !ok {
		return nil, fmt.Errorf("no Tron block %d", number)
	}
	return block, nil
}

func (n *fakeNode) GetTransactionInfoByBlockNum(
	_ context.Context, number int64,
) ([]*core.TransactionInfo, error) {
	return n.infos[number], nil
}

func hash(seed byte) []byte {
	raw := make([]byte, 32)
	raw[31] = seed
	return raw
}

func addressBytes(seed byte) []byte {
	raw := make([]byte, 21)
	raw[0] = 0x41
	raw[20] = seed
	return raw
}

func tronTestAddress(seed byte) string {
	parsed, err := tronaddress.NewTronAddressFromBytes(addressBytes(seed))
	if err != nil {
		panic(err)
	}
	return parsed.String()
}

// Bare lowercase hex, the spelling Tron itself uses and internal/chainhash stores.
func tronTestHash(seed int) string { return fmt.Sprintf("%064x", seed) }

func block(number int64, id, parent byte, txs ...*api.TransactionExtention) *api.BlockExtention {
	// Any non-zero bytes root a listed block: the scanner refuses transactions under an empty block's zero root.
	var root []byte
	if len(txs) > 0 {
		root = hash(0x7e)
	}
	return &api.BlockExtention{
		Blockid: hash(id),
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{
			Number: number, ParentHash: hash(parent), TxTrieRoot: root,
			Timestamp: time.Now().UTC().Add(-time.Minute).UnixMilli(),
		}},
		Transactions: txs,
	}
}

// Provision verifies the network by the genesis id's last four bytes, so zeros would be refused.
func genesisID(t *testing.T, reference string) []byte {
	t.Helper()
	suffix, err := hex.DecodeString(strings.TrimPrefix(reference, "0x"))
	if err != nil || len(suffix) != 4 {
		t.Fatalf("network reference %q is not four hex bytes: %v", reference, err)
	}
	id := make([]byte, 32)
	copy(id[28:], suffix)
	return id
}

func nileChain(t *testing.T) map[int64]*api.BlockExtention {
	t.Helper()
	genesis := block(0, 0, 0xff)
	genesis.Blockid = genesisID(t, tronruntime.NileReference)
	// Block 1's parent must be the genesis id: the scanner walks the parent chain.
	next := block(1, 1, 0)
	next.BlockHeader.RawData.ParentHash = genesis.Blockid
	return map[int64]*api.BlockExtention{0: genesis, 1: next}
}

func transfer(t *testing.T, txSeed, from, to byte, sun int64) *api.TransactionExtention {
	t.Helper()
	body, err := proto.Marshal(&core.TransferContract{
		OwnerAddress: addressBytes(from), ToAddress: addressBytes(to), Amount: sun,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &api.TransactionExtention{
		Txid: hash(txSeed),
		Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type:      core.Transaction_Contract_TransferContract,
				Parameter: &anypb.Any{Value: body},
			}}},
			Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
		},
	}
}

// A network that already confirms at 2, so a test needs few blocks.
func seedNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	blockchainID := seedNewNetwork(t, db)
	testutil.SeedConfirmationPolicy(t, db, blockchainID, 2)
	return blockchainID
}

func seedNewNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	rows := []any{
		&models.Coin{
			ID: coinID, Code: "trx-" + coinID.String(),
			Name: "Tronix", Symbol: "TRX",
		},
		&models.Chain{
			ID: chainID, Code: "tron-" + chainID.String(),
			Name: "Tron", Symbol: "TRX", NativeCoinID: &coinID, IsActive: true,
		},
		&models.Blockchain{
			ID: blockchainID, ChainID: chainID, Name: "Tron runtime test",
			Symbol: "TRX", Network: models.BlockchainNetwork(models.TronTestnetNile),
		},
	}
	for _, row := range rows {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed Tron network %T: %v", row, err)
		}
	}
	return blockchainID
}

func testConfig(owner string) tronruntime.Config {
	return tronruntime.Config{
		Owner: owner, MaxReorgDepth: 16,
	}
}

func TestRuntimeProvisionsAndIngestsToAConfirmedBalance(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	// No finalized tag: the scanner anchors behind the reorg window, so the node serves that far back.
	node := &fakeNode{
		head:   1,
		blocks: nileChain(t),
		infos:  map[int64][]*core.TransactionInfo{0: {}, 1: {}},
	}
	bundle, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: blockchainID, Reference: tronruntime.NileReference,
	}, testConfig("tron-runtime-test"))
	if err != nil {
		t.Fatalf("compose Tron runtime: %v", err)
	}
	if bundle == nil {
		t.Fatal("enabled Tron runtime composed nothing")
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("unprovisioned Tron runtime contributed tasks")
	}

	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision Tron runtime: %v", err)
	}
	if !bundle.Ready() || len(bundle.Tasks()) != 5 {
		t.Fatalf("provisioned Tron runtime tasks = %d, want live, confirmation, watchdog, custody evaluation and retention",
			len(bundle.Tasks()))
	}

	var identity models.ChainRuntimeIdentity
	if err := db.First(&identity, "blockchain_id = ?", blockchainID).Error; err != nil {
		t.Fatalf("load Tron runtime identity: %v", err)
	}
	if identity.Namespace != tronruntime.Namespace ||
		identity.Reference != tronruntime.NileReference {
		t.Fatalf("Tron CAIP-2 identity = %s:%s", identity.Namespace, identity.Reference)
	}
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	var asset models.CanonicalAsset
	if err := db.First(&asset, "id = ?", assetID).Error; err != nil {
		t.Fatalf("load Tron canonical asset: %v", err)
	}
	if asset.Decimals == nil || *asset.Decimals != tronruntime.NativeDecimals {
		t.Fatalf("Tron native decimals = %v, want 6", asset.Decimals)
	}

	// The scanner stores only tracked-address transactions.
	testutil.SeedCustodyRoot(t, db, uuid.New(), blockchainID, tronTestAddress(0x22))
	node.blocks[2] = block(2, 2, 1, transfer(t, 0x21, 0x11, 0x22, 4_000_000))
	node.infos[2] = []*core.TransactionInfo{{
		Id: hash(0x21), Fee: 1100, Result: core.TransactionInfo_SUCESS,
	}}
	node.blocks[3] = block(3, 3, 2)
	node.infos[3] = []*core.TransactionInfo{}
	node.blocks[4] = block(4, 4, 3)
	node.infos[4] = []*core.TransactionInfo{}
	node.head = 4

	tasksByName := map[string]func(context.Context) error{}
	for _, task := range bundle.Tasks() {
		tasksByName[strings.SplitN(task.Name, "-"+blockchainID.String(), 2)[0]] = task.Do
	}
	if err := tasksByName["canonical-tron-live"](context.Background()); err != nil {
		t.Fatalf("run Tron live task: %v", err)
	}

	txHash := tronTestHash(0x21)
	var transaction models.ChainTransaction
	if err := db.First(&transaction,
		"blockchain_id = ? AND tx_hash = ?", blockchainID, txHash).Error; err != nil {
		t.Fatalf("load ingested Tron transaction: %v", err)
	}
	if transaction.RawFee == nil || *transaction.RawFee != "1100" ||
		transaction.Fee == nil || transaction.Fee.String() != "0.0011" {
		t.Fatalf("Tron fee = %v sun, %v TRX, want 1100 and 0.0011", transaction.RawFee, transaction.Fee)
	}
	var effects []string
	if err := db.Raw(`
		SELECT effect.kind || ' ' || effect.address || ' ' || effect.raw_amount
		  FROM chain_effects effect
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ?
		 ORDER BY effect.raw_amount::numeric`, transaction.ID).Scan(&effects).Error; err != nil {
		t.Fatal(err)
	}
	sender, payee := tronTestAddress(0x11), tronTestAddress(0x22)
	if want := []string{
		"balance_delta " + sender + " -4000000", "fee " + sender + " -1100", "balance_delta " + payee + " 4000000",
	}; !slices.Equal(effects, want) {
		t.Fatalf("Tron effects = %q, want %q", effects, want)
	}

	if err := tasksByName["canonical-tron-confirmation"](context.Background()); err != nil {
		t.Fatalf("run Tron confirmation task: %v", err)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed {
		t.Fatalf("Tron transaction state = %s, want confirmed", transaction.State)
	}

	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("re-provision Tron runtime: %v", err)
	}
}

// No switch: the runtime composes whenever it has a database and a node.
func TestRuntimeRefusesToComposeWithoutItsDatabase(t *testing.T) {
	bundle, err := tronruntime.New(nil, nil, tronruntime.Network{}, tronruntime.Config{})
	if err == nil || !strings.Contains(err.Error(), "requires a database") || bundle != nil {
		t.Fatalf("Tron runtime without a database = %v, %v", bundle, err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a nil Tron bundle reported readiness or tasks")
	}
}

func TestRuntimeRefusesUnsafeConfiguration(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &fakeNode{
		head:   1,
		blocks: nileChain(t),
		infos:  map[int64][]*core.TransactionInfo{0: {}, 1: {}},
	}
	network := tronruntime.Network{
		BlockchainID: blockchainID, Reference: tronruntime.NileReference,
	}

	for _, test := range []struct {
		name   string
		mutate func(*tronruntime.Config)
		want   string
	}{
		{"no lease owner", func(c *tronruntime.Config) { c.Owner = "" }, "lease owner"},
		{"no reorg bound", func(c *tronruntime.Config) { c.MaxReorgDepth = 0 }, "reorg depth"},
		{"a rewind deeper than the absence proofs trust", func(c *tronruntime.Config) {
			c.MaxReorgDepth = chaintron.AbsenceProofDepth + 1
		}, "the depth the absence proofs trust"},
		{"a pass that names no block", func(c *tronruntime.Config) {
			c.PassUnreadable = fmt.Sprintf("%064x", 0x31)
		}, "TRON_CANONICAL_PASS_UNREADABLE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := testConfig("tron-runtime-test")
			test.mutate(&config)
			_, err := tronruntime.New(db, node, network, config)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want one mentioning %q", err, test.want)
			}
		})
	}
	deepest := testConfig("tron-runtime-test")
	deepest.MaxReorgDepth = chaintron.AbsenceProofDepth
	if _, err := tronruntime.New(db, node, network, deepest); err != nil {
		t.Fatalf("a rewind exactly as deep as the absence proofs trust was refused: %v", err)
	}

	_, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: blockchainID, Reference: "0xdeadbeef",
	}, testConfig("tron-runtime-test"))
	if err == nil || !strings.Contains(err.Error(), "does not recognise network reference") {
		t.Fatalf("unknown network reference error = %v", err)
	}
}

func TestRuntimeOwnsADistinctStream(t *testing.T) {
	if chaintron.Stream == "live:evm:canonical:v1" {
		t.Fatal("Tron shares the EVM canonical stream")
	}
	if !strings.HasPrefix(chaintron.Stream, "live:tron:") {
		t.Fatalf("Tron stream = %q", chaintron.Stream)
	}
}

func TestProvisionRefusesANodeOnAnotherNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	// A node serving Nile, configured as if it were mainnet.
	node := &fakeNode{
		head:   1,
		blocks: nileChain(t),
		infos:  map[int64][]*core.TransactionInfo{0: {}, 1: {}},
	}
	bundle, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: blockchainID, Reference: tronruntime.MainnetReference,
	}, testConfig("tron-wrong-network"))
	if err != nil {
		t.Fatalf("compose Tron runtime: %v", err)
	}

	err = bundle.Provision(context.Background())
	if !errors.Is(err, tronruntime.ErrNetworkMismatch) {
		t.Fatalf("provision returned %v, want ErrNetworkMismatch", err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a runtime that refused its node still contributed tasks")
	}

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
