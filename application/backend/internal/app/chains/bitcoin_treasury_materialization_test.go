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
	probe := configureBitcoinChain(t, bitcoinUnreachableNode,
		map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": "p2wpkh"})
	treasury, derivationPath := deriveBitcoinTreasury(t, probe, config.ModeTestnet)

	var loserRoot uuid.UUID
	winnerID, loserErr := raceTheBitcoinCustodyRoot(t, db, networkID, treasury, func() error {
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

	// A restart: a brand-new chain, new manager, new repository handle, same
	// database. It must adopt what is there rather than mint beside it.
	restarted := newBitcoinContainmentChain(t, db, config.ModeTestnet, bitcoinUnreachableNode,
		map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": "p2wpkh"})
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

// TestABitcoinReplicaOfAnotherFormRefusesToAdoptTheRootItLost is the one cell
// where the address form and the concurrency dimension have to cross to say
// anything at all, and the reason the four same-form races above are not the
// whole story.
//
// # Why the sequential refusal does not cover it
//
// TestChangingTheBitcoinAddressTypeIsRefusedOnceWalletsExist proves a changed
// BITCOIN_WALLET_ADDRESS_TYPE is refused against a COMMITTED root, and it is
// refused by EnsureInit's pre-check: the lookup by blockchain id finds a root
// whose address differs from the one this configuration derives, and says so.
//
// That pre-check is BLIND during a race. Under READ COMMITTED a replica cannot
// see the winner's uncommitted row, so it sails past the pre-check and inserts.
// The only thing standing between this deployment and adopting a custody root
// derived under a different BIP purpose is that the recovery lookup after the
// duplicate is keyed by ADDRESS as well as by chain. Key it by chain alone —
// which reads like an obvious simplification, since there is only ever one root
// per chain — and every same-form test above stays green while a p2tr process
// adopts a p2pkh treasury, allocates BIP-86 addresses under it, and hands
// customers addresses whose coins the recorded custody identity cannot sign for.
//
// The forms are chosen for distance: legacy m/n… against taproot tb1p…, so an
// adoption cannot be mistaken for a match on a shared prefix.
func TestABitcoinReplicaOfAnotherFormRefusesToAdoptTheRootItLost(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	networkID := constants.GetBitcoinBlockchainID(models.BitcoinSignet)

	winnerChain := configureBitcoinChain(t, bitcoinUnreachableNode,
		map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": "p2pkh"})
	winnerTreasury, _ := deriveBitcoinTreasury(t, winnerChain, config.ModeTestnet)

	loserChain := configureBitcoinChain(t, bitcoinUnreachableNode,
		map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": "p2tr"})
	loserTreasury, _ := deriveBitcoinTreasury(t, loserChain, config.ModeTestnet)

	// The fixture's own premise, asserted rather than assumed: if the two forms
	// ever derived the same address this would quietly become a same-form race
	// and pass for a reason that has nothing to do with what it claims.
	if winnerTreasury == loserTreasury {
		t.Fatalf("both forms derive treasury %s; this is not a cross-form race",
			winnerTreasury)
	}

	winnerID, err := raceTheBitcoinCustodyRoot(t, db, networkID, winnerTreasury, func() error {
		return initBitcoinChain(loserChain, db, config.ModeTestnet)
	})
	if err == nil {
		t.Fatalf("a p2tr replica started against a p2pkh custody root %s: every "+
			"address it allocates derives from BIP-86 keys while the chain's "+
			"recorded custody identity is the BIP-44 treasury, so those coins are "+
			"unspendable by anything the deployment can produce", winnerTreasury)
	}
	// Refused by the uniqueness rule, named — not by an unreachable node, a bad
	// DSN, or any other error that would also be non-nil here.
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" ||
		!strings.Contains(pgErr.ConstraintName, "wallet_meta") {
		t.Fatalf("the losing p2tr replica failed with %v, want the wallet_meta "+
			"uniqueness refusal", err)
	}

	// And the winner's root is intact and alone: the loser must not have left a
	// second one, nor overwritten the first.
	var (
		roots  int64
		stored string
	)
	if err := db.Raw(`
		SELECT count(*), coalesce(min(main_wallet), 'none')
		  FROM wallet_meta WHERE blockchain_id = ?`, networkID).
		Row().Scan(&roots, &stored); err != nil {
		t.Fatalf("read the custody root: %v", err)
	}
	if roots != 1 || stored != winnerTreasury {
		t.Fatalf("after the refused p2tr replica the chain holds %d root(s) at %s, "+
			"want exactly the p2pkh winner %s", roots, stored, winnerTreasury)
	}

	// The winning form's own process then starts normally against it, which is
	// what makes the refusal a refusal of the WRONG replica rather than of
	// startup in general.
	if err := initBitcoinChain(winnerChain, db, config.ModeTestnet); err != nil {
		t.Fatalf("the p2pkh process that won the race could not start: %v", err)
	}
	if adopted := assertOneBitcoinCustodyRoot(
		t, db, networkID, winnerTreasury); adopted != winnerID {
		t.Fatalf("the winning p2pkh process adopted root %s, it committed %s",
			adopted, winnerID)
	}
}

// awaitBlockedInsert waits until the losing replica is actually parked on the
// unique index. Without it the commit could land before the loser's INSERT is
// even issued, and the loser would take the already-exists path instead — the
// same vacuous test with a longer setup.
//
// fragment narrows the match to the contended statement — "wallet_meta" for
// the custody-root race, `"wallets"` (quoted, so it cannot also match
// "deposit_wallets") for the reserved-wallet race — so a session blocked on
// an unrelated table does not satisfy this one.
//
// It logs the wait event it found, so a passing run carries evidence that
// contention HAPPENED rather than only that two goroutines finished. The
// database is scoped to this test's own clone: pg_stat_activity is cluster-wide,
// and another test's blocked session would otherwise satisfy this one.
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

// bitcoinUnreachableNode is a node URL that resolves and never answers. Init
// composes an RPC client without calling it, so custody materialization is
// exercised without pretending a node is there.
const bitcoinUnreachableNode = "http://127.0.0.1:1"

// deriveBitcoinTreasury returns the custody root and derivation path a
// configured-but-not-yet-initialized chain WOULD materialize.
//
// It is the only way to seed a winning replica's row before the process under
// test starts, because Init is what materializes that row and Init is the thing
// being raced. It goes through the deployment's own parseBitcoinAddressType and
// bitcoinKeyScheme, so a form whose generator or path was mis-wired produces a
// winner the process cannot adopt — which is the failure worth catching, not one
// to paper over with a hand-written address.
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
	treasuryKey, err := keyGen.CreatePrivateKey(utils.BitcoinCoinType, 0, 0, 0)
	if err != nil {
		t.Fatalf("derive the treasury key: %v", err)
	}
	return btcwallet.NewBitcoinWallet(
			treasuryKey, nil, chain.network(), addressType).GetAddress().String(),
		keyGen.GetDerivationPath(utils.BitcoinCoinType, 0, 0, 0)
}

// raceTheBitcoinCustodyRoot runs start as a replica that provably LOSES the race
// to materialize treasury as chain networkID's custody root, and returns the
// winner's root id together with whatever start returned.
//
// A LOSING REPLICA, DETERMINISTICALLY. Racing N goroutines does not produce one:
// the first to run commits in well under the goroutine wake-up skew, so every
// other replica's opening read already sees the row and no INSERT ever collides.
// Deleting the recovery arm entirely left that version green across three runs.
//
// This holds the winner's row uncommitted instead. Under READ COMMITTED the
// loser's read misses it, its INSERT blocks on the unique index, and the commit
// turns that block into the duplicate the recovery arm exists for — which is
// exactly the interleaving two processes starting together hit. awaitBlockedInsert
// is what makes it a race rather than a sequence: it fails the test unless the
// replica is really parked on the index.
//
// The caller decides what losing should mean. A replica that derives the SAME
// treasury must adopt the winner; one that derives a different treasury must
// refuse, and both outcomes arrive here as start's error.
func raceTheBitcoinCustodyRoot(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, treasury string, start func() error,
) (uuid.UUID, error) {
	t.Helper()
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

	started := make(chan error, 1)
	go func() { started <- start() }()

	awaitBlockedInsert(t, db, "wallet_meta")
	if err := winner.Commit().Error; err != nil {
		t.Fatalf("commit the winning replica: %v", err)
	}
	return winnerID, <-started
}
