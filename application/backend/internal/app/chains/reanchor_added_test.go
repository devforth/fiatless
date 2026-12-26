package chains

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
)

// The configured seed's m/44'/60'/0'/0/0 address: an added network's main wallet, which the scanner tracks.
var evmTestTreasury = func() common.Address {
	key, err := wallet.NewBIP44KeyGenerator(evmTestMnemonic, "").CreatePrivateKey(60, 0, 0, 0)
	if err != nil {
		panic(err)
	}
	return crypto.PubkeyToAddress(key.PublicKey)
}()

// The network added by its settings, composed and provisioned as a testnet process does; returns its live task.
func composeAddedNetwork(t *testing.T, db *gorm.DB, nodeURL string) (uuid.UUID, tasks.Task) {
	t.Helper()
	blockchainID := addEVMNetwork(t, addedChainID, nodeURL, nil)
	composed, err := provisionEVMChain(t, db, "", nil)
	if err != nil {
		t.Fatalf("provision the added network: %v", err)
	}
	t.Cleanup(func() { _ = composed.Close() })
	live, ok := taskNamed(composed.Tasks(), "canonical-evm-live-"+blockchainID.String())
	if !ok {
		t.Fatalf("no live task among %v", taskNames(composed))
	}
	return blockchainID, live
}

// The door through its own opener, on an added network whose node pruned the gap.
func TestAnAddedNetworkWedgedPastItsNodesRetentionResumesFromTheReanchorDoorsAnchor(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	chain := testutil.NewFakeEVMChain(t, addedChainID, 20)
	blockchainID, live := composeAddedNetwork(t, db, chain.PrunedURL())
	if err := live.Do(ctx); err != nil || readLiveCheckpoint(t, db, blockchainID).NextPosition != 21 {
		t.Fatalf("the scanner did not reach the head: %v", err)
	}
	chain.AddForeignTransaction(21)
	chain.SetHead(300)
	chain.Retain(50)
	if err := live.Do(ctx); err == nil || readLiveCheckpoint(t, db, blockchainID).LastError == nil ||
		*readLiveCheckpoint(t, db, blockchainID).LastError != chainevm.NodeHistoryUnavailable {
		t.Fatalf("a pruned node's empty receipts: %v; want a wait named %s", err, chainevm.NodeHistoryUnavailable)
	}

	var out strings.Builder
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		nodes := ops.Dependencies{ReanchorNodes: ReanchorNodes(config.ModeTestnet)}
		err = ops.Run(ctx, runtime, nodes, &out, []string{"reanchor", "-network", blockchainID.String(),
			"-anchor", strconv.FormatUint(chain.Finalized(), 10),
			"-archive", strings.Replace(chain.ArchiveURL(), "127.0.0.1", "localhost", 1),
			"-operator", "oncall@example.com", "-reason", "receipts pruned past the outage"})
	})
	if err != nil {
		t.Fatalf("reanchor on the added network: %v\n%s", err, out.String())
	}
	if err := live.Do(ctx); err != nil {
		t.Fatalf("after the door: %v", err)
	}
	if resumed := readLiveCheckpoint(t, db, blockchainID); resumed.NextPosition != 301 || resumed.LastError != nil ||
		resumed.Stale {
		t.Fatalf("after the door the scanner = %+v; want it at the head, healthy", resumed)
	}
}

// The door's nodes on an added network: the node its setting names, under the checks the built-in networks' doors make.
func TestReanchorNodesOpenAnAddedNetworksNodeFromItsSetting(t *testing.T) {
	ctx := context.Background()
	node := testutil.NewFakeEVMChain(t, addedChainID, 5).PrunedURL()
	blockchainID := addEVMNetwork(t, addedChainID, node, nil)
	open := ReanchorNodes(config.ModeTestnet)
	archiveURL := strings.Replace(node, "127.0.0.1", "localhost", 1)

	configured, archive, err := open(ctx, blockchainID, archiveURL)
	if err != nil {
		t.Fatalf("open the added network's nodes: %v", err)
	}
	configured.Close()
	archive.Close()

	refused := func(t *testing.T, network uuid.UUID, archiveURL, want string) {
		t.Helper()
		_, _, err := open(ctx, network, archiveURL)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret-key") ||
			strings.Contains(err.Error(), node) {
			t.Fatalf("error = %v, want %q and no URL", err, want)
		}
	}
	t.Run("an archive on the configured node's host", func(t *testing.T) {
		refused(t, blockchainID, node+"/v1/secret-key",
			"-archive is on the host of EVM_80002_NODE_URL, the node the scanner reads")
	})
	t.Run("a configured node of another chain", func(t *testing.T) {
		t.Setenv("EVM_80002_NODE_URL", testutil.NewFakeEVMChain(t, 97, 5).PrunedURL())
		refused(t, blockchainID, archiveURL, "verify the node at EVM_80002_NODE_URL: EVM RPC chain ID 97 differs")
	})
	t.Run("an archive of another chain", func(t *testing.T) {
		refused(t, blockchainID, strings.Replace(testutil.NewFakeEVMChain(t, 97, 5).ArchiveURL(), "127.0.0.1", "localhost", 1),
			"verify the -archive endpoint: EVM RPC chain ID 97 differs")
	})
	for name, network := range map[string]uuid.UUID{
		"another family's network":   chainids.GetTronBlockchainID(models.TronTestnetNile),
		"no network":                 uuid.Nil,
		"a network no setting names": chainids.DeriveBlockchainID("evm-80003"),
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, network, archiveURL, "is not an EVM network a testnet process scans")
		})
	}
	t.Run("a misconfigured network", func(t *testing.T) {
		t.Setenv("EVM_80002_RPS", "fast")
		refused(t, blockchainID, archiveURL, "EVM_80002_RPS must be a number above 0")
	})
}
