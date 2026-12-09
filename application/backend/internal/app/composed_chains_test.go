package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/builtins"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/db"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

var onlyBitcoinActive = map[string]bool{
	"bitcoin": true,
	"bsc":     false, "ethereum": false, "solana": false, "tron": false, "xrpl": false,
}

func TestOnlyComposedChainsAreActive(t *testing.T) {
	// composeEnvironment configures Bitcoin and nothing else.
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	mnemonic := os.Getenv("BITCOIN_WALLET_MNEMONIC")

	// A first boot without Bitcoin: nothing was ever provisioned, so every family is off.
	t.Setenv("BITCOIN_WALLET_MNEMONIC", "")
	assertActiveChains(t, composeApp(t), map[string]bool{
		"bitcoin": false,
		"bsc":     false, "ethereum": false, "solana": false, "tron": false, "xrpl": false,
	})

	t.Setenv("BITCOIN_WALLET_MNEMONIC", mnemonic)
	assertActiveChains(t, composeApp(t), onlyBitcoinActive)

	// Bitcoin was provisioned, so another replica may still run it: this one leaves the flag alone.
	t.Setenv("BITCOIN_WALLET_MNEMONIC", "")
	assertActiveChains(t, composeApp(t), onlyBitcoinActive)
}

// Every replica shares the flag and every money selector joins on it.
func TestAReplicaThatFailsAChainDoesNotSilenceItForTheOthers(t *testing.T) {
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	composed := composeApp(t)

	// Replica B, same database, its Bitcoin node on another network.
	t.Setenv("BITCOIN_NODE_URL", bitcoinGenesisNode(t, "deadbeef"))
	failed := composeApp(t)
	if len(failed.ChainFailures) != 1 || failed.ChainFailures[0].Chain != "Bitcoin" {
		t.Fatalf("replica B failures = %#v, want its Bitcoin", failed.ChainFailures)
	}
	assertActiveChains(t, failed, onlyBitcoinActive)

	// What the flag gates: replica A still hands out Bitcoin addresses.
	store, err := composed.PublicAPIStore()
	if err != nil {
		t.Fatalf("build replica A's public API store: %v", err)
	}
	networkID := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	if _, err := createDepositWallet(store, networkID,
		provisioning.DeriveCanonicalAssetID(networkID, "native"), "after-replica-b"); err != nil {
		t.Fatalf("replica B's failed boot silenced Bitcoin for replica A: %v", err)
	}
}

// B looked before A's first Bitcoin identity committed; without the lock it lowers what A just raised.
func TestAReplicaCannotLowerAFamilyAnotherIsRaising(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	if err := builtins.Seed(context.Background(), repositories.NewRepositories(db)); err != nil {
		t.Fatalf("seed the chain families: %v", err)
	}
	// Replica A mid-boot: the identity its Provision writes and its raise, uncommitted.
	raising := db.Begin()
	t.Cleanup(func() { raising.Rollback() })
	now := time.Now().UTC()
	for _, statement := range []func() error{
		func() error {
			return raising.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, composedChainsLock).Error
		},
		func() error {
			return raising.Create(&models.ChainRuntimeIdentity{
				BlockchainID: constants.GetBitcoinBlockchainID(models.BitcoinSignet),
				Namespace:    "bip122", Reference: signetGenesis, ActivatedAt: now,
				CreatedBy: "replica-a", ChangeReason: "first provisioning",
			}).Error
		},
		func() error {
			return raising.Exec(`UPDATE chains SET is_active = true, updated_at = CURRENT_TIMESTAMP
			                      WHERE code = 'bitcoin'`).Error
		},
	} {
		if err := statement(); err != nil {
			t.Fatalf("replica A: %v", err)
		}
	}

	// Replica B composed nothing.
	marked := make(chan error, 1)
	go func() { marked <- markComposedChains(context.Background(), db, nil) }()
	awaitLockWait(t, db, 1)
	if err := raising.Commit().Error; err != nil {
		t.Fatalf("commit replica A: %v", err)
	}
	if err := <-marked; err != nil {
		t.Fatalf("replica B marking: %v", err)
	}

	var active bool
	if err := db.Raw(`SELECT is_active FROM chains WHERE code = 'bitcoin'`).Scan(&active).Error; err != nil {
		t.Fatal(err)
	}
	if !active {
		t.Fatal("replica B lowered Bitcoin after replica A provisioned and raised it; " +
			"every Bitcoin lane on A is now silenced until A restarts")
	}
}

