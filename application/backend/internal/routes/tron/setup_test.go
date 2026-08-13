package tron

import (
	"context"
	"sync"
	"testing"

	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
	"fiatless/internal/wallets/tron"
	"fiatless/pkg/wallet"

	httpin_integration "github.com/ggicci/httpin/integration"
	"github.com/go-co-op/gocron/v2"
	"github.com/gorilla/mux"
	"gorm.io/gorm"
)

// httpinOnce guards the global httpin gorilla/mux integration registration so
// it runs exactly once across the whole test binary.
var httpinOnce sync.Once

// testEnv bundles everything a Tron route test needs: a dedicated, throwaway
// Postgres database and the wired-up application globals pointing at it.
type testEnv struct {
	DB           *gorm.DB
	Repositories *repositories.Repositories
	Router       *mux.Router
	Manager      *tron.WalletManager
}

func setupTestEnv(t *testing.T) *testEnv {
	t.Helper()

	db := testutil.NewPostgresDB(t)
	repos := repositories.NewRepositories(db)

	if err := constants.InitDatabaseData(context.Background(), repos); err != nil {
		t.Fatalf("seed reference data: %v", err)
	}

	mnemonic := testutil.LoadEnv(t)["TRON_WALLET_MNEMONIC"]
	if mnemonic == "" {
		t.Fatal("TRON_WALLET_MNEMONIC is not set in test.env")
	}

	manager := tron.NewWalletManager(
		wallet.NewBIP44KeyGenerator(mnemonic, ""),
		nil, // node client unused: key derivation is offline + DB only
		repos,
		models.TronTestnetNile,
	)
	if err := manager.Init(); err != nil {
		t.Fatalf("init tron wallet manager: %v", err)
	}

	return &testEnv{DB: db, Repositories: repos, Router: newTronRouter(manager, repos), Manager: manager}
}

// newTronRouter builds the Tron subrouter through the same Handler.Register path
// production uses, so tests exercise the identical middleware + handler chain.
func newTronRouter(manager *tron.WalletManager, repos *repositories.Repositories) *mux.Router {
	httpinOnce.Do(func() {
		httpin_integration.UseGorillaMux("path", mux.Vars)
	})

	router := mux.NewRouter()
	scheduler, err := gocron.NewScheduler()
	if err != nil {
		panic(err)
	}
	NewHandler(manager, repos, models.TronTestnetNile, scheduler, tasks.NewTaskFactory()).Register(router)
	return router
}
