package chains

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type composedChain struct {
	networkID uuid.UUID
	module    Chain
	history   func(context.Context) error
}

// Through POST /wallets' own store and each family's own manager, then its history task: the address is answered at
// once, and the history pass alone certifies it from the floor the creation wrote: EVM by its node-state job, every
// other family by its node's freshness probe, which queues no job. An address created without assets, which accepts
// every asset of its network, completes as one created for its native asset does.
func TestCreatingAWalletQueuesAndCompletesItsHistory(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name  string
		build func(*testing.T, *gorm.DB) composedChain
	}{
		{name: "bitcoin", build: composedBitcoinChain},
		{name: "evm", build: composedEVMChain},
		{name: "solana", build: composedSolanaChain},
		{name: "tron", build: composedTronChain},
		{name: "xrpl", build: composedXRPLChain},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			chain := testCase.build(t, db)
			store := publicAPIStore(t, db, []Chain{chain.module})
			wallets := map[string]uuid.UUID{}
			for _, all := range []bool{false, true} {
				label := "new-wallet-" + uuid.NewString()
				params := repositories.CreateDepositWalletParams{NetworkID: chain.networkID, ExternalID: label,
					AllAssets: all, RequestedBy: "new-wallet-history-test"}
				if !all {
					params.AssetIDs = []uuid.UUID{nativeAssetID(chain.networkID)}
				}
				if _, err := store.CreateDepositWallet(context.Background(), admissionClaim(label), params); err != nil {
					t.Fatalf("create the deposit wallet (every asset: %t): %v", all, err)
				}
				var walletID uuid.UUID
				if err := db.Raw(`SELECT id FROM deposit_wallets WHERE external_id = ? AND address IS NOT NULL`, label).
					Row().Scan(&walletID); err != nil || walletID == uuid.Nil {
					t.Fatalf("the created wallet has no address: %s (%v)", walletID, err)
				}
				wallets[map[bool]string{false: "native", true: "every asset"}[all]] = walletID
				if testCase.name == "tron" {
					// The fixture's scanner anchors at genesis, a floor no probe can judge at; a real one sits far above.
					testutil.MustExec(t, db, `UPDATE deposit_wallets SET history_floor_position = 1 WHERE id = ?`, walletID)
				}
			}
			ctx := context.Background()
			for cycle := 0; cycle < 4; cycle++ {
				if err := chain.history(ctx); err != nil {
					t.Fatalf("history cycle %d: %v", cycle, err)
				}
			}
			for accepts, walletID := range wallets {
				var jobs int64
				if err := db.Model(&models.HistoryBackfillJob{}).Where("deposit_wallet_id = ?", walletID).
					Count(&jobs).Error; err != nil || (jobs == 0) == (testCase.name == "evm") {
					t.Fatalf("%s: the history pass queued %d job(s) (%v): only EVM's node-state proof is a job",
						accepts, jobs, err)
				}
				var deposit models.DepositWallet
				if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
					t.Fatalf("read the deposit wallet: %v", err)
				}
				if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
					t.Fatalf("a new wallet for %s is still %q (%v); every consolidation query requires 'completed', "+
						"so this address would never be swept", accepts, deposit.HistorySyncStatus,
						deposit.HistorySyncFailureCode)
				}
				// The floor completion rests on; without it the adapters refuse to certify the wallet.
				if deposit.HistoryFloorPosition == nil || *deposit.HistoryFloorPosition < 0 {
					t.Fatalf("creation recorded the history floor %v, want a real chain position: completion would "+
						"rest on a provider's short page that nothing tells from a truncated index",
						deposit.HistoryFloorPosition)
				}
			}
		})
	}
}

func composedBitcoinChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	chain := provisionedBitcoinChainWithIndex(t, db, 0)
	return composedChain{
		networkID: constants.GetBitcoinBlockchainID(models.BitcoinSignet),
		module:    chain, history: chain.bundle.HistoryTask().Do,
	}
}

func composedSolanaChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), nil)
	if err != nil {
		t.Fatalf("provision testnet Solana: %v", err)
	}
	return composedChain{networkID: chain.bundle.NetworkID(), module: chain, history: chain.bundle.HistoryTask().Do}
}

func composedXRPLChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	chain := provisionedXRPLChain(t, db, xrplSweepTestNode(t), nil)
	return composedChain{
		networkID: constants.GetXRPLBlockchainID(models.XRPLTestnet),
		module:    chain, history: chain.bundle.HistoryTask().Do,
	}
}

func composedEVMChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	head := &atomic.Int64{}
	head.Store(100)
	// The proof reads the new wallet's own state on the node: an untouched account.
	chain, err := provisionEVMChain(t, db, newStateNode(t, evmSepoliaChainID, head).url, nil)
	if err != nil {
		t.Fatalf("provision testnet EVM: %v", err)
	}
	var history func(context.Context) error
	for _, scheduled := range chain.Tasks() {
		if scheduled.Name == "canonical-evm-history-backfill" {
			history = scheduled.Do
		}
	}
	if history == nil {
		t.Fatal("the composed EVM schedule carries no history task")
	}
	return composedChain{
		networkID: constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia),
		module:    chain, history: history,
	}
}

func composedTronChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionTronChain(t, db, startTronCompositionNode(t, tronruntime.NileReference),
		map[string]string{"TRONSCAN_BASE_URL": emptyTronscan(t)})
	if err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	return composedChain{
		networkID: constants.GetTronBlockchainID(models.TronTestnetNile),
		module:    chain, history: chain.bundle.HistoryTask().Do,
	}
}

// A Tronscan that knows no transaction of any account.
func emptyTronscan(t *testing.T) string {
	t.Helper()
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/block" {
			// Tronscan's tip, past any boundary: the treasury's walk has no floor and reads it first.
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"number": 1 << 40}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total": 0, "data": []any{}})
	}))
	t.Cleanup(index.Close)
	return index.URL
}
