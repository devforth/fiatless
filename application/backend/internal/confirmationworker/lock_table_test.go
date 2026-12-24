package confirmationworker

import (
	"fmt"
	"testing"
	"time"

	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The advisory locks the transaction holds.
func advisoryLocks(t *testing.T, tx *gorm.DB) int64 {
	t.Helper()
	var held int64
	if err := tx.Raw(`SELECT count(*) FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory'`).
		Row().Scan(&held); err != nil {
		t.Fatal(err)
	}
	return held
}

func blockedSessions(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var waiting int64
	if err := db.Raw(`
		SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session ON session.pid = lock.pid
		 WHERE NOT lock.granted AND session.datname = current_database()`).Row().Scan(&waiting); err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	return waiting
}

// Until n sessions wait or done returns; its error, if it returned.
func untilBlockedOrDone(t *testing.T, db *gorm.DB, n int64, done <-chan error) (bool, error) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			return true, err
		default:
		}
		if blockedSessions(t, db) >= n {
			return false, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("neither %d sessions waited nor the work returned", n)
	return false, nil
}

// A write paying 2000 customers a token not enabled yet holds one naming lock, the token's, not one per address.
func TestAWriteHoldsOneNamingLockPerAsset(t *testing.T) {
	t.Parallel()
	f := seedTronArrivals(t)
	evmArrivals{db: f.db, blockchainID: f.blockchainID}.admit(t, f.token)
	transaction := f.observe(t, 101, f.stranger, f.multiSend(seedTronCustomers(t, f, 2000)))
	if err := runtimeConnection(t, f.db).Transaction(func(tx *gorm.DB) error {
		if err := f.writeIn(tx, transaction); err != nil {
			return err
		}
		if held := advisoryLocks(t, tx); held != 1 {
			t.Errorf("the write holds %d advisory locks, want the token's one naming lock", held)
		}
		return nil
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// 10,000 customers no ANALYZE has seen are paid a token not enabled yet. The naming finds each effect's wallet and
// deposit wallet by index, whatever the statistics say: the write reads a few dozen rows per customer, where the join
// planned without statistics read every wallet and deposit wallet once per effect (200 million rows, 22 s).
func TestAWriteToCustomersNoAnalyzeHasSeenReadsAFewRowsEach(t *testing.T) {
	testutil.Budget(t)
	f := seedTronArrivals(t)
	evmArrivals{db: f.db, blockchainID: f.blockchainID}.admit(t, f.token)
	n := dustCount(10000)
	transaction := f.observe(t, 101, f.stranger, f.multiSend(seedTronCustomersUnanalyzed(t, f, n)))
	var read int64
	started := time.Now()
	if err := runtimeConnection(t, f.db).Transaction(func(tx *gorm.DB) error {
		if err := f.writeIn(tx, transaction); err != nil {
			return err
		}
		read = testutil.RowsRead(t, tx, "wallets", "deposit_wallets")
		return nil
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	t.Logf("the write of %d payments read %d wallet and deposit wallet rows in %s", n, read,
		time.Since(started).Round(time.Millisecond))
	if read > int64(50*n) {
		t.Fatalf("the write of %d payments read %d wallet and deposit wallet rows, want at most %d", n, read, 50*n)
	}
	if unnamed := f.scalarText(t, `SELECT count(*)::text FROM chain_effects WHERE chain_asset_id = ? AND amount > 0
	                                 AND wallet_id IS NULL`, f.token); unnamed != fmt.Sprint(n) {
		t.Fatalf("%s of the %d payments are unnamed, want all", unnamed, n)
	}
}

// One TRC-20 multi-send of the token paying each topic's address 1 unit, from a contract call.
func (f tronArrivals) multiSend(topics []string) chaintron.Observation {
	logs := make([]chaintron.LogObservation, len(topics))
	for index, topic := range topics {
		logs[index] = chaintron.LogObservation{ContractAddress: f.contract, LogIndex: uint64(index),
			Data: fmt.Sprintf("0x%064x", 1), Topics: []string{chaintron.TRC20TransferTopic, f.strangerTopic, topic}}
	}
	contract := f.contract
	return chaintron.Observation{ContractType: chaintron.ContractTypeTriggerSmart, To: &contract, ValueSun: "0",
		Logs: logs}
}
