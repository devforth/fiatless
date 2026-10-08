package app

import (
	"context"
	"maps"
	"os"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/db"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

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
	if err := constants.InitDatabaseData(context.Background(), repositories.NewRepositories(db)); err != nil {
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
				CreatedBy: "replica-a", ChangeReason: "first provisioning", CreatedAt: now,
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

// The first boot of two replicas on an empty database: both start, and the seed lands once.
func TestTwoReplicasBootingOnAnEmptyDatabaseBothStart(t *testing.T) {
	admin := composeEnvironment(t, "http://127.0.0.1:1")
	t.Setenv("BITCOIN_WALLET_MNEMONIC", "")
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the configuration: %v", err)
	}
	// A replica that started first and has not committed its seed yet.
	seeding := admin.Begin()
	t.Cleanup(func() { seeding.Rollback() })
	if err := constants.InitDatabaseData(context.Background(), repositories.NewRepositories(seeding)); err != nil {
		t.Fatalf("seed in an open transaction: %v", err)
	}

	booted := make(chan error, 2)
	for range 2 {
		go func() {
			application, err := New(context.Background(), cfg)
			if err == nil {
				_ = application.Scheduler.Shutdown()
			}
			booted <- err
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
	for range 2 {
		if err := <-booted; err != nil {
			t.Fatalf("a replica booting beside another on an empty database: %v", err)
		}
	}
	var coins int64
	if err := admin.Raw(`SELECT count(*) FROM coins`).Scan(&coins).Error; err != nil {
		t.Fatalf("count the seeded coins: %v", err)
	}
	if coins != int64(len(constants.Coins)) {
		t.Fatalf("the seed left %d coins, want %d", coins, len(constants.Coins))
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
