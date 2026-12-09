package runtime_test

import (
	"context"
	"testing"

	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/sethvargo/go-envconfig"
)

// R30F-SOL-GATE: at one confirmation the spend gate admitted a payout only while the scanner sat at its head. A new
// network takes the shipped eight; one already provisioned keeps its policy until the console's policy door moves it.
func TestANewSolanaNetworkConfirmsAtEightAndAProvisionedOneKeepsItsPolicy(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	chain := &fakeRPC{slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks: map[uint64]*solanarpc.GetBlockResult{100: slotBlock(100, 99)}}
	shipped := solanaruntime.Config{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: &shipped, Lookuper: envconfig.MapLookuper(map[string]string{}),
	}); err != nil {
		t.Fatalf("load the shipped Solana defaults: %v", err)
	}
	shipped.Owner = "solana-confirmations-test"
	provisioned := func(config solanaruntime.Config) int64 {
		t.Helper()
		bundle, err := solanaruntime.New(db, chain, solanaruntime.Network{
			BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
		}, config)
		if err != nil {
			t.Fatal(err)
		}
		if err := bundle.Provision(context.Background()); err != nil {
			t.Fatalf("provision: %v", err)
		}
		var count int64
		if err := db.Raw(`
			SELECT policy.required_confirmation_count
			  FROM confirmation_policy_heads AS head
			  JOIN confirmation_policies AS policy ON policy.id = head.policy_id AND policy.version = head.policy_version
			 WHERE head.blockchain_id = ?`, blockchainID).Row().Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if got := provisioned(shipped); got != 8 {
		t.Fatalf("a new Solana network confirms at %d, want the shipped 8", got)
	}
	shipped.RequiredConfirmations = 1
	if got := provisioned(shipped); got != 8 {
		t.Fatalf("a provisioned network moved to %d at its next start, want its policy kept at 8", got)
	}
}
