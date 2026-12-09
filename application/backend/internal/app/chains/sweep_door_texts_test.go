package chains

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const tronSweepTestReference = "0x2b6653dc"

// Both doors, every mode has them, and no restart: the lane reads its policies at the next tick.
func TestTheNoPolicyWarningNamesBothDoorsAndNoRestart(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	blockchainID := constants.GetTronBlockchainID(models.TronMainnet)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: tronSweepTestReference,
		NativeDecimals: 6, RequiredConfirmations: 19,
		ProvisioningReason: "sweep text test", VerificationSource: "test",
	}}, "sweep-text-test"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// No default for this coin, so the network has nothing to sweep.
	testutil.MustExec(t, db, `UPDATE coins SET code = 'unnamed-'||left(id::text, 8)
		WHERE id = (SELECT coin_id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native')`, blockchainID)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	if _, err := tronSweepPolicyChain.livePolicies(context.Background(), db,
		[]sweeps.PolicyNetwork{tronSweepPolicyChain.network(blockchainID, 0, tronSweepTestReference)}); err != nil {
		t.Fatalf("an enabled lane with no policy: %v", err)
	}
	for _, want := range []string{"nothing is consolidated", "network page", "next tick"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("the warning does not say %q:\n%s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "restart") || strings.Contains(logs.String(), "recreate") {
		t.Fatalf("the warning asks for a restart the lane no longer needs:\n%s", logs.String())
	}
}
