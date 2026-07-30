package chains

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/wallets/walletmgr"
	btcwallet "fiatless/pkg/blockchains/bitcoin/wallet"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"
)

// TestTheBitcoinTreasuryHasOneOwnerUnderReplicasAndRestarts is G2 item 5.
//
// The treasury is materialized by Init, on every process, with no lock and no
// leader election. Two things therefore have to be true and neither had a
// fixture:
//
//	under replicas   N processes starting at once must leave ONE custody root
//	                 and ONE main wallet row, and every one of them must agree
//	                 on which
//	across restarts  a process that starts again must adopt exactly what the
//	                 last one left, never mint a second identity beside it
//
// The failure this guards is not an error — it is a duplicate. A second
// wallet_meta for the same chain restarts deposit-address indexing at 0, so
// every address already issued to a customer stops being derivable by the
// process that owns the row, silently. Money sent to those addresses is neither
// swept nor spendable, and nothing reports a fault.
//
// WHICH LAYER HOLDS IT. Not the derived uuid.NewSHA1 identity: replacing it with
// uuid.New() leaves every assertion here green. PostgreSQL holds it — one unique
// root per chain — and the Go side only decides whether the loser ADOPTS the
// winner or refuses to start. Both are asserted separately below: the constraint
// by a probe that names it, the adoption by a loser that really lost.
//
// AND RACING GOROUTINES DOES NOT PRODUCE ONE. Eight of them, with the barrier
// moved to sit immediately before the materialization call and the key
// derivation hoisted out, still never collided: the first replica commits in
// well under the goroutine wake-up skew, so every other one's opening read
// already sees the row. Deleting the recovery arm outright left that version
// green across three runs — a concurrency test that never ran the concurrent
// path. The loser here is constructed instead, by holding the winner's row
// uncommitted, and the same deletion now fails naming
// uq_wallet_meta_blockchain.
func TestTheBitcoinTreasuryHasOneOwnerUnderReplicasAndRestarts(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)

	networkID := constants.GetBitcoinBlockchainID(models.BitcoinSignet)

	// Everything the materialization needs, derived once. Init derives the same
	// values internally; hoisting them here is what lets the losing replica below
	// enter EnsureInit with nothing but the database in front of it.
	probe := configureBitcoinChain(t, "p2wpkh")
	if err := probe.ApplyProcessMode(config.ModeTestnet); err != nil {
		t.Fatalf("apply testnet mode: %v", err)
	}
	addressType, err := parseBitcoinAddressType(probe.cfg.AddressType)
	if err != nil {
		t.Fatal(err)
	}
	_, keyGen := bitcoinKeyScheme(addressType, probe.cfg.Mnemonic, probe.cfg.Passphrase)
	treasuryKey, err := keyGen.CreatePrivateKey(utils.BitcoinCoinType, 0, 0, 0)
	if err != nil {
		t.Fatalf("derive the treasury key: %v", err)
	}
	treasury := btcwallet.NewBitcoinWallet(
		treasuryKey, nil, probe.network(), addressType).GetAddress().String()
	derivationPath := keyGen.GetDerivationPath(utils.BitcoinCoinType, 0, 0, 0)

	// A LOSING replica, deterministically.
	//
	// Racing N goroutines does not produce one: the first to run commits in well
	// under the goroutine wake-up skew, so every other replica's opening read
	// already sees the row and no INSERT ever collides. Deleting the recovery arm
	// entirely left that version green across three runs.
	//
	// This holds the winner's row uncommitted instead. Under READ COMMITTED the
	// loser's read misses it, its INSERT blocks on the unique index, and the
	// commit turns that block into the duplicate the recovery arm exists for —
	// which is exactly the interleaving two processes starting together hit.
	winner := db.Begin()
	if winner.Error != nil {
		t.Fatalf("open the winning replica's transaction: %v", winner.Error)
	}
	winnerID := uuid.New()
	if err := winner.Exec(`
		INSERT INTO wallet_meta (id, main_wallet, blockchain_id)
		VALUES (?, ?, ?)`, winnerID, treasury, networkID).Error; err != nil {
		winner.Rollback()
		t.Fatalf("the winning replica could not insert its root: %v", err)
	}

	type loserResult struct {
		root uuid.UUID
		err  error
	}
	results := make(chan loserResult, 1)
	go func() {
		metaID, err := walletmgr.EnsureInit(
			context.Background(), repositories.NewRepositories(db),
			networkID, treasury, derivationPath)
		results <- loserResult{root: metaID, err: err}
	}()

	awaitBlockedInsert(t, db)
	if err := winner.Commit().Error; err != nil {
		t.Fatalf("commit the winning replica: %v", err)
	}

	loser := <-results
	if loser.err != nil {
		t.Fatalf("the losing replica refused to start: %v; it must adopt the "+
			"winner's root rather than fail, or a rolling deploy stops half the "+
			"fleet on a race that is entirely normal", loser.err)
	}
	if loser.root != winnerID {
		t.Fatalf("the losing replica adopted root %s, the winner committed %s",
			loser.root, winnerID)
	}

	metaID := assertOneBitcoinCustodyRoot(t, db, networkID, treasury)
	if metaID != winnerID {
		t.Fatalf("the stored root is %s, the winner committed %s", metaID, winnerID)
	}
	assertSecondCustodyRootIsRefused(t, db, networkID)

	// A restart: a brand-new chain, new manager, new repository handle, same
	// database. It must adopt what is there rather than mint beside it.
	restarted := configureBitcoinChain(t, "p2wpkh")
	enabled, err := restarted.Init(Deps{
		Context: context.Background(), Mode: config.ModeTestnet,
		DB: db, Repos: repositories.NewRepositories(db),
	})
	if err != nil || !enabled {
		t.Fatalf("restart the Bitcoin chain: enabled=%v err=%v", enabled, err)
	}
	if restartedMeta := assertOneBitcoinCustodyRoot(
		t, db, networkID, treasury); restartedMeta != metaID {
		t.Fatalf("a restart adopted custody root %s, the replicas left %s",
			restartedMeta, metaID)
	}

	// And the deposit address the restarted process allocates continues the same
	// index space. A second root would restart it at 0 and re-issue an address
	// that already belongs to somebody.
	wallet, err := restarted.manager.CreateWalletWithID(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("allocate a deposit wallet after the restart: %v", err)
	}
	var index int
	if err := db.Raw(`SELECT "index" FROM wallets WHERE address = ?`,
		wallet.GetAddress().String()).Row().Scan(&index); err != nil {
		t.Fatalf("read the allocated wallet index: %v", err)
	}
	if index == 0 {
		t.Fatal("the restarted process allocated index 0, which is the treasury's " +
			"own index; address issuance restarted rather than continued")
	}
}

