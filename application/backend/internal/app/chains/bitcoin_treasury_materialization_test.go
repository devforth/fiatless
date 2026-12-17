package chains

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	btcwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/wallet"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
	"github.com/devforth/fiatless/application/backend/internal/wallets/walletmgr"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Postgres holds one root per chain; the Go side only decides whether the loser adopts or refuses.
func TestTheBitcoinTreasuryHasOneOwnerUnderReplicasAndRestarts(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)

	networkID := chainids.GetBitcoinBlockchainID(models.BitcoinSignet)

	probe := configureBitcoinChain(t, bitcoinUnreachableNode,
		map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": "p2wpkh"})
	treasury, derivationPath := deriveBitcoinTreasury(t, probe, config.ModeTestnet)

	var loserRoot uuid.UUID
	winnerID, loserErr := raceTheBitcoinCustodyRoot(t, db, networkID, treasury, derivationPath, func() error {
		metaID, err := walletmgr.EnsureInit(
			context.Background(), repositories.NewRepositories(db),
			networkID, treasury, derivationPath)
		loserRoot = metaID
		return err
	})
	if loserErr != nil {
		t.Fatalf("the losing replica refused to start: %v; it must adopt the "+
			"winner's root rather than fail, or a rolling deploy stops half the "+
			"fleet on a race that is entirely normal", loserErr)
	}
	if loserRoot != winnerID {
		t.Fatalf("the losing replica adopted root %s, the winner committed %s",
			loserRoot, winnerID)
	}

	metaID := assertOneBitcoinCustodyRoot(t, db, networkID, treasury)
	if metaID != winnerID {
		t.Fatalf("the stored root is %s, the winner committed %s", metaID, winnerID)
	}
	assertSecondCustodyRootIsRefused(t, db, networkID)

	restarted := newBitcoinContainmentChain(t, db, config.ModeTestnet, bitcoinUnreachableNode,
		map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": "p2wpkh"})
	if restartedMeta := assertOneBitcoinCustodyRoot(
		t, db, networkID, treasury); restartedMeta != metaID {
		t.Fatalf("a restart adopted custody root %s, the replicas left %s",
			restartedMeta, metaID)
	}

	// Composition binds the treasury before anything issues an address.
	testutil.BindTreasury(t, db, networkID, treasury)
	wallet, err := createWallet(context.Background(), db, restarted.manager.CreateWallet, uuid.New())
	if err != nil {
		t.Fatalf("allocate a deposit wallet after the restart: %v", err)
	}
	var index int
	if err := db.Raw(`SELECT derivation_index FROM wallets WHERE address = ?`,
		wallet.GetAddress().String()).Row().Scan(&index); err != nil {
		t.Fatalf("read the allocated wallet index: %v", err)
	}
	if index == 0 {
		t.Fatal("the restarted process allocated index 0, which is the treasury's " +
			"own index; address issuance restarted rather than continued")
	}
}

// Under READ COMMITTED the loser's own statement misses the winner's root; only the read after it refuses.
func TestABitcoinReplicaOfAnotherFormRefusesToAdoptTheRootItLost(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	networkID := chainids.GetBitcoinBlockchainID(models.BitcoinSignet)

	winnerChain := configureBitcoinChain(t, bitcoinUnreachableNode,
		map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": "p2wpkh"})
	winnerTreasury, winnerPath := deriveBitcoinTreasury(t, winnerChain, config.ModeTestnet)

	loserChain := configureBitcoinChain(t, bitcoinUnreachableNode,
		map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": "p2tr"})
	loserTreasury, _ := deriveBitcoinTreasury(t, loserChain, config.ModeTestnet)

	if winnerTreasury == loserTreasury {
		t.Fatalf("both forms derive treasury %s; this is not a cross-form race",
			winnerTreasury)
	}

	winnerID, err := raceTheBitcoinCustodyRoot(t, db, networkID, winnerTreasury, winnerPath, func() error {
		return initBitcoinChain(loserChain, db, config.ModeTestnet)
	})
	if err == nil {
		t.Fatalf("a p2tr replica started against a p2wpkh custody root %s: every "+
			"address it allocates derives from BIP-86 keys while the chain's "+
			"recorded custody identity is the BIP-84 treasury, so those coins are "+
			"unspendable by anything the deployment can produce", winnerTreasury)
	}
	if !errors.Is(err, walletmgr.ErrCustodyRootChanged) {
		t.Fatalf("the losing p2tr replica failed with %v, want the changed custody root's refusal", err)
	}
	assertOneBitcoinCustodyRoot(t, db, networkID, winnerTreasury)

	if err := initBitcoinChain(winnerChain, db, config.ModeTestnet); err != nil {
		t.Fatalf("the p2wpkh process that won the race could not start: %v", err)
	}
	if adopted := assertOneBitcoinCustodyRoot(
		t, db, networkID, winnerTreasury); adopted != winnerID {
		t.Fatalf("the winning p2wpkh process adopted root %s, it committed %s",
			adopted, winnerID)
	}
}

// Waits until the loser is parked on the unique index, or the commit could beat its INSERT.
// pg_stat_activity is cluster-wide, so the match is scoped to this test's database.
func awaitBlockedInsert(t *testing.T, db *gorm.DB, fragment string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var (
			waiting   int64
			waitEvent string
		)
		if err := db.Raw(`
			SELECT count(*), coalesce(min(wait_event), '')
			  FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock'
			   AND datname = current_database()
			   AND query ILIKE '%' || ? || '%'
		`, fragment).Row().Scan(&waiting, &waitEvent); err != nil {
			t.Fatalf("look for the blocked replica: %v", err)
		}
		if waiting > 0 {
			t.Logf("contention observed: %d replica(s) parked on a %s "+
				"lock, wait_event=%s", waiting, fragment, waitEvent)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no replica ever blocked on %s; the winner's row was "+
		"not held uncommitted and this proves nothing about the losing path", fragment)
}

// Names the constraint: a mistyped column is also refused and would hide a dropped constraint.
func assertSecondCustodyRootIsRefused(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	err := db.Exec(`
		INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?)`, uuid.New(), networkID).Error
	if err == nil {
		t.Fatal("a second custody root was accepted for this chain; deposit " +
			"indexing now has two starting points and every issued address is " +
			"derivable by only one of them")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("the second root was refused for the wrong reason: %v", err)
	}
	if !strings.Contains(pgErr.ConstraintName, "wallet_meta") {
		t.Fatalf("the refusal came from %q, which is not a wallet_meta uniqueness "+
			"rule", pgErr.ConstraintName)
	}
}

func assertOneBitcoinCustodyRoot(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, treasury string,
) uuid.UUID {
	t.Helper()
	var row struct {
		Roots       int64     `gorm:"column:roots"`
		MainWallets int64     `gorm:"column:main_wallets"`
		StoredRoot  string    `gorm:"column:stored_root"`
		MetaID      uuid.UUID `gorm:"column:meta_id"`
	}
	if err := db.Raw(`
		SELECT (SELECT count(*) FROM wallet_meta WHERE blockchain_id = ?) AS roots,
		       (SELECT count(*) FROM wallets wallet
		          JOIN wallet_meta meta ON meta.id = wallet.meta_id
		         WHERE meta.blockchain_id = ? AND wallet.derivation_index = 0) AS main_wallets,
		       coalesce((SELECT main.address FROM wallets main JOIN wallet_meta meta ON meta.id = main.meta_id
		                  WHERE meta.blockchain_id = ? AND main.derivation_index = 0), 'none') AS stored_root,
		       coalesce((SELECT id FROM wallet_meta
		                  WHERE blockchain_id = ? LIMIT 1),
		                '00000000-0000-0000-0000-000000000000'::uuid) AS meta_id
	`, networkID, networkID, networkID, networkID).Scan(&row).Error; err != nil {
		t.Fatalf("read the custody root: %v", err)
	}
	if row.Roots != 1 {
		t.Fatalf("wallet_meta rows for this chain = %d, want exactly 1; a second "+
			"root restarts deposit indexing at 0 and orphans every issued address",
			row.Roots)
	}
	if row.MainWallets != 1 {
		t.Fatalf("index-0 wallet rows under the root = %d, want exactly 1",
			row.MainWallets)
	}
	if row.StoredRoot != treasury {
		t.Fatalf("the stored custody root is %s, the processes derived %s",
			row.StoredRoot, treasury)
	}
	return row.MetaID
}

// Never answers; Init builds an RPC client without calling it.
const bitcoinUnreachableNode = "http://127.0.0.1:1"

func deriveBitcoinTreasury(
	t *testing.T, chain *bitcoinChain, mode config.Mode,
) (treasury string, derivationPath string) {
	t.Helper()
	if err := chain.ApplyProcessMode(mode); err != nil {
		t.Fatalf("apply process mode: %v", err)
	}
	addressType, err := parseBitcoinAddressType(chain.cfg.AddressType)
	if err != nil {
		t.Fatal(err)
	}
	_, keyGen := bitcoinKeyScheme(addressType, chain.cfg.Mnemonic, chain.cfg.Passphrase)
	treasuryKey, err := keyGen.CreatePrivateKey(wallet.BitcoinCoinType, 0, 0, 0)
	if err != nil {
		t.Fatalf("derive the treasury key: %v", err)
	}
	return btcwallet.NewBitcoinWallet(
			treasuryKey, chain.network(), addressType).GetAddress().String(),
		keyGen.GetDerivationPath(wallet.BitcoinCoinType, 0, 0, 0)
}

// Holds the winner's row uncommitted so the loser really blocks: racing goroutines never collide.
func raceTheBitcoinCustodyRoot(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, treasury, derivationPath string, start func() error,
) (uuid.UUID, error) {
	t.Helper()
	winner := db.Begin()
	if winner.Error != nil {
		t.Fatalf("open the winning replica's transaction: %v", winner.Error)
	}
	winnerID, err := walletmgr.EnsureInit(
		context.Background(), repositories.NewRepositories(winner), networkID, treasury, derivationPath)
	if err != nil {
		winner.Rollback()
		t.Fatalf("the winning replica could not write its root: %v", err)
	}

	started := make(chan error, 1)
	go func() { started <- start() }()

	awaitBlockedInsert(t, db, "wallet_meta")
	if err := winner.Commit().Error; err != nil {
		t.Fatalf("commit the winning replica: %v", err)
	}
	return winnerID, <-started
}
