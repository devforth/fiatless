package chains

import (
	"context"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	chainprovisioning "github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func enterEVMNativeSweepPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	assetID := chainprovisioning.DeriveCanonicalAssetID(blockchainID, "native")
	if _, err := ops.SetSweepPolicy(context.Background(), db, ops.SetSweepPolicyRequest{
		ChainAssetID: assetID, MinimumSweepAmount: "0.01", RetainAmount: "0",
		Operator: "composition-test-operator", Reason: "sweep lane acceptance",
	}, sweeps.ValidateEnteredPolicy); err != nil {
		t.Fatalf("enter the native sweep policy: %v", err)
	}
	return assetID
}

// A broken newest fee policy prices nothing: never an older revision nor the compiled default. With every network's
// policy broken, every network skips its payouts and sweeps, and the chain still takes deposits, naming each skip.
func TestAnEVMChainWhoseEveryFeePolicyIsBrokenStillTakesDeposits(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	sepolia := chainids.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	bsc := chainids.GetBSCBlockchainID(models.BSCTestnet)
	valid, _ := evmoutbound.DefaultPolicy(evmSepoliaChainID)
	if _, err := evmoutbound.WritePolicyRevision(db, sepolia, 0, valid, "test", "the first revision"); err != nil {
		t.Fatalf("write Sepolia's first revision: %v", err)
	}
	plantBrokenFeePolicy(t, db, sepolia, 2)
	plantBrokenFeePolicy(t, db, bsc, 1)
	chain, err := provisionEVMChain(t, db, evmCompositionNode(t), map[string]string{
		"BSC_WALLET_MNEMONIC":  evmTestMnemonic,
		"BSC_NODE_URL":         evmCompositionNodeFor(t, evmBSCTestnetChainID),
		"BSC_RPS":              "50",
		"EVM_OUTBOUND_ENABLED": "true",
	})
	if err != nil {
		t.Fatalf("every network's broken fee policy left the EVM chain out: %v", err)
	}
	if chain.sweepWorker != nil || len(chain.sweepNetworkIDs) != 0 {
		t.Fatal("a sweep lane composed with no network priced")
	}
	if chain.withdrawalWorker != nil {
		t.Fatalf("a payout lane composed with no network priced: %v", chain.withdrawalWorker.PayoutCeilings())
	}
	names := taskNames(chain)
	requireNoTask(t, names, "sweep")
	requireNoTask(t, names, "withdrawal")
	for _, networkID := range []uuid.UUID{sepolia, bsc} {
		requireTask(t, names, "canonical-evm-live-"+networkID.String())
	}
	skipped := chain.SkippedSweeps()
	if len(skipped) != 2 {
		t.Fatalf("skipped sweeps = %q, want both networks", skipped)
	}
	for _, skip := range skipped {
		if !strings.Contains(skip, "is invalid") || !strings.Contains(skip, "network page") {
			t.Fatalf("the skip %q does not say why and what to do", skip)
		}
	}
	for _, capability := range chain.PublicAssetCapabilities() {
		if !capability.DepositEnabled || capability.SweepEnabled || capability.WithdrawalEnabled {
			t.Fatalf("capability %+v, want deposits on and no payout or consolidation advertised", capability)
		}
	}
}
