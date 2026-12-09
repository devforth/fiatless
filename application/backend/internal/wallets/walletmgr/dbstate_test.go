package walletmgr

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

func seedChain(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Tronix', 'TRX')`, coinID, "trx-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'custody root test', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))
	return blockchainID
}

func mustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("seed failed: %v", err)
	}
}

func TestEnsureInitRefusesARotatedCustodyRoot(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	repos := repositories.NewRepositories(db)
	blockchainID := seedChain(t, db)
	ctx := context.Background()

	const original = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	const rotated = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"

	metaID, err := EnsureInit(ctx, repos, blockchainID, original, "m/44'/195'/0'/0/0")
	if err != nil {
		t.Fatalf("first initialization must succeed: %v", err)
	}

	again, err := EnsureInit(ctx, repos, blockchainID, original, "m/44'/195'/0'/0/0")
	if err != nil {
		t.Fatalf("restarting with the same custody root must be idempotent: %v", err)
	}
	if again != metaID {
		t.Fatalf("restart produced a different custody root id: %s then %s", metaID, again)
	}

	// The message must name both addresses so an operator knows which seed is live.
	_, err = EnsureInit(ctx, repos, blockchainID, rotated, "m/44'/195'/0'/0/0")
	if err == nil {
		t.Fatal("a rotated custody root was accepted: address indexing would restart at 0")
	}
	for _, want := range []string{original, rotated, "refuses to start"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal must mention %q, got: %v", want, err)
		}
	}

	var roots int64
	if err := db.Raw(
		`SELECT count(*) FROM wallet_meta WHERE blockchain_id = ?`, blockchainID,
	).Scan(&roots).Error; err != nil {
		t.Fatal(err)
	}
	if roots != 1 {
		t.Fatalf("chain carries %d custody roots, want exactly 1", roots)
	}
}

// The root and its main wallet land together, so no root is left for another seed to take; one an earlier release left
// without its main wallet gets it at the next start.
func TestACustodyRootLandsWithItsMainWallet(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	repos := repositories.NewRepositories(db)
	blockchainID := seedChain(t, db)
	ctx := context.Background()
	const treasury = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	// The main wallet is refused after its root is written, in the same statement.
	mustExec(t, db, `ALTER TABLE wallets ADD CONSTRAINT refuses_this_path CHECK (derivation_path <> 'refused')`)
	if _, err := EnsureInit(ctx, repos, blockchainID, treasury, "refused"); err == nil ||
		!strings.Contains(err.Error(), "refuses_this_path") {
		t.Fatalf("a main wallet the table refuses was written: %v", err)
	}
	var roots int64
	if err := db.Model(&models.WalletMeta{}).Count(&roots).Error; err != nil || roots != 0 {
		t.Fatalf("the failed start left %d custody roots (%v), want none", roots, err)
	}

	left := uuid.New()
	mustExec(t, db, `INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?)`, left, blockchainID)
	metaID, err := EnsureInit(ctx, repos, blockchainID, treasury, "m/44'/195'/0'/0/0")
	if err != nil || metaID != left {
		t.Fatalf("the next start took root %s (%v), want the one left, %s", metaID, err, left)
	}
	var main models.Wallet
	if err := db.Take(&main, "meta_id = ?", left).Error; err != nil || main.Address != treasury || main.DerivationIndex != 0 {
		t.Fatalf("its main wallet is %+v (%v)", main, err)
	}
}

func TestDatabaseRefusesASecondCustodyRoot(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedChain(t, db)

	testutil.SeedCustodyRoot(t, db, uuid.New(), blockchainID, "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7")

	err := db.Exec(`INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?)`, uuid.New(), blockchainID).Error
	if err == nil {
		t.Fatal("the database accepted a second custody root for one chain")
	}
	// Assert WHICH refusal: "it failed" also passes on a typo in the table name.
	if !strings.Contains(err.Error(), "uq_wallet_meta_blockchain") {
		t.Fatalf("expected the custody-root unique index to refuse this, got: %v", err)
	}
}
