package runtime_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	tronlive "fiatless/internal/chainsync/tron/live"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"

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

// fakeNode serves a small synthetic Tron chain. The runtime is exercised
// against it exactly as it would run against a real node.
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

func block(number int64, id, parent byte, txs ...*api.TransactionExtention) *api.BlockExtention {
	return &api.BlockExtention{
		Blockid: hash(id),
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{
			Number: number, ParentHash: hash(parent),
			Timestamp: time.Now().UTC().Add(-time.Minute).UnixMilli(),
		}},
		Transactions: txs,
	}
}

// genesisID builds a block id that actually identifies a Tron network.
//
// Tron's network identifier IS the last four bytes of the genesis block id, and
// Provision now verifies it before writing anything durable. A fixture whose
// genesis is 32 zero bytes describes a node on no network at all, so it is not a
// shortcut — it is a node the runtime is right to refuse.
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

// nileChain is a two-block Nile chain whose genesis identifies the network and
// whose block 1 actually descends from it.
func nileChain(t *testing.T) map[int64]*api.BlockExtention {
	t.Helper()
	genesis := block(0, 0, 0xff)
	genesis.Blockid = genesisID(t, tronruntime.NileReference)
	// Block 1's parent must be the genesis id, not hash(0): the scanner walks the
	// parent chain, so a fixture that changed one without the other would test a
	// chain that does not connect.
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

func seedNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	rows := []any{
		&models.Coin{
			ID: coinID, Code: "trx-" + coinID.String(),
			Name: "Tronix", Symbol: "TRX", IsActive: true,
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
		Enabled: true, Owner: owner,
		RequiredConfirmations: 2, MaxReorgDepth: 16,
		ScannerPollInterval: time.Second, ScannerDrainTimeout: 10 * time.Second,
		ScannerLeaseDuration: time.Minute, ScannerStaleAfter: 5 * time.Minute,
		LiveDrainMaxSteps:        10,
		ConfirmationPollInterval: time.Second, ConfirmationTimeout: 10 * time.Second,
		ConfirmationDrainMaxTransactions: 50,
		WatchdogPollInterval:             30 * time.Second, WatchdogTimeout: 30 * time.Second,
	}
}

// TestRuntimeProvisionsAndIngestsToAConfirmedBalance is the whole Tron deposit
// path: the runtime seeds its own canonical configuration, establishes a
// checkpoint, ingests a block from the node, and drives the transaction to
// confirmed — all on machinery shared with EVM.
func TestRuntimeProvisionsAndIngestsToAConfirmedBalance(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	// Tron reports no finalized tag, so the scanner deliberately anchors behind
	// the accepted reorg window rather than at the head. The node therefore has
	// to serve that far back.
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
	if !bundle.Ready() || len(bundle.Tasks()) != 3 {
		t.Fatalf("provisioned Tron runtime tasks = %d, want live, confirmation and watchdog",
			len(bundle.Tasks()))
	}

	// The seeder must have written the canonical configuration this runtime reads.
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

	// Now give the node a real transfer and run the live task. The drain walks
	// from the anchor to the head in one invocation.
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

	txHash := "0x" + fmt.Sprintf("%064x", 0x21)
	var transaction models.ChainTransaction
	if err := db.First(&transaction,
		"blockchain_id = ? AND tx_hash = ?", blockchainID, txHash).Error; err != nil {
		t.Fatalf("load ingested Tron transaction: %v", err)
	}

	// Two more blocks are already ingested above the transfer, so the
	// confirmation task can satisfy the two-confirmation policy.
	if err := tasksByName["canonical-tron-confirmation"](context.Background()); err != nil {
		t.Fatalf("run Tron confirmation task: %v", err)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed {
		t.Fatalf("Tron transaction state = %s, want confirmed", transaction.State)
	}

	// Provisioning is idempotent: a restart must not attempt to rewrite an
	// immutable identity or allowlist revision.
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("re-provision Tron runtime: %v", err)
	}
}

// TestRuntimeIsDisabledByDefault proves a deployment that has not opted in
// composes nothing at all, so an unconfigured Tron cannot start scanning.
func TestRuntimeIsDisabledByDefault(t *testing.T) {
	bundle, err := tronruntime.New(nil, nil, tronruntime.Network{}, tronruntime.Config{})
	if err != nil || bundle != nil {
		t.Fatalf("disabled Tron runtime = %v, %v", bundle, err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a nil Tron bundle reported readiness or tasks")
	}
	if err := bundle.Provision(context.Background()); !errors.Is(err, tronruntime.ErrDisabled) {
		t.Fatalf("provisioning a disabled runtime = %v", err)
	}
}

// TestRuntimeRefusesUnsafeConfiguration proves the relationships that can lose
// money or stall the cursor are enforced at startup, not discovered mid-block.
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
		{"drain outlives its lease", func(c *tronruntime.Config) {
			c.ScannerDrainTimeout = c.ScannerLeaseDuration
		}, "shorter than"},
		{"stale threshold below poll", func(c *tronruntime.Config) {
			c.ScannerStaleAfter = c.ScannerPollInterval
		}, "must exceed"},
		{"unbounded live drain", func(c *tronruntime.Config) { c.LiveDrainMaxSteps = 0 }, "DRAIN_MAX_STEPS"},
		{"no confirmations", func(c *tronruntime.Config) { c.RequiredConfirmations = 0 }, "confirmations"},
		{"no reorg bound", func(c *tronruntime.Config) { c.MaxReorgDepth = 0 }, "reorg depth"},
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

	// An unrecognised network reference is refused too: a wrong CAIP-2 identity
	// would be written to an immutable row.
	_, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: blockchainID, Reference: "0xdeadbeef",
	}, testConfig("tron-runtime-test"))
	if err == nil || !strings.Contains(err.Error(), "does not recognise network reference") {
		t.Fatalf("unknown network reference error = %v", err)
	}
}

// TestRuntimeOwnsADistinctStream proves Tron and EVM cursors cannot collide.
func TestRuntimeOwnsADistinctStream(t *testing.T) {
	if tronlive.Stream == "live:evm:canonical:v1" {
		t.Fatal("Tron shares the EVM canonical stream")
	}
	if !strings.HasPrefix(tronlive.Stream, "live:tron:") {
		t.Fatalf("Tron stream = %q", tronlive.Stream)
	}
}

// TestProvisionRefusesANodeOnAnotherNetwork closes a fail-open that nothing else
// on the path catches.
//
// A mainnet-configured deployment pointed at Nile — a copy-pasted node URL, or a
// node restarted against the wrong network — would provision a mainnet CAIP-2
// identity, ingest Nile's blocks into it, and credit testnet TRX as real
// deposits. There is no error anywhere in that sequence, and the identity row is
// immutable once written, so the check has to run BEFORE anything durable exists.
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

	// Nothing durable may survive the refusal. The CAIP-2 identity in particular
	// is immutable, so writing it before the check would be unrecoverable.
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
