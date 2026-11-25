package repositories_test

import (
	"strings"
	"testing"

	"gorm.io/gorm"
)

// A signed EVM tx never expires, so this exit would free the hold while the tx can still be mined.
func TestAnEVMLegCanNeverExpireUnsent(t *testing.T) {
	t.Parallel()
	fixture := newPreparedNativeFixture(t)

	err := expireUnsent(fixture.db, fixture.lease.ExecutionID)
	if err == nil {
		t.Fatal("an execution with no allocation was allowed to expire unsent")
	}
	if !strings.Contains(err.Error(), "no allocation") {
		t.Fatalf("unexpected refusal before allocation: %v", err)
	}

	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	); err != nil {
		t.Fatalf("PrepareSignedAttempt() error = %v", err)
	}

	err = expireUnsent(fixture.db, fixture.lease.ExecutionID)
	if err == nil {
		t.Fatal("a nonce-bearing EVM execution was allowed to expire unsent")
	}
	if !strings.Contains(err.Error(), "nonce-bearing") {
		t.Fatalf("unexpected refusal after signing: %v", err)
	}
}

func expireUnsent(db *gorm.DB, executionID any) error {
	return db.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'expired_unsent', updated_at = clock_timestamp()
		 WHERE id = ?
	`, executionID).Error
}
