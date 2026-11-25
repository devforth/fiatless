package chains

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type composedChain struct {
	networkID  uuid.UUID
	hook       walletallocation.ActivationHook
	allocators []*walletallocation.ManagerAllocator
	history    func(context.Context) error
}

func TestAllocatingAWalletEnqueuesAndCompletesItsHistory(t *testing.T) {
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
			// Taken from the family's own allocator: a type no allocator claims never leaves 'queued'.
			var requested string
			for _, allocator := range chain.allocators {
				if allocator.NetworkID() == chain.networkID {
					requested = allocator.AddressType()
				}
			}
			if requested == "" {
				t.Fatalf("no allocator serves network %s", chain.networkID)
			}
			walletID := seedQueuedDepositWalletFor(t, db, chain.networkID, requested)

			store, err := walletallocation.NewSQLStore(db, chain.hook)
			if err != nil {
				t.Fatalf("compose the allocation store: %v", err)
			}
			registry, err := walletallocation.NewRegistry(chain.allocators...)
			if err != nil {
				t.Fatalf("compose the allocator registry: %v", err)
			}
			worker, err := walletallocation.NewWorker(
				store, registry, walletallocation.Config{
					Enabled:           true,
					LeaseDuration:     walletallocation.DefaultLeaseDuration,
					HeartbeatPeriod:   walletallocation.DefaultHeartbeatPeriod,
					PollPeriod:        walletallocation.DefaultPollPeriod,
					RetryBaseDelay:    walletallocation.DefaultRetryBaseDelay,
					RetryMaximumDelay: walletallocation.DefaultRetryMaximumDelay,
					AttemptTimeout:    walletallocation.DefaultAttemptTimeout,
				})
			if err != nil {
				t.Fatalf("compose the allocation worker: %v", err)
			}
			ctx := context.Background()
			handled, err := worker.RunOnce(ctx)
			if err != nil || !handled {
				t.Fatalf("allocate the queued deposit wallet = (%v, %v)", handled, err)
			}

			var jobs []models.HistoryBackfillJob
			if err := db.Where("deposit_wallet_id = ?", walletID).Find(&jobs).Error; err != nil {
				t.Fatalf("read the enqueued history jobs: %v", err)
			}
			if len(jobs) == 0 {
				t.Fatal("allocation enqueued no history job; the wallet is active, the " +
					"merchant has an address, and its history will never run")
			}

			for cycle := 0; cycle < 4; cycle++ {
				if err := chain.history(ctx); err != nil {
					t.Fatalf("history cycle %d: %v", cycle, err)
				}
			}
			var deposit models.DepositWallet
			if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
				t.Fatalf("read the deposit wallet: %v", err)
			}
			if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
				t.Fatalf("a newly allocated wallet is still %q; every consolidation query "+
					"requires 'completed', so this address would never be swept",
					deposit.HistorySyncStatus)
			}
			// The floor completion rests on; without it the adapters refuse to certify the wallet.
			var floor *int64
			if err := db.Raw(
				`SELECT history_floor_position FROM deposit_wallets WHERE id = ?`,
				walletID,
			).Scan(&floor).Error; err != nil {
				t.Fatalf("read the recorded history floor: %v", err)
			}
			if floor == nil {
				t.Fatal("allocation recorded no history floor, so this wallet's " +
					"completion rests on a provider's short page that nothing can " +
					"distinguish from a truncated index")
			}
			if *floor < 0 {
				t.Fatalf("recorded history floor = %d, want a real chain position", *floor)
			}
		})
	}
}

func seedQueuedDepositWalletFor(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, requestedAddressType string,
) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	walletID := uuid.New()
	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets
		 WHERE blockchain_id = ? AND asset_key = 'native'
	`, networkID).Row().Scan(&assetID); err != nil {
		t.Fatalf("read the network's native asset: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, BlockchainID: networkID,
		ExternalID:           "new-wallet-" + walletID.String(),
		RequestedAddressType: requestedAddressType,
		Status:               models.DepositWalletStatusQueued,
		HistorySyncStatus:    models.DepositHistorySyncStatusPending,
		MaxAttempts:          5, NextAttemptAt: &now,
		RequestedBy: "new-wallet-test", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed the queued deposit wallet: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: networkID,
		ChainAssetID: assetID, AllowlistRevision: 1, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed the requested asset: %v", err)
	}
	return walletID
}

func composedBitcoinChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	chain := provisionedBitcoinChainWithIndex(t, db, 0)
	allocators, err := chain.DepositWalletAllocators()
	if err != nil {
		t.Fatalf("build the Bitcoin allocators: %v", err)
	}
	return composedChain{
		networkID:  constants.GetBitcoinBlockchainID(models.BitcoinSignet),
		hook:       chain.ActivationHook(),
		allocators: allocators,
		history:    chain.bundle.HistoryTask().Do,
	}
}

func composedSolanaChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), nil)
	if err != nil {
		t.Fatalf("provision testnet Solana: %v", err)
	}
	allocators, err := chain.DepositWalletAllocators()
	if err != nil {
		t.Fatalf("build the Solana allocators: %v", err)
	}
	return composedChain{
		networkID: chain.bundle.NetworkID(), hook: chain.ActivationHook(),
		allocators: allocators, history: chain.bundle.HistoryTask().Do,
	}
}

func composedXRPLChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	chain := provisionedXRPLChain(t, db, xrplSweepTestNode(t), nil)
	allocators, err := chain.DepositWalletAllocators()
	if err != nil {
		t.Fatalf("build the XRPL allocators: %v", err)
	}
	return composedChain{
		networkID:  constants.GetXRPLBlockchainID(models.XRPLTestnet),
		hook:       chain.ActivationHook(),
		allocators: allocators,
		history:    chain.bundle.HistoryTask().Do,
	}
}

func composedEVMChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionEVMChain(t, db, evmCompositionNode(t), nil)
	if err != nil {
		t.Fatalf("provision testnet EVM: %v", err)
	}
	allocators, err := chain.DepositWalletAllocators()
	if err != nil {
		t.Fatalf("build the EVM allocators: %v", err)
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
		networkID:  constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia),
		hook:       chain.ActivationHook(),
		allocators: allocators,
		history:    history,
	}
}

func composedTronChain(t *testing.T, db *gorm.DB) composedChain {
	t.Helper()
	seedBuiltinBindingNetworks(t, db)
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
	chain, err := provisionTronChain(t, db,
		startTronCompositionNode(t, tronruntime.NileReference), map[string]string{
			"TRONSCAN_BASE_URL": index.URL,
		})
	if err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	allocators, err := chain.DepositWalletAllocators()
	if err != nil {
		t.Fatalf("build the Tron allocators: %v", err)
	}
	return composedChain{
		networkID:  constants.GetTronBlockchainID(models.TronTestnetNile),
		hook:       chain.ActivationHook(),
		allocators: allocators,
		history:    chain.bundle.HistoryTask().Do,
	}
}
