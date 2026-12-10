package chains

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/wallets/tron"
	"github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"
	"github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"

	"github.com/sethvargo/go-envconfig"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
)

// Without a mnemonic Init returns "not enabled" and nothing under test runs.
var tronCompositionMnemonic = testutil.PrivateMnemonic

// A real gRPC server: a Go stub would skip the dial, the transport gate and the real client.
type tronCompositionNode struct {
	api.UnimplementedWalletServer
	blocks map[int64]*api.BlockExtention
	// Each block's transaction records; none when absent.
	infos map[int64][]*core.TransactionInfo
	head  int64
	// java-tron's vm.supportConstant is false.
	noConstantCalls bool
	// By address bytes; an absent one is an account the chain never created.
	accounts map[string]*core.Account
}

func (n *tronCompositionNode) GetAccount(_ context.Context, request *core.Account) (*core.Account, error) {
	if account, ok := n.accounts[string(request.GetAddress())]; ok {
		return account, nil
	}
	return &core.Account{}, nil
}

func (n *tronCompositionNode) GetNodeInfo(context.Context, *api.EmptyMessage) (*core.NodeInfo, error) {
	return &core.NodeInfo{ConfigNodeInfo: &core.NodeInfo_ConfigNodeInfo{SupportConstant: !n.noConstantCalls}}, nil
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
		// As a pruning node does: an empty extension, not an error.
		return &api.BlockExtention{}, nil
	}
	return block, nil
}

func (n *tronCompositionNode) GetTransactionInfoByBlockNum(
	_ context.Context, request *api.NumberMessage,
) (*api.TransactionInfoList, error) {
	return &api.TransactionInfoList{TransactionInfo: n.infos[request.GetNum()]}, nil
}

func startTronCompositionNode(t *testing.T, reference string, options ...grpc.ServerOption) string {
	t.Helper()
	return startTronNode(t, reference, false, options...)
}

func startTronNode(t *testing.T, reference string, noConstantCalls bool, options ...grpc.ServerOption) string {
	t.Helper()
	node := tronNodeAt(t, reference)
	node.noConstantCalls = noConstantCalls
	return serveTronNode(t, node, options...)
}

// A genesis block and its child, a block id's last byte its height.
func tronNodeAt(t *testing.T, reference string) *tronCompositionNode {
	t.Helper()
	// Tron's network identity is the genesis id's last four bytes, so the fixture builds a real one.
	suffix, err := hex.DecodeString(strings.TrimPrefix(reference, "0x"))
	if err != nil || len(suffix) != 4 {
		t.Fatalf("decode the network reference %q: %v", reference, err)
	}
	genesisID := make([]byte, 32)
	copy(genesisID[28:], suffix)
	nextID := make([]byte, 32)
	nextID[31] = 1
	return &tronCompositionNode{head: 1, blocks: map[int64]*api.BlockExtention{
		0: {Blockid: genesisID, BlockHeader: tronHeader(0, make([]byte, 32))},
		1: {Blockid: nextID, BlockHeader: tronHeader(1, genesisID)},
	}}
}

func tronHeader(number int64, parent []byte) *core.BlockHeader {
	return &core.BlockHeader{RawData: &core.BlockHeaderRaw{
		Number: number, ParentHash: parent,
		Timestamp: time.Now().UTC().Add(-time.Minute).UnixMilli(),
	}}
}

// Built in full before it serves: the server reads the node from its own goroutines.
func serveTronNode(t *testing.T, node api.WalletServer, options ...grpc.ServerOption) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the Tron node: %v", err)
	}
	server := grpc.NewServer(options...)
	api.RegisterWalletServer(server, node)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String()
}

// A node Provision cannot read is named by its settings, the TLS choice with them, and never by an address's user info.
func TestAnUnreadableTronNodeIsNamedByItsSettings(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := startTronCompositionNode(t, tronruntime.NileReference)
	for name, scenario := range map[string]struct {
		overrides map[string]string
		want      string
	}{
		"TLS asked of a node that speaks none": {map[string]string{"TRON_NODE_TLS": "true"}, "TRON_NODE_TLS, now true,"},
		"an address carrying user info": {
			map[string]string{"TRON_NODE_ADDRESS": "node-user:node-secret@" + node}, "<user info>@127.0.0.1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			chain := loadTronChain(t, db, node, scenario.overrides, config.ModeTestnet)
			t.Cleanup(func() { _ = chain.Close() })
			err := chain.Provision(context.Background())
			const named = "the node at TRON_NODE_ADDRESS (TLS per TRON_NODE_TLS) could not be read: read Tron genesis block: "
			if err == nil || !strings.HasPrefix(err.Error(), named) || !strings.Contains(err.Error(), scenario.want) ||
				!strings.Contains(err.Error(), "Tron nile node") || strings.Contains(err.Error(), "node-secret") ||
				!strings.Contains(err.Error(), "then recreate the api with the new environment") {
				t.Fatalf("Provision = %v, want it to start %q, name %q and the network, and quote no user info",
					err, named, scenario.want)
			}
		})
	}
}