// The first boot of two replicas on an empty database: both start, the seed lands once, and both compose every
// configured chain, Bitcoin included, though both provision it at once.
func TestTwoReplicasBootingOnAnEmptyDatabaseBothStart(t *testing.T) {
	genesis := heldGenesisNode(t, 2)
	admin := composeEnvironment(t, genesis.url)
	newDynamicEVMFixture(t, admin, healthyEVMChainID)
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the configuration: %v", err)
	}
	var staged int64
	if err := admin.Raw(`SELECT count(*) FROM coins`).Scan(&staged).Error; err != nil {
		t.Fatalf("count the staged coins: %v", err)
	}
	// A replica that started first and has not committed its seed yet.
	seeding := admin.Begin()
	t.Cleanup(func() { seeding.Rollback() })
	if err := builtins.Seed(context.Background(), repositories.NewRepositories(seeding)); err != nil {
		t.Fatalf("seed in an open transaction: %v", err)
	}

	type boot struct {
		application *App
		err         error
	}
	booted := make(chan boot, 2)
	for range 2 {
		go func() {
			application, err := New(context.Background(), cfg)
			booted <- boot{application, err}
		}()
	}
	// Watched as the replicas' own role: another role's wait events are hidden.
	runtimeDB, err := db.Connect(context.Background(), cfg.Database.ConnectionString())
	if err != nil {
		t.Fatalf("connect as the runtime role: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := runtimeDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	awaitLockWait(t, runtimeDB, 2)
	if err := seeding.Rollback().Error; err != nil {
		t.Fatalf("roll back the first replica's seed: %v", err)
	}
	// Both seed in turn, then ask the Bitcoin node its genesis, where they are held. A replica provisioning Bitcoin
	// that has not committed yet: both look for its rows before it commits, then provision at once.
	genesis.await(t)
	provisioningBitcoin := admin.Begin()
	t.Cleanup(func() { provisioningBitcoin.Rollback() })
	if err := provisioning.Seed(context.Background(), provisioningBitcoin, []provisioning.Network{{
		BlockchainID: constants.GetBitcoinBlockchainID(models.BitcoinSignet), Namespace: "bip122",
		Reference: signetGenesis, NativeDecimals: 8, RequiredConfirmations: 6,
		ProvisioningReason: "a replica that provisions first",
	}}, "first-replica"); err != nil {
		t.Fatalf("provision Bitcoin in an open transaction: %v", err)
	}
	genesis.release()
	awaitLockWait(t, runtimeDB, 2)
	if err := provisioningBitcoin.Rollback().Error; err != nil {
		t.Fatalf("roll back the first replica's provisioning: %v", err)
	}
	for range 2 {
		result := <-booted
		if result.err != nil {
			t.Fatalf("a replica booting beside another on an empty database: %v", result.err)
		}
		t.Cleanup(func() { _ = result.application.Scheduler.Shutdown() })
		if failures := result.application.ChainFailures; len(failures) != 0 {
			t.Fatalf("a replica booting beside another left out %v until a restart", failures)
		}
		requireComposed(t, result.application, "Bitcoin", evmChainName)
	}
	var coins int64
	if err := admin.Raw(`SELECT count(*) FROM coins`).Scan(&coins).Error; err != nil {
		t.Fatalf("count the seeded coins: %v", err)
	}
	if coins-staged != int64(len(constants.Coins)) {
		t.Fatalf("the seed left %d coins, want %d", coins-staged, len(constants.Coins))
	}
}

// A Bitcoin node that holds its first n genesis reads until released, so n replicas reach provisioning together.
type heldGenesis struct {
	url     string
	n       int64
	held    atomic.Int64
	open    chan struct{}
	release func()
}

func heldGenesisNode(t *testing.T, n int64) *heldGenesis {
	t.Helper()
	answer := bitcoinGenesisHandler(t, signetGenesis)
	node := &heldGenesis{n: n, open: make(chan struct{})}
	node.release = sync.OnceFunc(func() { close(node.open) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if json.Unmarshal(body, &request) == nil && request.Method == "getblockhash" && len(request.Params) == 1 &&
			request.Params[0] == float64(0) && node.held.Add(1) <= n {
			<-node.open
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		answer.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(node.release)
	node.url = server.URL
	return node
}

func (n *heldGenesis) await(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for n.held.Load() < n.n {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d replicas asked the Bitcoin node its genesis, so they never provisioned together",
				n.held.Load(), n.n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// pg_stat_activity is cluster-wide, so the match is scoped to this test's database.
func awaitLockWait(t *testing.T, db *gorm.DB, sessions int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock' AND datname = current_database()
		`).Scan(&waiting).Error; err != nil {
			t.Fatalf("look for the waiting replica: %v", err)
		}
		if waiting >= sessions {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d replica(s) never waited on another, so the interleaving under test never happened", sessions)
}

func composeApp(t *testing.T) *App {
	t.Helper()
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the configuration: %v", err)
	}
	application, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(func() { _ = application.Scheduler.Shutdown() })
	return application
}

func assertActiveChains(t *testing.T, application *App, want map[string]bool) {
	t.Helper()
	var rows []struct {
		Code     string
		IsActive bool
	}
	if err := application.Repositories.DB.
		Raw("SELECT code, is_active FROM chains").Scan(&rows).Error; err != nil {
		t.Fatalf("read chains: %v", err)
	}
	got := make(map[string]bool, len(rows))
	for _, row := range rows {
		got[row.Code] = row.IsActive
	}
	if !maps.Equal(got, want) {
		t.Fatalf("chains.is_active = %v, want %v", got, want)
	}
}
