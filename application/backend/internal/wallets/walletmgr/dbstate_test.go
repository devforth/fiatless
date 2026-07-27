package walletmgr

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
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

// seedChain creates the blockchain row wallet_meta references. Nothing else is
// needed: EnsureInit owns wallet_meta and wallets by itself.
func seedChain(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Tronix', 'TRX', true)`, coinID, "trx-"+suffix)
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

// TestEnsureInitRefusesARotatedCustodyRoot pins the custody fence. The lookup
// EnsureInit performs is keyed by (chain, address), so a different seed's main
// wallet simply misses it — and before this fence, a second wallet_meta row was
// inserted and address indexing silently restarted at 0 against a seed that
// cannot derive any address already issued to a customer.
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

	// The positive direction first: re-running with the SAME seed is the
	// ordinary restart path and must stay idempotent, or this fence would be a
	// gate that can never open.
	again, err := EnsureInit(ctx, repos, blockchainID, original, "m/44'/195'/0'/0/0")
	if err != nil {
		t.Fatalf("restarting with the same custody root must be idempotent: %v", err)
	}
	if again != metaID {
		t.Fatalf("restart produced a different custody root id: %s then %s", metaID, again)
	}

	// The rotation must be refused, and the message must name both addresses —
	// an operator reading it has to know which seed the running deployment
	// already used.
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

// TestDatabaseRefusesASecondCustodyRoot proves the referee is the database, not
// only the Go guard above: a writer that bypasses EnsureInit entirely still
// cannot create the ambiguity.
func TestDatabaseRefusesASecondCustodyRoot(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedChain(t, db)

	mustExec(t, db, `
		INSERT INTO wallet_meta (id, main_wallet, blockchain_id)
		VALUES (?, 'TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7', ?)`, uuid.New(), blockchainID)

	err := db.Exec(`
		INSERT INTO wallet_meta (id, main_wallet, blockchain_id)
		VALUES (?, 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb', ?)`, uuid.New(), blockchainID).Error
	if err == nil {
		t.Fatal("the database accepted a second custody root for one chain")
	}
	// Assert WHICH refusal: "it failed" also passes on a typo in the table name.
	if !strings.Contains(err.Error(), "uq_wallet_meta_blockchain") {
		t.Fatalf("expected the custody-root unique index to refuse this, got: %v", err)
	}
}
