package chains

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type composedChain struct {
	networkID uuid.UUID
	module    Chain
}

// The history task of the schedule the family hands the scheduler.
func (c composedChain) history(t *testing.T) tasks.Task {
	t.Helper()
	scheduled := c.module.(TaskProvider).Tasks()
	index := slices.IndexFunc(scheduled, func(task tasks.Task) bool { return strings.Contains(task.Name, "-history-") })
	if index < 0 {
		t.Fatal("the composed schedule carries no history task")
	}
	return scheduled[index]
}

// Through POST /wallets' own store and each family's own manager, then its history task: the address is answered at
// once, and the history pass alone certifies it from the floor the creation wrote: EVM by its node-state job, every
// other family by its node's freshness probe, which queues no job.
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
			label := "new-wallet-" + uuid.NewString()
			if _, err := store.CreateDepositWallet(context.Background(), repositories.CreateDepositWalletParams{
				NetworkID: chain.networkID, ExternalID: label, RequestedBy: "new-wallet-history-test"}); err != nil {
				t.Fatalf("create the deposit wallet: %v", err)
			}
			var walletID uuid.UUID
			// The scanner tracks the wallets row, so the answered address must be that row's, on the same network.
			if err := db.Raw(`SELECT deposit.id FROM deposit_wallets AS deposit
				JOIN wallets AS wallet ON wallet.id = deposit.wallet_id AND wallet.address = deposit.address
				JOIN wallet_meta AS meta ON meta.id = wallet.meta_id AND meta.blockchain_id = deposit.blockchain_id
				WHERE deposit.external_id = ?`, label).Row().Scan(&walletID); err != nil {
				t.Fatalf("the created address is not its wallets row's address on the same network: %v", err)
			}
			if testCase.name == "tron" {
				// The fixture's scanner anchors at genesis, a floor no probe can judge at; a real one sits far above.
				testutil.MustExec(t, db, `UPDATE deposit_wallets SET history_floor_position = 1 WHERE id = ?`, walletID)
			}
			history, defaults := chain.history(t), historybackfill.DefaultConfig()
			if floor := defaults.AttemptTimeout + defaults.ShutdownBudget; history.Timeout <= floor {
				t.Fatalf("the history task ends after %s, inside one attempt and its shutdown (%s): no attempt could "+
					"record its outcome", history.Timeout, floor)
			}
			for cycle := range 4 {
				if err := history.Do(context.Background()); err != nil {
					t.Fatalf("history cycle %d: %v", cycle, err)
				}
			}
			var jobs int64
			if err := db.Model(&models.HistoryBackfillJob{}).Where("deposit_wallet_id = ?", walletID).
				Count(&jobs).Error; err != nil || (jobs == 0) == (testCase.name == "evm") {
				t.Fatalf("the history pass queued %d job(s) (%v): only EVM's node-state proof is a job", jobs, err)
			}
			var deposit models.DepositWallet
			if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
				t.Fatalf("read the deposit wallet: %v", err)
			}
			if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
				t.Fatalf("a new wallet is still %q (%v); every consolidation query requires 'completed', "+
					"so this address would never be swept", deposit.HistorySyncStatus, deposit.HistorySyncFailureCode)
			}
			// The floor completion rests on; without it the adapters refuse to certify the wallet.
			if deposit.HistoryFloorPosition == nil || *deposit.HistoryFloorPosition < 0 {
				t.Fatalf("creation recorded the history floor %v, want a real chain position: completion would "+
					"rest on a provider's short page that nothing tells from a truncated index",
					deposit.HistoryFloorPosition)
			}
		})
	}
}

func composedBitcoinChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	chain := provisionedBitcoinChain(t, db)
	return composedChain{
		networkID: chainids.GetBitcoinBlockchainID(models.BitcoinSignet),
		module:    chain,
	}
}

func composedSolanaChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), nil)
	if err != nil {
		t.Fatalf("provision testnet Solana: %v", err)
	}
	return composedChain{networkID: chain.bundle.NetworkID(), module: chain}
}

func composedXRPLChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	chain := provisionedXRPLChain(t, db, xrplSweepTestNode(t), nil)
	return composedChain{
		networkID: chainids.GetXRPLBlockchainID(models.XRPLTestnet),
		module:    chain,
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
	return composedChain{
		networkID: chainids.GetEthereumBlockchainID(models.EthereumTestnetSepolia),
		module:    chain,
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
		networkID: chainids.GetTronBlockchainID(models.TronTestnetNile),
		module:    chain,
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
