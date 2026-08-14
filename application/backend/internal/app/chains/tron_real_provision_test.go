package chains

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/pkg/proto/tron/api"
	"fiatless/pkg/proto/tron/core"

	"github.com/sethvargo/go-envconfig"
	"google.golang.org/grpc"
	"gorm.io/gorm"
)

// tronCompositionMnemonic is a throwaway BIP-39 phrase; Init returns "not
// enabled" without one, so a fixture without it would pass by never running the
// code it claims to cover.
const tronCompositionMnemonic = "test test test test test test test test test test test junk"

// tronCompositionNode is a real gRPC server on loopback, because the chain
// module builds its own client from TRON_NODE_ADDRESS. Handing the runtime a Go
// value implementing tron.RPC would skip the dial, the transport gate and the
// client this deployment actually uses.
type tronCompositionNode struct {
	api.UnimplementedWalletServer
	blocks map[int64]*api.BlockExtention
	head   int64
}

func (n *tronCompositionNode) GetNowBlock2(
	context.Context, *api.EmptyMessage,
) (*api.BlockExtention, error) {
	return n.blocks[n.head], nil
}

func (n *tronCompositionNode) GetBlockByNum2(
	_ context.Context, request *api.NumberMessage,
) (*api.BlockExtention, error) {
	block, ok := n.blocks[request.GetNum()]
	if !ok {
		// A node that does not have the block answers with an empty extension,
		// exactly as a pruning node does, rather than an error.
		return &api.BlockExtention{}, nil
	}
	return block, nil
}

func (n *tronCompositionNode) GetTransactionInfoByBlockNum(
	context.Context, *api.NumberMessage,
) (*api.TransactionInfoList, error) {
	return &api.TransactionInfoList{}, nil
}

// startTronCompositionNode serves the Nile chain a testnet Tron composition
// expects and returns its loopback address.
func startTronCompositionNode(t *testing.T, reference string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the Tron node: %v", err)
	}
	// Tron's network identity IS the last four bytes of the genesis block id, and
	// Provision verifies it before writing the immutable CAIP-2 row. A genesis of
	// 32 zero bytes describes a node on no network at all — one the runtime is
	// right to refuse — so the fixture builds the real Nile identifier.
	suffix, err := hex.DecodeString(strings.TrimPrefix(reference, "0x"))
	if err != nil || len(suffix) != 4 {
		t.Fatalf("decode the network reference %q: %v", reference, err)
	}
	genesisID := make([]byte, 32)
	copy(genesisID[28:], suffix)
	header := func(number int64, parent []byte) *core.BlockHeader {
		return &core.BlockHeader{RawData: &core.BlockHeaderRaw{
			Number: number, ParentHash: parent,
			Timestamp: time.Now().UTC().Add(-time.Minute).UnixMilli(),
		}}
	}
	nextID := make([]byte, 32)
	nextID[31] = 1
	node := &tronCompositionNode{head: 1, blocks: map[int64]*api.BlockExtention{
		0: {Blockid: genesisID, BlockHeader: header(0, make([]byte, 32))},
		1: {Blockid: nextID, BlockHeader: header(1, genesisID)},
	}}
	server := grpc.NewServer()
	api.RegisterWalletServer(server, node)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String()
}

// provisionTronChain runs the real startup sequence: environment through
// envconfig, Init with a real gRPC client and wallet manager, then Provision
// against a real database and that node.
func provisionTronChain(
	t *testing.T, db *gorm.DB, nodeAddress string, overrides map[string]string,
) (*tronChain, error) {
	t.Helper()
	chain := loadTronChain(t, db, nodeAddress, overrides, config.ModeTestnet)
	return chain, chain.Provision(context.Background())
}

// loadTronChain stops one step short of Provision and takes the process mode
// explicitly, because a MAINNET arm has to seed the custody binding between Init
// and Provision: mainnet never invents one (provisioning.ErrSignerBindingRequired)
// and the binding is derived from the wallet manager Init builds.
func loadTronChain(
	t *testing.T, db *gorm.DB, nodeAddress string, overrides map[string]string, mode config.Mode,
) *tronChain {
	t.Helper()
	environment := map[string]string{
		"TRON_WALLET_MNEMONIC":        tronCompositionMnemonic,
		"TRON_NODE_ADDRESS":           nodeAddress,
		"TRON_CANONICAL_ENABLED":      "true",
		"TRON_CHECKPOINT_MAXIMUM_AGE": "1h",
	}
	for name, value := range overrides {
		environment[name] = value
	}
	chain := &tronChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(), Lookuper: envconfig.MapLookuper(environment),
	}); err != nil {
		t.Fatalf("process Tron configuration: %v", err)
	}
	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: mode,
		DB: db, Repos: repositories.NewRepositories(db),
	})
	if err != nil || !enabled {
		t.Fatalf("initialize the Tron chain: enabled=%v err=%v", enabled, err)
	}
	return chain
}

// TestTronProvisionComposesItsCanonicalRuntime is R0's positive composition case
// for Tron: env → Init → Provision, over a real dialled node.
func TestTronProvisionComposesItsCanonicalRuntime(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionTronChain(t, db, startTronCompositionNode(t, tronruntime.NileReference), nil)
	if err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	networkID := constants.GetTronBlockchainID(models.TronTestnetNile)
	var identity models.ChainRuntimeIdentity
	if err := db.First(&identity, "blockchain_id = ?", networkID).Error; err != nil {
		t.Fatalf("load the provisioned Tron runtime identity: %v", err)
	}
	if identity.Namespace != tronruntime.Namespace ||
		identity.Reference != tronruntime.NileReference {
		t.Fatalf("Tron CAIP-2 identity = %s:%s, want %s:%s", identity.Namespace,
			identity.Reference, tronruntime.Namespace, tronruntime.NileReference)
	}
	requireTask(t, taskNames(chain), "canonical-tron-live-")
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the composed schedule failed its own coverage check: %v", err)
	}
}

// TestTronRefusesANodeOnAnotherNetwork is the negative half. The CAIP-2 row is
// immutable once written, so a node serving another Tron network must be refused
// before provisioning writes it — otherwise a deployment pointed at the wrong
// network records a permanent identity over another chain's data and credits
// worthless TRX as real deposits.
func TestTronRefusesANodeOnAnotherNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	// A real, well-formed genesis — Shasta's — served to a Nile runtime. An
	// invented value would be refused as a malformed identifier instead, which
	// passes an "it was refused" assertion while proving nothing.
	node := startTronCompositionNode(t, tronruntime.ShastaReference)

	chain, err := provisionTronChain(t, db, node, nil)
	if !errors.Is(err, tronruntime.ErrNetworkMismatch) {
		t.Fatalf("provisioning against another network's node = %v, want %v",
			err, tronruntime.ErrNetworkMismatch)
	}
	if chain.bundle != nil {
		t.Fatal("the refused runtime was still retained on the chain")
	}
	var identities int64
	if err := db.Raw(`SELECT count(*) FROM chain_runtime_identities`).
		Scan(&identities).Error; err != nil {
		t.Fatalf("count provisioned identities: %v", err)
	}
	if identities != 0 {
		t.Fatalf("the refused runtime wrote %d immutable identity rows", identities)
	}
}
