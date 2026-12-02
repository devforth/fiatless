package core_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/wallets/core"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

type derivedWallet struct {
	index   uint32
	address string
}

func newManager(
	repos *repositories.Repositories,
	blockchainID uuid.UUID,
	deriveAddress func(uint32) string,
) *core.Manager[*derivedWallet] {
	return core.New(core.Driver[*derivedWallet]{
		Repos:        repos,
		BlockchainID: blockchainID,
		DerivationPath: func(index uint32) string {
			return fmt.Sprintf("m/bootstrap-test/%d", index)
		},
		Derive: func(index uint32) (*derivedWallet, error) {
			return &derivedWallet{index: index, address: deriveAddress(index)}, nil
		},
		AddressOf: func(wallet *derivedWallet) string {
			return wallet.address
		},
	})
}

// One wallet in its own transaction, as POST /wallets creates it in its own.
func createWallet(db *gorm.DB, manager *core.Manager[*derivedWallet], id uuid.UUID) (*derivedWallet, error) {
	var created *derivedWallet
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		created, err = manager.CreateWallet(context.Background(), tx, id)
		return err
	})
	return created, err
}

func seedBlockchains(t *testing.T, db *gorm.DB, count int) []uuid.UUID {
	t.Helper()

	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "wallet-bootstrap-" + coinID.String(), Name: "Wallet bootstrap coin", Symbol: "WBT",
	}).Error; err != nil {
		t.Fatalf("seed native coin: %v", err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID:           chainID,
		Code:         "wallet-bootstrap-" + uuid.NewString(),
		Name:         "Wallet bootstrap integration test",
		Symbol:       "WBT",
		NativeCoinID: &coinID,
		IsActive:     true,
	}).Error; err != nil {
		t.Fatalf("seed chain: %v", err)
	}

	ids := make([]uuid.UUID, count)
	for i := range ids {
		ids[i] = uuid.New()
		if err := db.Omit(clause.Associations).Create(&models.Blockchain{
			ID:      ids[i],
			ChainID: chainID,
			Name:    fmt.Sprintf("Wallet bootstrap network %d", i),
			Symbol:  "WBT",
			Network: models.BlockchainNetwork(fmt.Sprintf("BOOTSTRAP_TEST_%d", i)),
		}).Error; err != nil {
			t.Fatalf("seed blockchain %d: %v", i, err)
		}
	}
	return ids
}

func TestConcurrentManagersBootstrapOneIdentityAndAllocateDistinctWallets(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedBlockchains(t, db, 1)[0]
	mainAddress := "shared-bootstrap-main-" + uuid.NewString()
	deriveAddress := func(index uint32) string {
		if index == 0 {
			return mainAddress
		}
		return fmt.Sprintf("shared-bootstrap-deposit-%d-%s", index, blockchainID)
	}

	// Separate repositories and managers over one database, as independent processes would be.
	managerA := newManager(repositories.NewRepositories(db), blockchainID, deriveAddress)
	managerB := newManager(repositories.NewRepositories(db), blockchainID, deriveAddress)

	start := make(chan struct{})
	initErrors := make(chan error, 2)
	for _, manager := range []*core.Manager[*derivedWallet]{managerA, managerB} {
		manager := manager
		go func() {
			<-start
			initErrors <- manager.Init()
		}()
	}
	close(start)
	for range 2 {
		if err := <-initErrors; err != nil {
			t.Fatalf("initialize concurrent manager: %v", err)
		}
	}

	var metas []models.WalletMeta
	if err := db.Where("blockchain_id = ? AND main_wallet = ?", blockchainID, mainAddress).Find(&metas).Error; err != nil {
		t.Fatalf("load bootstrapped wallet metadata: %v", err)
	}
	if len(metas) != 1 {
		t.Fatalf("wallet metadata rows = %d, want 1", len(metas))
	}
	var mainWallets []models.Wallet
	if err := db.Where("meta_id = ? AND address = ? AND index = 0", metas[0].ID, mainAddress).Find(&mainWallets).Error; err != nil {
		t.Fatalf("load bootstrapped main wallet: %v", err)
	}
	if len(mainWallets) != 1 {
		t.Fatalf("main wallet rows = %d, want 1", len(mainWallets))
	}

	type allocationResult struct {
		wallet *derivedWallet
		err    error
	}
	commandIDs := [2]uuid.UUID{uuid.New(), uuid.New()}
	allocations := make(chan allocationResult, 2)
	start = make(chan struct{})
	for i, manager := range []*core.Manager[*derivedWallet]{managerA, managerB} {
		i, manager := i, manager
		go func() {
			<-start
			wallet, err := createWallet(db, manager, commandIDs[i])
			allocations <- allocationResult{wallet: wallet, err: err}
		}()
	}
	close(start)

	allocated := make([]*derivedWallet, 0, 2)
	for range 2 {
		result := <-allocations
		if result.err != nil {
			t.Fatalf("allocate concurrent reserved wallet: %v", result.err)
		}
		allocated = append(allocated, result.wallet)
	}
	if allocated[0].index == allocated[1].index {
		t.Fatalf("allocated duplicate index %d", allocated[0].index)
	}
	if allocated[0].address == allocated[1].address {
		t.Fatalf("allocated duplicate address %q", allocated[0].address)
	}
	indices := map[uint32]bool{allocated[0].index: true, allocated[1].index: true}
	if !indices[1] || !indices[2] {
		t.Fatalf("allocated indices = %v, want 1 and 2", indices)
	}

	var stored []models.Wallet
	if err := db.Where("id IN ?", commandIDs[:]).Find(&stored).Error; err != nil {
		t.Fatalf("load reserved wallets: %v", err)
	}
	if len(stored) != 2 {
		t.Fatalf("reserved wallet rows = %d, want 2", len(stored))
	}
	for _, wallet := range stored {
		if wallet.MetaID != metas[0].ID {
			t.Fatalf("reserved wallet %s meta = %s, want %s", wallet.ID, wallet.MetaID, metas[0].ID)
		}
	}
}

