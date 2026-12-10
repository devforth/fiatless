package chains

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

type liveCheckpoint struct {
	NextPosition int64   `gorm:"column:next_position"`
	LastError    *string `gorm:"column:last_error"`
	Stale        bool    `gorm:"column:scanner_stale"`
}

func readLiveCheckpoint(t *testing.T, db *gorm.DB, network uuid.UUID) liveCheckpoint {
	t.Helper()
	var checkpoint liveCheckpoint
	if err := db.Raw(`SELECT next_position, last_error, scanner_stale FROM chain_sync_checkpoints
		WHERE blockchain_id = ? AND stream = ?`, network, chainevm.Stream).Scan(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	return checkpoint
}

// A BSC outage past the node's retention on a fake chain: the real scanner, its pruned node, the door, and the
// scanner resuming.
func TestAScannerWedgedPastItsNodesRetentionResumesFromTheReanchorDoorsAnchor(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	network := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	chain := testutil.NewFakeEVMChain(t, evmSepoliaChainID, 20)
	composed := loadEVMChain(t, db, chain.PrunedURL(), nil, config.ModeTestnet)
	if err := composed.Provision(ctx); err != nil {
		t.Fatalf("compose Sepolia on the fake chain: %v", err)
	}
	live, ok := taskNamed(composed.Tasks(), "canonical-evm-live-"+network.String())
	if !ok {
		t.Fatalf("no live task among %v", taskNames(composed))
	}
	scanTo := func(t *testing.T) (liveCheckpoint, error) {
		t.Helper()
		err := live.Do(ctx)
		return readLiveCheckpoint(t, db, network), err
	}
	if checkpoint, err := scanTo(t); err != nil || checkpoint.NextPosition != 21 {
		t.Fatalf("the scanner did not reach the head: %+v %v", checkpoint, err)
	}

	// Down for 280 blocks; the node keeps receipts for 50, and the next block carries a transaction.
	chain.AddForeignTransaction(21)
	chain.SetHead(300)
	chain.Retain(50)
	wedged, err := scanTo(t)
	if err == nil || wedged.NextPosition != 21 || wedged.LastError == nil ||
		*wedged.LastError != chainevm.NodeHistoryUnavailable || !wedged.Stale {
		t.Fatalf("a pruned node's empty receipts: checkpoint %+v, step error %v; want a wait at 21 named %s",
			wedged, err, chainevm.NodeHistoryUnavailable)
	}

	t.Setenv("ETHEREUM_NODE_URL", chain.PrunedURL())
	nodes := ops.Dependencies{ReanchorNodes: ReanchorNodes(&config.Config{Mode: config.ModeTestnet}, db)}
	anchor := chain.Finalized()
	var out strings.Builder
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = ops.Run(ctx, runtime, nodes, &out, []string{"reanchor", "-network", network.String(),
			// Another host name than the configured node's 127.0.0.1: the door refuses that host.
			"-anchor", strconv.FormatUint(anchor, 10), "-archive", strings.Replace(chain.ArchiveURL(), "127.0.0.1",
				"localhost", 1),
			"-operator", "oncall@example.com", "-reason", "receipts pruned past the outage"})
	})
	if err != nil {
		t.Fatalf("reanchor: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "gap skipped:     [21, "+strconv.FormatUint(anchor, 10)+"]") {
		t.Fatalf("the door did not name the gap it skipped:\n%s", out.String())
	}

	resumed, err := scanTo(t)
	if err != nil || resumed.NextPosition != 301 || resumed.LastError != nil || resumed.Stale {
		t.Fatalf("after the door the scanner = %+v, %v; want it at the head, healthy", resumed, err)
	}
}

func TestReanchorNodesRefuseWhatTheScannerWouldNotRead(t *testing.T) {
	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	t.Run("a network that is not an EVM network", func(t *testing.T) {
		_, _, err := ReanchorNodes(&config.Config{Mode: config.ModeTestnet}, testutil.NewPostgresDB(t))(
			context.Background(), constants.GetTronBlockchainID(models.TronTestnetNile), "http://127.0.0.1:1")
		if err == nil || !strings.Contains(err.Error(), "is not an EVM network a testnet process scans") ||
			!strings.Contains(err.Error(), "ETHEREUM_NODE_URL") || !strings.Contains(err.Error(), "BSC_NODE_URL") ||
			!strings.Contains(err.Error(), "added from the console (its node profile)") {
			t.Fatalf("error = %v, want the networks the door reads named", err)
		}
	})
	// The same URL with a trailing slash re-anchored on the configured node alone.
	t.Run("the configured node's host as the archive", func(t *testing.T) {
		fake := testutil.NewFakeEVMChain(t, evmSepoliaChainID, 5).PrunedURL()
		named := strings.Replace(fake, "127.0.0.1", "LocalHost.", 1)
		for _, pair := range [][2]string{{fake, fake}, {fake, fake + "/"}, {fake, fake + "/v1/secret-key?x=1"},
			{fake, strings.Replace(fake, "http:", "https:", 1)}, {named, "http://localhost:1/v2/secret-key"},
			{"http://[::1]:8545", "http://[0:0:0:0:0:0:0:1]:9545/secret-key"}} {
			t.Setenv("ETHEREUM_NODE_URL", pair[0])
			_, _, err := ReanchorNodes(&config.Config{Mode: config.ModeTestnet}, nil)(context.Background(), sepolia, pair[1])
			if err == nil || !strings.Contains(err.Error(),
				"-archive is on the host of ETHEREUM_NODE_URL, the node the scanner reads") ||
				strings.Contains(err.Error(), pair[0]) || strings.Contains(err.Error(), "secret-key") {
				t.Fatalf("node %s, archive %s: error = %v, want another host required without the URL", pair[0],
					pair[1], err)
			}
		}
	})
	t.Run("an archive of another chain", func(t *testing.T) {
		t.Setenv("ETHEREUM_NODE_URL", testutil.NewFakeEVMChain(t, evmSepoliaChainID, 5).PrunedURL())
		_, _, err := ReanchorNodes(&config.Config{Mode: config.ModeTestnet}, nil)(context.Background(), sepolia,
			strings.Replace(testutil.NewFakeEVMChain(t, 97, 5).ArchiveURL(), "127.0.0.1", "localhost", 1))
		if err == nil || !strings.Contains(err.Error(), "verify the -archive endpoint: EVM RPC chain ID 97 differs") {
			t.Fatalf("error = %v, want the archive's chain refused", err)
		}
	})
	t.Run("a mainnet archive over plain http", func(t *testing.T) {
		t.Setenv("ETHEREUM_NODE_URL", testutil.NewFakeEVMChain(t, 1, 5).PrunedURL())
		_, _, err := ReanchorNodes(&config.Config{Mode: config.ModeMainnet}, nil)(context.Background(),
			constants.GetEthereumBlockchainID(models.EthereumMainnet), "http://archive.example.com/v1/key")
		if err == nil || !strings.Contains(err.Error(), "mainnet -archive or FIATLESS_ARCHIVE_URL must be an https:// URL") ||
			strings.Contains(err.Error(), "/v1/key") {
			t.Fatalf("error = %v, want plain http refused without the URL", err)
		}
	})
}
