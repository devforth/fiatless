package app

import (
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/builtins"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
)

// Through app.New as the runtime role: a treasury another seed derives halts its own network instead of leaving it
// out. The network composes and keeps scanning, writes no custody root and offers no deposit address, payout or
// sweep, while the other network keeps all three.
func TestATreasuryAnotherSeedDerivesHaltsOnlyItsNetwork(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	fixture := addEVMNetworks(t, healthyEVMChainID, misconfiguredEVMChainID)
	t.Setenv("EVM_OUTBOUND_ENABLED", "true")
	setFeeLimits(t, healthyEVMChainID, misconfiguredEVMChainID)
	halted, healthy := evmNetworkID(misconfiguredEVMChainID), evmNetworkID(healthyEVMChainID)
	const another = "0x1111111111111111111111111111111111111111"
	if err := builtins.SeedEVMNetwork(t.Context(), repositories.NewRepositories(admin), "evm-80003", "EVM-80003", "T", "",
		"testnet"); err != nil {
		t.Fatalf("write the network's rows: %v", err)
	}
	now := time.Now().UTC()
	if err := admin.Create(&models.ChainSignerBinding{
		BlockchainID: halted, SignerProfile: "app-signer", DerivationScheme: "bip44", CoinType: 60,
		MainAddress: another, MainDerivationPath: "m/44'/60'/0'/0/0",
		ActivatedAt: now, CreatedBy: "test", ChangeReason: "another custody identity", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("stage the other custody identity: %v", err)
	}

	application := composeApp(t)
	requireComposed(t, application, "Bitcoin", evmChainName)
	if len(application.ChainFailures) != 0 {
		t.Fatalf("a halt left out %v", application.ChainFailures)
	}
	evm := composedChain(t, application, evmChainName)
	if got := chains.EnabledBlockchainIDs([]chains.Chain{evm}); len(got) != 2 {
		t.Fatalf("EVM runs %v, want the halted network beside the healthy one", got)
	}
	halts := evm.(chains.TreasuryHaltReporter).TreasuryHalts()
	if len(halts) != 1 || halts[0].BlockchainID != halted || halts[0].Network != "eip155:80003" ||
		halts[0].Bound != another || halts[0].Derived == another {
		t.Fatalf("halts = %+v, want eip155:80003 bound to %s alone", halts, another)
	}

	capabilities, err := chains.CollectPublicAssetCapabilities(application.Chains)
	if err != nil {
		t.Fatal(err)
	}
	paying := false
	for _, capability := range capabilities {
		switch capability.NetworkID {
		case halted:
			if capability.DepositEnabled || capability.WithdrawalEnabled || capability.SweepEnabled {
				t.Fatalf("the halted network advertises %+v", capability)
			}
		case healthy:
			paying = paying || capability.DepositEnabled && capability.WithdrawalEnabled
		}
	}
	if !paying {
		t.Fatalf("the healthy network stopped taking deposits or paying out: %+v", capabilities)
	}
	// The lanes that sign hold the healthy network alone, so nothing already queued on the halted one is sent.
	ceilings, openers := chains.CollectPayoutCeilings(application.Chains), chains.CollectSweepSessionOpeners(application.Chains)
	_, paysHealthy := ceilings[healthy]
	_, paysHalted := ceilings[halted]
	_, sweepsHealthy := openers[healthy]
	_, sweepsHalted := openers[halted]
	if !paysHealthy || paysHalted || !sweepsHealthy || sweepsHalted {
		t.Fatalf("payout lane holds healthy %t, halted %t; sweep lane holds healthy %t, halted %t", paysHealthy,
			paysHalted, sweepsHealthy, sweepsHalted)
	}
	if roots := countWhere(t, admin, "wallet_meta", halted); roots != 0 {
		t.Fatalf("the halted network wrote %d custody roots", roots)
	}
	requireScans(t, application, admin, fixture.heads[misconfiguredEVMChainID], halted)
	requireScans(t, application, admin, fixture.heads[healthyEVMChainID], healthy)
}
