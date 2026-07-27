package repositories_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestCanonicalityGenerationDownSerializesConcurrentTransition(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedConfirmationBlockchain(t, db, "canonicality-down-race", "TESTNET")
	policyID := uuid.New()
	required := int64(1)
	createConfirmationPolicy(
		t, db, policyID, blockchainID, 1,
		models.ConfirmationPolicyModeCount, &required, nil,
	)
	transaction := newDetectedCountTransaction(
		blockchainID, policyID, 1, required, "canonicality-down-race-"+uuid.NewString(),
	)
	if err := db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
		t.Fatalf("create canonicality downgrade transaction: %v", err)
	}

	writer := db.Begin()
	if writer.Error != nil {
		t.Fatal(writer.Error)
	}
	writerOpen := true
	t.Cleanup(func() {
		if writerOpen {
			_ = writer.Rollback().Error
		}
	})
	now := time.Now().UTC().Truncate(time.Microsecond)
	result := writer.Model(&models.ChainTransaction{}).
		Where("id = ? AND state = 'detected'", transaction.ID).
		Updates(map[string]any{
			"state": models.ChainTransactionStateReverted, "reverted_at": now,
			"updated_at": now,
		})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("stage concurrent canonicality transition: rows=%d err=%v", result.RowsAffected, result.Error)
	}

	downSQL := canonicalityGenerationDownSQL(t)
	downPID := make(chan int, 1)
	downDone := make(chan error, 1)
	go func() {
		downDone <- db.Transaction(func(tx *gorm.DB) error {
			var pid int
			if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
				return err
			}
			downPID <- pid
			return tx.Exec(downSQL).Error
		})
	}()

	pid := <-downPID
	waitForCanonicalityDownLock(t, db, pid)
	if err := writer.Commit().Error; err != nil {
		t.Fatalf("commit concurrent canonicality transition: %v", err)
	}
	writerOpen = false

	err := <-downDone
	if err == nil || !strings.Contains(err.Error(), "cannot downgrade migration 16") {
		t.Fatalf("concurrent canonicality downgrade error = %v", err)
	}

	var reloaded models.ChainTransaction
	if err := db.First(&reloaded, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if reloaded.State != models.ChainTransactionStateReverted || reloaded.CanonicalityGeneration != 1 {
		t.Fatalf("canonicality transition after refused downgrade = %s/%d, want reverted/1",
			reloaded.State, reloaded.CanonicalityGeneration)
	}

	var guardExists bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM pg_trigger
			 WHERE tgname = 'chain_transactions_canonicality_generation_guard'
			   AND NOT tgisinternal
		)
	`).Scan(&guardExists).Error; err != nil {
		t.Fatal(err)
	}
	if !guardExists {
		t.Fatal("canonicality generation guard disappeared after refused concurrent downgrade")
	}
}

func canonicalityGenerationDownSQL(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve canonicality generation migration test path")
	}
	raw, err := os.ReadFile(filepath.Join(
		filepath.Dir(file), "..", "..", "migrations",
		"16_chain_transaction_canonicality_generation.down.sql",
	))
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimSpace(string(raw))
	body = strings.TrimSpace(strings.TrimPrefix(body, "BEGIN;"))
	return strings.TrimSpace(strings.TrimSuffix(body, "COMMIT;"))
}

func waitForCanonicalityDownLock(t *testing.T, db *gorm.DB, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var blocked bool
		if err := db.Raw(`
			SELECT EXISTS (
				SELECT 1
				  FROM pg_locks AS lock
				  JOIN pg_class AS relation ON relation.oid = lock.relation
				 WHERE lock.pid = ?
				   AND relation.relname = 'chain_transactions'
				   AND NOT lock.granted
			)
		`, pid).Scan(&blocked).Error; err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("canonicality downgrade did not wait for the concurrent state writer")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
