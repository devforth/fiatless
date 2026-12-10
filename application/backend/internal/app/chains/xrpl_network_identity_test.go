package chains

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	xrplruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The runtime tests the check itself; this proves the composition root reaches it.
func TestXRPLProvisionRefusesANodeOnAnotherNetwork(t *testing.T) {
	t.Parallel()
	mainnetID, err := strconv.ParseUint(xrplruntime.MainnetReference, 10, 32)
	if err != nil {
		t.Fatalf("parse the XRPL mainnet reference: %v", err)
	}

	for _, node := range []struct {
		name string
		info map[string]any
		want error
	}{
		{
			name: "another network",
			info: map[string]any{"build_version": "2.2.0", "network_id": mainnetID},
			want: xrplruntime.ErrNetworkMismatch,
		},
		{
			// A current rippled omits network_id unless rippled.cfg sets [network_id]; an absent int decodes to 0,
			// which is Mainnet.
			name: "no network_id at all",
			info: map[string]any{"build_version": "2.2.0"},
			want: chainxrpl.ErrNetworkIDUnavailable,
		},
	} {
		t.Run(node.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)

			chain := &xrplChain{}
			loadXRPLChain(t, chain, db, xrplTestNodeReporting(t, node.info), nil, config.ModeTestnet)

			err := chain.Provision(context.Background())
			if err == nil {
				t.Fatal("XRPL provisioned against a node that does not serve its " +
					"network, so testnet ledgers would be ingested under a mainnet " +
					"identity that can never be corrected")
			}
			if !errors.Is(err, node.want) {
				t.Fatalf("provision returned %v, want %v", err, node.want)
			}
			if errors.Is(node.want, chainxrpl.ErrNetworkIDUnavailable) && !strings.Contains(err.Error(),
				"rippled names its network only when rippled.cfg sets [network_id]") {
				t.Fatalf("the refusal %q does not send the operator to rippled.cfg's [network_id]", err)
			}
			requireNoProvisionResidue(
				t, db, "chain_runtime_identities", "chain_sync_checkpoints")
		})
	}
}

func requireNoProvisionResidue(t *testing.T, db *gorm.DB, tables ...string) {
	t.Helper()
	for _, table := range tables {
		var rows int64
		if err := db.Raw(`SELECT count(*) FROM ` + table).Scan(&rows).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if rows != 0 {
			t.Fatalf("the refused XRPL provision left %d rows in %s", rows, table)
		}
	}
}