func TestOnlyTheUserInfoOfAnAddressIsCut(t *testing.T) {
	t.Parallel()
	quoted := errors.New(`invalid target address user:secret@127.0.0.1:1, error info: address user:secret@127.0.0.1:1:443`)
	for address, want := range map[string]string{
		"user:secret@127.0.0.1:1": `invalid target address <user info>@127.0.0.1:1, error info: address ` +
			`<user info>@127.0.0.1:1:443`,
		"passthrough:///user:secret@127.0.0.1:1": `invalid target address <user info>@127.0.0.1:1, error info: ` +
			`address <user info>@127.0.0.1:1:443`,
		"@127.0.0.1:1": quoted.Error(),
	} {
		if got := withoutUserInfo(quoted, address).Error(); got != want {
			t.Fatalf("for %q the error reads %q, want %q", address, got, want)
		}
	}
	if !errors.Is(withoutUserInfo(quoted, "127.0.0.1:1"), quoted) {
		t.Fatal("an address with no user info lost the error chain a caller reads the gRPC status from")
	}
}

// Wherever the node stops answering, Provision ends at one read's bound, so startup leaves Tron out instead of waiting.
func TestTronProvisionOnANodeThatStopsAnsweringEndsAtTheReadBound(t *testing.T) {
	bound := scan.ProvisionReadTimeout
	t.Cleanup(func() { scan.ProvisionReadTimeout = bound })
	scan.ProvisionReadTimeout = time.Second
	// The genesis read that proves the network, then the bootstrap head.
	for _, answers := range []int64{0, 1} {
		t.Run(fmt.Sprintf("after %d answers", answers), func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			var asked atomic.Int64
			stops := grpc.UnaryInterceptor(func(
				ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
			) (any, error) {
				if asked.Add(1) > answers {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return handler(ctx, request)
			})
			chain := loadTronChain(t, db, startTronCompositionNode(t, tronruntime.NileReference, stops), nil,
				config.ModeTestnet)
			provisioned := make(chan error, 1)
			go func() { provisioned <- chain.Provision(context.Background()) }()
			select {
			case err := <-provisioned:
				if status.Code(err) != codes.DeadlineExceeded && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Provision ended with %v, want its read's deadline", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Provision still waits on a node that stopped answering")
			}
			if asked.Load() != answers+1 {
				t.Fatalf("the node was asked %d times, want %d: the stop did not land where meant", asked.Load(), answers+1)
			}
		})
	}
}

func provisionTronChain(
	t *testing.T, db *gorm.DB, nodeAddress string, overrides map[string]string,
) (*tronChain, error) {
	t.Helper()
	chain := loadTronChain(t, db, nodeAddress, overrides, config.ModeTestnet)
	return chain, chain.Provision(context.Background())
}