// awaitBlockedInsert waits until the losing replica is actually parked on the
// unique index. Without it the commit could land before the loser's INSERT is
// even issued, and the loser would take the already-exists path instead — the
// same vacuous test with a longer setup.
func awaitBlockedInsert(t *testing.T, db *gorm.DB) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock'
			   AND query ILIKE '%wallet_meta%'
		`).Row().Scan(&waiting); err != nil {
			t.Fatalf("look for the blocked replica: %v", err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no replica ever blocked on the custody root; the winner's row was " +
		"not held uncommitted and this proves nothing about the losing path")
}

// assertSecondCustodyRootIsRefused probes the layer that actually holds the
// invariant. It names the constraint rather than accepting any error: an INSERT
// refused for a mistyped column would pass a test that only checked "the
// database said no", and would go on passing after the constraint was dropped.
func assertSecondCustodyRootIsRefused(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	err := db.Exec(`
		INSERT INTO wallet_meta (id, main_wallet, blockchain_id)
		VALUES (?, ?, ?)`, uuid.New(), "tb1qsecondrootthatmustneverexist", networkID).Error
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

// assertOneBitcoinCustodyRoot is the durable half: whatever the processes
// believe, the database must hold exactly one root and one main wallet.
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
		         WHERE meta.blockchain_id = ? AND wallet."index" = 0) AS main_wallets,
		       coalesce((SELECT main_wallet FROM wallet_meta
		                  WHERE blockchain_id = ? LIMIT 1), 'none') AS stored_root,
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

// configureBitcoinChain builds a chain from the same environment the containment
// fixture uses but stops BEFORE Init, so a caller can run Init itself — which is
// the whole point when Init is the thing racing.
func configureBitcoinChain(t *testing.T, addressType string) *bitcoinChain {
	t.Helper()
	chain := &bitcoinChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(),
		Lookuper: envconfig.MapLookuper(map[string]string{
			"BITCOIN_WALLET_MNEMONIC":     bitcoinContainmentMnemonic,
			"BITCOIN_NODE_URL":            "http://127.0.0.1:1",
			"BITCOIN_CANONICAL_ENABLED":   "true",
			"BITCOIN_WALLET_ADDRESS_TYPE": addressType,
		}),
	}); err != nil {
		t.Fatalf("process Bitcoin configuration: %v", err)
	}
	return chain
}
