package chains

import (
	"testing"

	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// TestSolanaProvisionPublishesItsTokenCapabilityHonestly puts a real assertion
// on a published SPL capability for the first time (R0).
//
// Solana and Tron both provision for real, but every capability assertion for
// them was on an injected struct literal, which proves the mapping compiles and
// nothing about what a startup produces. The two failures that hides are
// opposite and both silent:
//
//   - an EXTRA capability admits money no lane in this process can move. The
//     merchant API ANDs the published capability with the database flag, so an
//     over-claim here is what turns an operator's enable into a promise.
//   - a MISSING one makes every deposit wallet and every withdrawal for that
//     standard refused however the asset is configured, with nothing in the
//     logs naming the layer that said no. solana.go records that leaving the
//     SPL withdrawal flag at its zero value once made the entire SPL payout
//     path unreachable.
func TestSolanaProvisionPublishesItsTokenCapabilityHonestly(t *testing.T) {
	networkID := constants.GetSolanaBlockchainID(models.SolanaDevnet)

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
		if !native.DepositEnabled {
			t.Fatal("a composed Solana runtime advertised no native deposit")
		}
		// An SPL balance lives in an associated token account that nothing in
		// this process creates, so a transfer to a wallet without one fails at
		// the cluster. Advertising the deposit promises an address guaranteed to
		// reject the payment.
		if spl.DepositEnabled {
			t.Fatal("Solana advertised an SPL deposit with no ATA activation path, " +
				"which promises an address the cluster will reject")
		}
		if native.WithdrawalEnabled || spl.WithdrawalEnabled {
			t.Fatalf("SOLANA_OUTBOUND_ENABLED is unset but withdrawal was advertised: "+
				"native=%v spl=%v", native.WithdrawalEnabled, spl.WithdrawalEnabled)
		}
		if native.SweepEnabled || spl.SweepEnabled {
			t.Fatalf("no sweep lane was composed but consolidation was advertised: "+
				"native=%v spl=%v", native.SweepEnabled, spl.SweepEnabled)
		}
	})

	// The positive direction. Without it the suite would pass with every
	// capability hardwired to false, which is the state solana.go's own comment
	// says made SPL payouts unreachable.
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
		// The same worker signs both standards, so a composed lane pays an SPL
		// token exactly as it pays SOL.
		if !spl.WithdrawalEnabled {
			t.Fatal("a composed Solana outbound lane advertised no SPL withdrawal, " +
				"so CreateQueuedWithdrawal — the only writer of withdrawals rows — " +
				"could never create one however the operator configured the asset")
		}
		// Still no deposit: the ATA gap is not what outbound fixes.
		if spl.DepositEnabled {
			t.Fatal("enabling outbound also advertised an SPL deposit")
		}
	})
}

// TestTronProvisionPublishesItsTokenCapabilityHonestly is the same proof for
// TRC-20, which had no assertion anywhere either.
//
// tron.go composes both standards from one loop, so the risk is not that one
// standard is forgotten but that the pair is published from a lane that does
// not exist.
func TestTronProvisionPublishesItsTokenCapabilityHonestly(t *testing.T) {
	networkID := constants.GetTronBlockchainID(models.TronTestnetNile)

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

		// Unlike Solana's SPL, a TRC-20 balance needs no per-asset account to be
		// created first, so the deposit is honest for both standards.
		if !native.DepositEnabled || !trc20.DepositEnabled {
			t.Fatalf("a composed Tron runtime advertised no deposit: native=%v trc20=%v",
				native.DepositEnabled, trc20.DepositEnabled)
		}
		if native.WithdrawalEnabled || trc20.WithdrawalEnabled {
			t.Fatalf("TRON_OUTBOUND_ENABLED is unset but withdrawal was advertised: "+
				"native=%v trc20=%v", native.WithdrawalEnabled, trc20.WithdrawalEnabled)
		}
		if native.SweepEnabled || trc20.SweepEnabled {
			t.Fatalf("no sweep lane was composed but consolidation was advertised: "+
				"native=%v trc20=%v", native.SweepEnabled, trc20.SweepEnabled)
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

// requireCapabilityNetwork pins the two properties every published capability
// shares: it names the network that was actually provisioned, and it carries
// the revision this process pinned.
//
// A zero revision is the failure worth naming. It compares unequal to every
// asset's own revision, so the merchant API closes the whole network — fail
// closed, but as an accident rather than a decision, and unreadable afterwards.
func requireCapabilityNetwork(
	t *testing.T, networkID uuid.UUID, capabilities ...repositories.RuntimeAssetCapability,
) {
	t.Helper()
	for _, capability := range capabilities {
		if capability.NetworkID != networkID {
			t.Fatalf("%s capability names network %s, want %s",
				capability.Standard, capability.NetworkID, networkID)
		}
		if capability.AllowlistRevision <= 0 {
			t.Fatalf("%s capability carries revision %d; a zero equals no asset's "+
				"own revision and closes the network by accident",
				capability.Standard, capability.AllowlistRevision)
		}
	}
}