// Stops before Provision, so a caller can stage rows, such as a reviewed custody binding, in between.
func loadTronChain(
	t *testing.T, db *gorm.DB, nodeAddress string, overrides map[string]string, mode config.Mode,
) *tronChain {
	t.Helper()
	environment := map[string]string{
		"TRON_WALLET_MNEMONIC": tronCompositionMnemonic,
		"TRON_NODE_ADDRESS":    nodeAddress,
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

func TestTronProvisionComposesItsCanonicalRuntime(t *testing.T) {
	t.Parallel()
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

// Composition closes each retry's copy and every chain it leaves out: no Tron channel may stay open after Close.
func TestAClosedTronChainLeavesNoChannelOpen(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := startTronCompositionNode(t, tronruntime.NileReference)
	chain, err := provisionTronChain(t, db, node, map[string]string{"TRON_SOLIDITY_NODE_ADDRESS": node})
	if err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	// The node serves no WalletSolidity: an open channel reaches it and is refused there.
	if _, err := chain.solidity.SolidifiedHead(t.Context()); status.Code(err) != codes.Unimplemented {
		t.Fatalf("a solidity read before Close ended with %v, want the node's Unimplemented", err)
	}
	if err := chain.Close(); err != nil {
		t.Fatalf("close the Tron chain: %v", err)
	}
	if _, err := chain.solidity.SolidifiedHead(t.Context()); status.Code(err) != codes.Canceled {
		t.Fatalf("a solidity read after Close ended with %v, want its closed channel's refusal", err)
	}
	if _, err := chain.grpcClient.CanonicalNowBlock(t.Context()); status.Code(err) != codes.Canceled {
		t.Fatalf("a wallet read after Close ended with %v, want its closed channel's refusal", err)
	}
}

// The first start binds the treasury in both modes. A later passphrase that derives another one halts Tron, naming
// both settings, both treasuries and the next step: it keeps scanning, offers no deposit address and writes no second
// custody root. A misspelled word is the seed rule's.
func TestATronSecretMistakeHaltsTronAndWritesNoSecondCustodyRoot(t *testing.T) {
	t.Parallel()
	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		t.Run(string(mode), func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			reference, network, kind := tronruntime.NileReference, constants.GetTronBlockchainID(models.TronTestnetNile),
				models.TronTestnetNile
			mnemonic := tronCompositionMnemonic
			if mode == config.ModeMainnet {
				reference, network, kind = tronruntime.MainnetReference,
					constants.GetTronBlockchainID(models.TronMainnet), models.TronMainnet
			}
			node := startTronNode(t, reference, false)
			var started *tronChain
			start := func(seed, passphrase string) error {
				t.Helper()
				chain := &tronChain{}
				if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
					Target: chain.Config(), Lookuper: envconfig.MapLookuper(map[string]string{
						"TRON_WALLET_MNEMONIC": seed, "TRON_WALLET_PASSPHRASE": passphrase,
						"TRON_NODE_ADDRESS": node,
					}),
				}); err != nil {
					t.Fatalf("process Tron configuration: %v", err)
				}
				t.Cleanup(func() { _ = chain.Close() })
				started = chain
				if _, err := chain.Init(Deps{
					Context: context.Background(), Mode: mode, DB: db, Repos: repositories.NewRepositories(db),
				}); err != nil {
					return err
				}
				return chain.Provision(context.Background())
			}
			custody := func(passphrase string) *tronChain {
				return &tronChain{cfg: tronConfig{Mode: mode}, manager: tron.NewWalletManager(
					wallet.NewBIP44KeyGenerator(mnemonic, passphrase), nil, kind)}
			}
			bound, err := custody("reviewed").signerBinding()
			if err != nil {
				t.Fatal(err)
			}
			derived, err := custody("another").signerBinding()
			if err != nil {
				t.Fatal(err)
			}
			roots := func() []string {
				t.Helper()
				var roots []string
				if err := db.Raw(`
					SELECT main.address FROM wallet_meta AS root
					  JOIN wallets AS main ON main.meta_id = root.id AND main.derivation_index = 0
					 WHERE root.blockchain_id = ?`, network).Scan(&roots).Error; err != nil {
					t.Fatal(err)
				}
				return roots
			}

			if err := start(mnemonic, "reviewed"); err != nil || started.TreasuryHalts() != nil {
				t.Fatalf("the first start: %v, halts %v; want the reviewed treasury bound", err, started.TreasuryHalts())
			}
			if err := start(mnemonic, "another"); err != nil {
				t.Fatalf("another passphrase left Tron out: %v, want it halted", err)
			}
			halts := started.TreasuryHalts()
			if len(halts) != 1 || halts[0].Bound != bound.MainAddress || halts[0].Derived != derived.MainAddress ||
				halts[0].Network != "tron:"+reference {
				t.Fatalf("halts = %+v, want tron:%s bound to %s, deriving %s", halts, reference, bound.MainAddress,
					derived.MainAddress)
			}
			for _, want := range []string{
				`main address "` + bound.MainAddress + `" != configured "` + derived.MainAddress + `"`,
				"TRON_WALLET_MNEMONIC and TRON_WALLET_PASSPHRASE",
				"recreate the api with the seed and passphrase that derive the stored one",
				"https://devforth.github.io/fiatless/operate/install/launch-checklist#bind-treasuries",
			} {
				if !strings.Contains(halts[0].Error(), want) {
					t.Fatalf("halt %q does not say %q", halts[0].Error(), want)
				}
			}
			requireTask(t, taskNames(started), "canonical-tron-live-")
			requireTask(t, taskNames(started), "canonical-tron-confirmation-")
			for _, capability := range started.PublicAssetCapabilities() {
				if capability.DepositEnabled || capability.WithdrawalEnabled || capability.SweepEnabled {
					t.Fatalf("the halted network advertises %+v", capability)
				}
			}
			last := mnemonic[strings.LastIndex(mnemonic, " ")+1:]
			misspelled := strings.TrimSuffix(mnemonic, last) + last[:len(last)-1]
			if err := start(misspelled, "reviewed"); err == nil ||
				!strings.Contains(err.Error(), "TRON_WALLET_MNEMONIC is not a BIP39 seed phrase") {
				t.Fatalf("a misspelled word was refused as %v, want the seed rule naming TRON_WALLET_MNEMONIC", err)
			}
			if written := roots(); !slices.Equal(written, []string{bound.MainAddress}) {
				t.Fatalf("custody roots %v, want only the reviewed treasury %s", written, bound.MainAddress)
			}
		})
	}
}

func TestTronRefusesANodeOnAnotherNetwork(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	// A real genesis (Shasta's): an invented one would be refused as malformed, proving nothing.
	node := startTronCompositionNode(t, tronruntime.ShastaReference)

	chain, err := provisionTronChain(t, db, node, nil)
	if !errors.Is(err, tronruntime.ErrNetworkMismatch) || !strings.HasPrefix(err.Error(), "the node at "+
		"TRON_NODE_ADDRESS is on another network: Tron node serves a different network: node genesis identifies "+
		tronruntime.ShastaReference+", this runtime serves "+tronruntime.NileReference+"; point TRON_NODE_ADDRESS") ||
		!strings.HasSuffix(err.Error(), "node and recreate the api with the new environment") {
		t.Fatalf("provisioning against another network's node = %v, want %v naming TRON_NODE_ADDRESS",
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
