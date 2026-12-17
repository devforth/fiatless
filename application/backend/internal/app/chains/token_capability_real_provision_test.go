package chains

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

func TestSolanaProvisionPublishesItsTokenCapabilityHonestly(t *testing.T) {
	t.Parallel()
	networkID := chainids.GetSolanaBlockchainID(models.SolanaDevnet)

	t.Run("no outbound lane advertises no withdrawal", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), nil)
		if err != nil {
			t.Fatalf("provision testnet Solana: %v", err)
		}

		native := capabilityFor(t, chain, models.AssetStandardNative)
		spl := capabilityFor(t, chain, models.AssetStandardSolanaSPL)

		requireCapabilityNetwork(t, networkID, native, spl)
		// The payer's wallet opens the deposit address's token account as it pays.
		if !native.DepositEnabled || !spl.DepositEnabled {
			t.Fatalf("a composed Solana runtime advertised deposit native=%t spl=%t, want both",
				native.DepositEnabled, spl.DepositEnabled)
		}
		if native.WithdrawalEnabled || spl.WithdrawalEnabled {
			t.Fatalf("SOLANA_OUTBOUND_ENABLED is unset but withdrawal was advertised: "+
				"native=%v spl=%v", native.WithdrawalEnabled, spl.WithdrawalEnabled)
		}
		// Sweeping composes with no setting, and is advertised exactly as far as it composed.
		if composed := chain.sweepWorker != nil; native.SweepEnabled != composed || spl.SweepEnabled != composed {
			t.Fatalf("sweeping composed=%t but advertised native=%v spl=%v", composed, native.SweepEnabled,
				spl.SweepEnabled)
		}
	})

	// Anti-vacuity: without it, every capability hardwired to false would pass.
	t.Run("a composed outbound lane advertises both standards", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t),
			map[string]string{"SOLANA_OUTBOUND_ENABLED": "true"})
		if err != nil {
			t.Fatalf("provision testnet Solana with outbound: %v", err)
		}
		if chain.withdrawalWorker == nil {
			t.Fatal("SOLANA_OUTBOUND_ENABLED=true composed no withdrawal worker")
		}

		native := capabilityFor(t, chain, models.AssetStandardNative)
		spl := capabilityFor(t, chain, models.AssetStandardSolanaSPL)
		requireCapabilityNetwork(t, networkID, native, spl)

		if !native.WithdrawalEnabled {
			t.Fatal("a composed Solana outbound lane advertised no native withdrawal")
		}
		if !spl.WithdrawalEnabled {
			t.Fatal("a composed Solana outbound lane advertised no SPL withdrawal, " +
				"so CreateQueuedWithdrawal — the only writer of withdrawals rows — " +
				"could never create one however the operator configured the asset")
		}
		if !spl.DepositEnabled {
			t.Fatal("enabling outbound took the SPL deposit away")
		}
	})
}

// An address that names an enabled Solana token alone is created, as one that accepts every asset is.
func TestASolanaAddressNamingOnlyAnEnabledTokenIsCreated(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), nil)
	if err != nil {
		t.Fatalf("provision testnet Solana: %v", err)
	}
	networkID := chainids.GetSolanaBlockchainID(models.SolanaDevnet)
	usdc := seedSolanaSPLAsset(t, db, networkID)
	created, err := publicAPIStore(t, db, []Chain{chain}).CreateDepositWallet(context.Background(),
		admissionClaim("solana-usdc-only"), repositories.CreateDepositWalletParams{
			NetworkID: networkID, ExternalID: "solana-usdc-only", AssetIDs: []uuid.UUID{usdc},
			RequestedBy: "token-capability-test",
		})
	if err != nil {
		t.Fatalf("an address for the enabled USDC was refused: %v", err)
	}
	var requested []uuid.UUID
	if err := db.Raw(`SELECT chain_asset_id FROM deposit_wallet_requested_assets WHERE deposit_wallet_id = ?`,
		created.ResourceID).Scan(&requested).Error; err != nil {
		t.Fatal(err)
	}
	if len(requested) != 1 || requested[0] != usdc {
		t.Fatalf("the address accepts %v, want the USDC asset %s alone", requested, usdc)
	}
}

func TestTronProvisionPublishesItsTokenCapabilityHonestly(t *testing.T) {
	t.Parallel()
	networkID := chainids.GetTronBlockchainID(models.TronTestnetNile)

	t.Run("no outbound lane advertises no withdrawal", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain, err := provisionTronChain(
			t, db, startTronCompositionNode(t, tronruntime.NileReference), nil)
		if err != nil {
			t.Fatalf("provision testnet Tron: %v", err)
		}

		native := capabilityFor(t, chain, models.AssetStandardNative)
		trc20 := capabilityFor(t, chain, models.AssetStandardTronTRC20)
		requireCapabilityNetwork(t, networkID, native, trc20)

		// Unlike SPL, a TRC-20 balance needs no per-asset account first.
		if !native.DepositEnabled || !trc20.DepositEnabled {
			t.Fatalf("a composed Tron runtime advertised no deposit: native=%v trc20=%v",
				native.DepositEnabled, trc20.DepositEnabled)
		}
		if native.WithdrawalEnabled || trc20.WithdrawalEnabled {
			t.Fatalf("TRON_OUTBOUND_ENABLED is unset but withdrawal was advertised: "+
				"native=%v trc20=%v", native.WithdrawalEnabled, trc20.WithdrawalEnabled)
		}
		// Sweeping composes with no setting, and is advertised exactly as far as it composed.
		if composed := chain.sweepWorker != nil; native.SweepEnabled != composed || trc20.SweepEnabled != composed {
			t.Fatalf("sweeping composed=%t but advertised native=%v trc20=%v", composed, native.SweepEnabled,
				trc20.SweepEnabled)
		}
	})

	t.Run("a composed outbound lane advertises both standards", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain, err := provisionTronChain(
			t, db, startTronCompositionNode(t, tronruntime.NileReference),
			map[string]string{"TRON_OUTBOUND_ENABLED": "true"})
		if err != nil {
			t.Fatalf("provision testnet Tron with outbound: %v", err)
		}
		if chain.withdrawalWorker == nil {
			t.Fatal("TRON_OUTBOUND_ENABLED=true composed no withdrawal worker")
		}

		native := capabilityFor(t, chain, models.AssetStandardNative)
		trc20 := capabilityFor(t, chain, models.AssetStandardTronTRC20)
		requireCapabilityNetwork(t, networkID, native, trc20)

		if !native.WithdrawalEnabled || !trc20.WithdrawalEnabled {
			t.Fatalf("a composed Tron outbound lane advertised no withdrawal: "+
				"native=%v trc20=%v", native.WithdrawalEnabled, trc20.WithdrawalEnabled)
		}
	})
}

func requireCapabilityNetwork(
	t *testing.T, networkID uuid.UUID, capabilities ...repositories.RuntimeAssetCapability,
) {
	t.Helper()
	for _, capability := range capabilities {
		if capability.NetworkID != networkID {
			t.Fatalf("%s capability names network %s, want %s",
				capability.Standard, capability.NetworkID, networkID)
		}
	}
}
