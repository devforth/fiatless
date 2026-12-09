package repositories_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	sharedEVMTreasury = "0x7Ab5400e3aE186826b20C2d43c54ec2f643b245a"
	ownEVMTreasury    = "0x51E0c3a1cF2bB0e6d5aB2C4dF6a1e7b8C9d0E1f2"
	evmMainPath       = "m/44'/60'/0'/0/0"
)

// A network bound to treasury at path, with its custody root at last_index.
func seedIndexNetwork(t *testing.T, db *gorm.DB, treasury, path string, lastIndex int) uuid.UUID {
	t.Helper()
	network, coin, chain := uuid.New(), uuid.New(), uuid.New()
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Index', 'IDX')`,
		coin, "idx-"+network.String()[:8])
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Index', 'IDX', ?, true)`, chain, "idx-"+network.String()[:8], coin)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Index', 'IDX', 'testnet')`, network, chain)
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
		       main_derivation_path, activated_at, created_by, change_reason, created_at)
		VALUES (?, 'local', 'bip44', 60, ?, ?, now(), 'index-test', 'the treasury a first start binds', now())`,
		network, treasury, path)
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, blockchain_id, last_index) VALUES (?, ?, ?)`,
		uuid.New(), network, lastIndex)
	return network
}

func issueIndex(t *testing.T, db *gorm.DB, network uuid.UUID, treasury string) uint32 {
	t.Helper()
	var index uint32
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		index, err = repositories.NewSQLWalletMetaRepository(tx).IncrementLastIndex(context.Background(), network,
			treasury)
		return err
	}); err != nil {
		t.Fatalf("issue an index on %s: %v", network, err)
	}
	return index
}

// EVM networks on one seed and path derive one address at an index, so each index goes to one customer whichever
// network asked; a network on its own seed, and another family's, counts alone.
func TestNetworksOnOneSeedIssueEachIndexOnce(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	sepolia := seedIndexNetwork(t, db, sharedEVMTreasury, evmMainPath, 0)
	bsc := seedIndexNetwork(t, db, sharedEVMTreasury, evmMainPath, 0)
	own := seedIndexNetwork(t, db, ownEVMTreasury, evmMainPath, 0)
	// The same index-0 address at another path is another key.
	account := seedIndexNetwork(t, db, sharedEVMTreasury, "m/44'/60'/1'/0/0", 0)
	tron := seedIndexNetwork(t, db, "TSKvjhQNDANJveNSCZKTrUPDYKQEN8WYR4", "m/44'/195'/0'/0/0", 0)

	var got []uint32
	for _, step := range []struct {
		network  uuid.UUID
		treasury string
	}{
		{sepolia, sharedEVMTreasury}, {bsc, sharedEVMTreasury}, {sepolia, sharedEVMTreasury}, {own, ownEVMTreasury},
		{account, sharedEVMTreasury}, {tron, "TSKvjhQNDANJveNSCZKTrUPDYKQEN8WYR4"}, {own, ownEVMTreasury},
		{bsc, sharedEVMTreasury},
	} {
		got = append(got, issueIndex(t, db, step.network, step.treasury))
	}
	if want := []uint32{1, 2, 3, 1, 1, 1, 2, 4}; !slices.Equal(got, want) {
		t.Fatalf("issued %v, want %v: Sepolia and BSC share one counter, the others count alone", got, want)
	}
}

// Two creations at once on two networks of one seed: the second waits for the first and takes the next index.
func TestTwoNetworksOnOneSeedNeverIssueOneIndexAtOnce(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	sepolia := seedIndexNetwork(t, db, sharedEVMTreasury, evmMainPath, 5)
	bsc := seedIndexNetwork(t, db, sharedEVMTreasury, evmMainPath, 3)

	first := db.Begin()
	defer first.Rollback()
	held, err := repositories.NewSQLWalletMetaRepository(first).IncrementLastIndex(context.Background(), sepolia,
		sharedEVMTreasury)
	if err != nil || held != 6 {
		t.Fatalf("the first creation took index %d (%v), want 6: the highest of the seed's networks plus one", held, err)
	}
	second := make(chan uint32, 1)
	go func() { second <- issueIndex(t, db, bsc, sharedEVMTreasury) }()
	deadline := time.Now().Add(10 * time.Second)
	for waiting := int64(0); waiting == 0; time.Sleep(10 * time.Millisecond) {
		if err := db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND datname = current_database()`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		select {
		case index := <-second:
			t.Fatalf("the second creation took index %d without waiting for the first's %d", index, held)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the second creation never waited for the first")
		}
	}
	if err := first.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if index := <-second; index != held+1 {
		t.Fatalf("the second creation took index %d, want %d", index, held+1)
	}

	// A burst on both networks: every index once.
	var mu sync.Mutex
	var issued []uint32
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			network := []uuid.UUID{sepolia, bsc}[i%2]
			var index uint32
			err := db.Transaction(func(tx *gorm.DB) error {
				var err error
				index, err = repositories.NewSQLWalletMetaRepository(tx).IncrementLastIndex(context.Background(),
					network, sharedEVMTreasury)
				return err
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("a creation in the burst: %v", err)
				return
			}
			issued = append(issued, index)
		})
	}
	wg.Wait()
	slices.Sort(issued)
	for i, index := range issued {
		if index != held+2+uint32(i) {
			t.Fatalf("the burst issued %v, want each index from %d once", issued, held+2)
		}
	}
}

// The lock key every writer computes alike: a key changed in one release splits the lock during its deploy.
func TestTheDepositIndexLockKeyNeverChanges(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := seedIndexNetwork(t, db, sharedEVMTreasury, evmMainPath, 0)
	tx := db.Begin()
	defer tx.Rollback()
	if _, err := repositories.LockDepositIndex(tx, network); err != nil {
		t.Fatal(err)
	}
	var held int64
	if err := db.Raw(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND ((classid::bigint << 32) | objid::bigint) = hashtextextended('fiatless:deposit_index:' || ? || ':' || ?, 0)`,
		sharedEVMTreasury, evmMainPath).Scan(&held).Error; err != nil {
		t.Fatal(err)
	}
	if held != 1 {
		t.Fatalf("%d advisory locks hold the key 'fiatless:deposit_index:<main address>:<main path>', want one", held)
	}
}
