package schemarules

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/migrate"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A database on the v1 baseline whose EVM networks on one seed counted apart, upgraded: each starts from the highest
// counter of its seed and path, so no index one of them handed out is handed out again on another.
func TestAnUpgradeStartsEachSeedsNetworksFromItsHighestCounter(t *testing.T) {
	t.Parallel()
	dsn := testutil.NewEmptyPostgresDatabase(t)
	baseline := t.TempDir()
	if err := os.CopyFS(baseline, os.DirFS(testutil.MigrationsDir(t))); err != nil {
		t.Fatal(err)
	}
	// The baseline alone: every versioned migration after 208 goes.
	steps, err := filepath.Glob(filepath.Join(baseline, "[0-9]*_*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	removed := 0
	for _, file := range steps {
		prefix, _, _ := strings.Cut(filepath.Base(file), "_")
		if version, err := strconv.Atoi(prefix); err == nil && version > 208 {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			removed++
		}
	}
	if removed < 2 {
		t.Fatalf("removed %d migration files after the baseline, want at least 209's two", removed)
	}
	// This tree's definitions may name a table the baseline lacks; a baseline database had its own.
	if err := os.RemoveAll(filepath.Join(baseline, "definitions")); err != nil {
		t.Fatal(err)
	}
	run := func(dir string) {
		t.Helper()
		var out bytes.Buffer
		if err := migrate.Main(context.Background(), nil, &out,
			[]string{"-database", testutil.PostgresVerifiedDSN(t, dsn), "-path", dir}); err != nil {
			t.Fatalf("fiatless migrate: %v\n%s", err, out.String())
		}
	}
	run(baseline)
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pool, err := db.DB(); err == nil {
			_ = pool.Close()
		}
	})

	const evmPath, shared = "m/44'/60'/0'/0/0", "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA"
	network := func(name, treasury, path string, lastIndex int) uuid.UUID {
		id, coin, chain := uuid.New(), uuid.New(), uuid.New()
		testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, ?, 'NAT')`, coin,
			"upgrade-"+id.String()[:8], name)
		testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
			VALUES (?, ?, ?, 'NAT', ?, true)`, chain, "upgrade-"+id.String()[:8], name, coin)
		testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
			VALUES (?, ?, ?, 'NAT', 'testnet')`, id, chain, name)
		testutil.MustExec(t, db, `
			INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
			       main_derivation_path, activated_at, created_by, change_reason, created_at)
			VALUES (?, 'local', 'bip44', 60, ?, ?, now(), 'upgrade-test', 'test', now())`, id, treasury, path)
		testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, blockchain_id, last_index) VALUES (?, ?, ?)`,
			uuid.New(), id, lastIndex)
		return id
	}
	sepolia := network("Ethereum SEPOLIA", shared, evmPath, 5)
	bsc := network("BNB Smart Chain TESTNET", shared, evmPath, 3)
	base := network("Base SEPOLIA", "0x2D23690a2960674D90E421DC123ed6FF022d5102", evmPath, 7)
	tron := network("TRON NILE", "TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o", "m/44'/195'/0'/0/0", 15)

	run(testutil.MigrationsDir(t))
	counters := func() []int64 {
		var indexes []int64
		for _, id := range []uuid.UUID{sepolia, bsc, base, tron} {
			var index int64
			if err := db.Raw(`SELECT last_index FROM wallet_meta WHERE blockchain_id = ?`, id).Scan(&index).Error; err != nil {
				t.Fatal(err)
			}
			indexes = append(indexes, index)
		}
		return indexes
	}
	if got := counters(); got[0] != 5 || got[1] != 5 || got[2] != 7 || got[3] != 15 {
		t.Fatalf("after the upgrade the counters are %v, want [5 5 7 15]: the seed's networks at its highest", got)
	}
	for _, issue := range []struct {
		network uuid.UUID
		want    uint32
	}{{bsc, 6}, {sepolia, 7}, {base, 8}, {tron, 16}} {
		var index uint32
		if err := db.Transaction(func(tx *gorm.DB) error {
			var err error
			treasury := shared
			switch issue.network {
			case base:
				treasury = "0x2D23690a2960674D90E421DC123ed6FF022d5102"
			case tron:
				treasury = "TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o"
			}
			index, err = repositories.NewSQLWalletMetaRepository(tx).IncrementLastIndex(context.Background(),
				issue.network, treasury)
			return err
		}); err != nil || index != issue.want {
			t.Fatalf("the next index on %s is %d (%v), want %d", issue.network, index, err, issue.want)
		}
	}
}
