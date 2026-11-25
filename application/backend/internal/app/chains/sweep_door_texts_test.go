package chains

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/constants"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// Both modes mount the console's sweep door, and enable-asset never withdrew a sweep capability.
func TestTheUnpolicedSweepRefusalNamesADoorThatExistsInItsMode(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	for _, network := range []struct {
		name    string
		tron    models.TronNetwork
		console bool
	}{{"mainnet", models.TronMainnet, true}, {"nile", models.TronTestnetNile, true}} {
		blockchainID := constants.GetTronBlockchainID(network.tron)
		if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
			BlockchainID: blockchainID, Namespace: "tron", Reference: network.name,
			NativeDecimals: 6, RequiredConfirmations: 19,
			ProvisioningReason: "sweep text test", VerificationSource: "test",
		}}, "sweep-text-test"); err != nil {
			t.Fatalf("seed %s: %v", network.name, err)
		}
		native := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
		// By hand: no operator door grants the capability without a policy.
		testutil.MustExec(t, db, `UPDATE chain_asset_states SET sweep_enabled = TRUE WHERE chain_asset_id = ?`, native)

		err := refuseUnpolicedSweepAssets(db, blockchainID, "Tron")
		if err == nil {
			t.Fatalf("%s: an unpoliced sweep capability was not refused", network.name)
		}
		// One verb with /readyz's sweep line: a recreate also restarts, so the new policy applies.
		for _, want := range []string{
			"fiatless set-sweep-policy -asset " + native.String() + " -minimum <amount>",
			"fiatless remove-sweep-policy -asset " + native.String(), "its threshold, then recreate the api",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: refusal %q does not say %q", network.name, err, want)
			}
		}
		if strings.Contains(err.Error(), "operator console") != network.console || strings.Contains(err.Error(), "enable-asset") {
			t.Fatalf("%s: refusal %q names a door that is not there (console door expected: %t)",
				network.name, err, network.console)
		}
	}
}

// Shown on the unauthenticated /readyz: the network and the next step, never the database's text.
func TestAnUnreadablePolicyListNamesTheNetworkWithoutTheDatabaseText(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	testutil.MustExec(t, db, `ALTER TABLE chain_sweep_policies RENAME TO chain_sweep_policies_gone`)

	blockchainID := constants.GetTronBlockchainID(models.TronMainnet)
	err := refuseUnpolicedSweepAssets(db, blockchainID, "Tron")
	if err == nil {
		t.Fatal("a policy list the database could not read was not refused")
	}
	if strings.Contains(err.Error(), "chain_sweep_policies") || strings.Contains(err.Error(), "SQLSTATE") {
		t.Fatalf("the refusal %q repeats the database's text", err)
	}
	for _, want := range []string{"Tron", blockchainID.String(), `"database statement failed"`, "then recreate the api"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the refusal %q does not say %q", err, want)
		}
	}
	if !strings.Contains(logs.String(), `msg="database statement failed" err="ERROR: relation \"chain_sweep_policies\"`) {
		t.Fatalf("the log line the refusal points to does not keep the database's text:\n%s", logs.String())
	}
}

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

	if enabled, err := resolveTronSweepPolicies(enabledTronSweepConfig()); err != nil || !enabled {
		t.Fatalf("an enabled lane: enabled=%t err=%v", enabled, err)
	}
	if _, err := tronSweepPolicyChain.livePolicies(context.Background(), db,
		[]evmsweep.PolicyNetwork{tronSweepPolicyChain.network(blockchainID, 0, tronSweepTestReference)}); err != nil {
		t.Fatalf("an enabled lane with no policy: %v", err)
	}
	for _, want := range []string{"nothing is consolidated", "network page", "fiatless set-sweep-policy", "next tick"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("the warning does not say %q:\n%s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "restart") || strings.Contains(logs.String(), "recreate") {
		t.Fatalf("the warning asks for a restart the lane no longer needs:\n%s", logs.String())
	}
}