func TestBlockchainScopedMetadataAndWalletLookupWithCollidingAddresses(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainIDs := seedBlockchains(t, db, 2)
	mainAddress := "cross-chain-shared-main-" + uuid.NewString()
	collidingAddress := "cross-chain-shared-deposit-" + uuid.NewString()

	deriveA := func(index uint32) string {
		switch index {
		case 0:
			return mainAddress
		case 1:
			return collidingAddress
		default:
			return fmt.Sprintf("chain-a-%d", index)
		}
	}
	deriveB := func(index uint32) string {
		switch index {
		case 0:
			return mainAddress
		case 2:
			return collidingAddress
		default:
			return fmt.Sprintf("chain-b-%d", index)
		}
	}

	reposA := repositories.NewRepositories(db)
	reposB := repositories.NewRepositories(db)
	managerA := newManager(reposA, blockchainIDs[0], deriveA)
	managerB := newManager(reposB, blockchainIDs[1], deriveB)
	if err := managerA.Init(); err != nil {
		t.Fatalf("initialize chain A manager: %v", err)
	}
	if err := managerB.Init(); err != nil {
		t.Fatalf("initialize chain B manager: %v", err)
	}

	metaA, err := reposA.WalletMeta.GetWalletMetaByBlockchainIDAndWalletAddress(context.Background(), blockchainIDs[0], mainAddress)
	if err != nil {
		t.Fatalf("load chain A wallet metadata: %v", err)
	}
	metaB, err := reposB.WalletMeta.GetWalletMetaByBlockchainIDAndWalletAddress(context.Background(), blockchainIDs[1], mainAddress)
	if err != nil {
		t.Fatalf("load chain B wallet metadata: %v", err)
	}
	if metaA.ID == metaB.ID {
		t.Fatalf("different blockchains share wallet metadata id %s", metaA.ID)
	}

	for _, wallet := range []models.Wallet{
		{
			ID:             uuid.New(),
			Address:        collidingAddress,
			MetaID:         metaA.ID,
			Index:          1,
			DerivationPath: "m/bootstrap-test/1",
		},
		{
			ID:             uuid.New(),
			Address:        collidingAddress,
			MetaID:         metaB.ID,
			Index:          2,
			DerivationPath: "m/bootstrap-test/2",
		},
	} {
		wallet := wallet
		if err := db.Omit(clause.Associations).Create(&wallet).Error; err != nil {
			t.Fatalf("seed colliding wallet for metadata %s: %v", wallet.MetaID, err)
		}
	}

	walletA, err := managerA.GetWallet(collidingAddress)
	if err != nil {
		t.Fatalf("get chain A colliding wallet: %v", err)
	}
	walletB, err := managerB.GetWallet(collidingAddress)
	if err != nil {
		t.Fatalf("get chain B colliding wallet: %v", err)
	}
	if walletA.index != 1 {
		t.Fatalf("chain A lookup index = %d, want 1", walletA.index)
	}
	if walletB.index != 2 {
		t.Fatalf("chain B lookup index = %d, want 2", walletB.index)
	}

	var metadataCount int64
	if err := db.Model(&models.WalletMeta{}).Where("main_wallet = ?", mainAddress).Count(&metadataCount).Error; err != nil {
		t.Fatalf("count shared-address wallet metadata: %v", err)
	}
	if metadataCount != 2 {
		t.Fatalf("shared-address wallet metadata rows = %d, want 2", metadataCount)
	}
	var mainWalletCount int64
	if err := db.Model(&models.Wallet{}).Where("address = ? AND index = 0", mainAddress).Count(&mainWalletCount).Error; err != nil {
		t.Fatalf("count shared-address main wallets: %v", err)
	}
	if mainWalletCount != 2 {
		t.Fatalf("shared-address main wallet rows = %d, want 2", mainWalletCount)
	}
}
