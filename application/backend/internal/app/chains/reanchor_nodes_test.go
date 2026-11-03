package chains

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/testutil"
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

// The nile2 BSC outage on a fake chain: the real scanner, its pruned node, the door, and the scanner resuming.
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
	previous := ops.ReanchorNodes
	ops.ReanchorNodes = ReanchorNodes(config.ModeTestnet)
	t.Cleanup(func() { ops.ReanchorNodes = previous })
	anchor := chain.Finalized()
	var out strings.Builder
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = ops.Run(ctx, runtime, nil, &out, []string{"reanchor", "-chain", network.String(),
			"-anchor", strconv.FormatUint(anchor, 10), "-archive", chain.ArchiveURL(),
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
	t.Run("a network that is not Ethereum or BSC", func(t *testing.T) {
		_, _, err := ReanchorNodes(config.ModeTestnet)(context.Background(),
			constants.GetTronBlockchainID(models.TronTestnetNile), "http://127.0.0.1:1")
		if err == nil || !strings.Contains(err.Error(), "ETHEREUM_NODE_URL and BSC_NODE_URL") {
			t.Fatalf("error = %v, want the networks the door reads named", err)
		}
	})
	t.Run("the configured node as the archive", func(t *testing.T) {
		configured := testutil.NewFakeEVMChain(t, evmSepoliaChainID, 5).PrunedURL()
		t.Setenv("ETHEREUM_NODE_URL", configured)
		_, _, err := ReanchorNodes(config.ModeTestnet)(context.Background(), sepolia, configured)
		if err == nil || !strings.Contains(err.Error(), "-archive is ETHEREUM_NODE_URL, the node the scanner reads") ||
			strings.Contains(err.Error(), configured) {
			t.Fatalf("error = %v, want a second endpoint required without the URL", err)
		}
	})
	t.Run("an archive of another chain", func(t *testing.T) {
		t.Setenv("ETHEREUM_NODE_URL", testutil.NewFakeEVMChain(t, evmSepoliaChainID, 5).PrunedURL())
		_, _, err := ReanchorNodes(config.ModeTestnet)(context.Background(), sepolia,
			testutil.NewFakeEVMChain(t, 97, 5).ArchiveURL())
		if err == nil || !strings.Contains(err.Error(), "verify the -archive endpoint: EVM RPC chain ID 97 differs") {
			t.Fatalf("error = %v, want the archive's chain refused", err)
		}
	})
	t.Run("a mainnet archive over plain http", func(t *testing.T) {
		t.Setenv("ETHEREUM_NODE_URL", testutil.NewFakeEVMChain(t, 1, 5).PrunedURL())
		_, _, err := ReanchorNodes(config.ModeMainnet)(context.Background(),
			constants.GetEthereumBlockchainID(models.EthereumMainnet), "http://archive.example.com/v1/key")
		if err == nil || !strings.Contains(err.Error(), "mainnet -archive must be an https:// URL") ||
			strings.Contains(err.Error(), "/v1/key") {
			t.Fatalf("error = %v, want plain http refused without the URL", err)
		}
	})
}
