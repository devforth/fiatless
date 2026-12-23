package chains

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	sweptTokenKey       = "evm:erc20:0x1111111111111111111111111111111111111111"
	switchedOffTokenKey = "evm:erc20:0x2222222222222222222222222222222222222222"
	quarantinedTokenKey = "evm:erc20:0x3333333333333333333333333333333333333333"
)

// Ethereum with three tokens that have a policy, one of them switched off and one quarantined, and BNB Smart Chain;
// neither network's native has a policy yet.
func sweptNetworks(t *testing.T, db *gorm.DB) (ethereum, bsc uuid.UUID) {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	ethereum = chainids.GetEthereumBlockchainID(models.EthereumMainnet)
	bsc = chainids.GetBSCBlockchainID(models.BSCMainnet)
	networks := []provisioning.Network{}
	for id, reference := range map[uuid.UUID]string{ethereum: "1", bsc: "56"} {
		networks = append(networks, provisioning.Network{BlockchainID: id, Namespace: "eip155", Reference: reference,
			NativeDecimals: 18, RequiredConfirmations: 12, ProvisioningReason: "swept assets test",
			VerificationSource: "test"})
	}
	if err := provisioning.Seed(context.Background(), db, networks, "swept-assets-test"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for _, key := range []string{sweptTokenKey, switchedOffTokenKey, quarantinedTokenKey} {
		coin, token := uuid.New(), uuid.New()
		testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Token', 'TKN')`,
			coin, "token-"+coin.String()[:8])
		testutil.MustExec(t, db, `
			INSERT INTO chain_assets (id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity,
			       registered_revision, state, deposit_enabled, withdraw_enabled, verified_position)
			VALUES (?, ?, ?, ?, 'evm_erc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1,
			       'active', true, true, 0)`, token, ethereum, coin, key, strings.TrimPrefix(key, "evm:erc20:"))
		testutil.MustExec(t, db, `
			INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount, enabled,
			       changed_by, change_reason)
			VALUES (?, ?, 1.0, 0, ?, 'swept-assets-test', 'test')`, token, ethereum, key != switchedOffTokenKey)
		if key == quarantinedTokenKey {
			testutil.MustExec(t, db, `UPDATE chain_assets SET state = 'quarantined', reason_code = 'operator_hold',
				deposit_enabled = false, withdraw_enabled = false WHERE id = ?`, token)
		}
	}
	return ethereum, bsc
}

// What the public API advertises as swept: the enabled policies of active assets, the defaults written first among
// them, nothing of a network whose auto sweep is off, and the last set read while the database does not answer.
func TestTheSweptAssetsAreTheEnabledPoliciesOfActiveAssets(t *testing.T) {
	t.Parallel()
	ctx, db := context.Background(), testutil.NewPostgresDB(t)
	ethereum, bsc := sweptNetworks(t, db)
	swept, err := newSweptAssets(ctx, db, "EVM", ethereum, bsc)
	if err != nil {
		t.Fatal(err)
	}
	require := func(state string, wantEthereum, wantBSC []string) {
		t.Helper()
		for id, want := range map[uuid.UUID][]string{ethereum: wantEthereum, bsc: wantBSC} {
			got := slices.Sorted(slices.Values(swept.of(id)))
			if !slices.Equal(got, want) {
				t.Fatalf("%s: network %s sweeps %v, want %v", state, id, got, want)
			}
		}
	}
	refresh := func() {
		t.Helper()
		if err := swept.refresh(ctx); err != nil {
			t.Fatal(err)
		}
	}
	require("at the lane's start", []string{sweptTokenKey, "native"}, []string{"native"})

	testutil.MustExec(t, db, `INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason)
		VALUES (?, false, 'operator:test', 'fee spike'), (?, true, 'operator:test', 'on')`, ethereum, bsc)
	refresh()
	require("with Ethereum's auto sweep off", nil, []string{"native"})

	testutil.MustExec(t, db, `UPDATE chain_sweep_switches SET enabled = NOT enabled`)
	unanswered, cancel := context.WithCancel(ctx)
	cancel()
	if err := swept.refresh(unanswered); err == nil || !strings.Contains(err.Error(), "read the assets") {
		t.Fatalf("a refresh the database did not answer: %v, want the failed read", err)
	}
	require("after a failed read", nil, []string{"native"})
	refresh()
	require("once it answers", []string{sweptTokenKey, "native"}, nil)
	if keys := swept.of(uuid.New()); len(keys) != 0 {
		t.Fatalf("a network of no lane sweeps %v", keys)
	}
}

// The defaults the lane may not write now are named in the log, and what is already set is swept all the same. Not
// parallel: it reads the default logger.
func TestDefaultsThatCannotBeWrittenStopNoLane(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	ethereum, bsc := sweptNetworks(t, db)
	testutil.MustExec(t, db, `REVOKE INSERT ON chain_sweep_policies FROM `+testutil.PostgresRuntimeRole)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		swept, err := newSweptAssets(context.Background(), runtime, "EVM", ethereum, bsc)
		if err != nil {
			t.Fatalf("defaults that cannot be written stopped the lane: %v", err)
		}
		if keys := swept.of(ethereum); !slices.Equal(keys, []string{sweptTokenKey}) || len(swept.of(bsc)) != 0 {
			t.Fatalf("Ethereum sweeps %v and BSC %v, want the token whose policy a person set", keys, swept.of(bsc))
		}
	})
	if !strings.Contains(logs.String(), "could not write the default sweep policies") {
		t.Fatalf("the failed write is not in the log:\n%s", logs.String())
	}
}
