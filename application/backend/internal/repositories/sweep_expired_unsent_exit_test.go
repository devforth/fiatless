package repositories_test

import (
	"strings"
	"testing"

	"gorm.io/gorm"
)

// TestAnEVMLegCanNeverExpireUnsent is the money guard, and it runs against a
// real prepared EVM execution rather than reading the trigger's text.
//
// expired_unsent releases the fee hold and lets the address be re-planned. That
// is only safe when the signed bytes provably cannot be included, which on Tron
// is guaranteed by the expiration field inside those bytes. A signed EVM
// transaction never expires: it stays minable until its nonce is used. Allowing
// an EVM leg to take this exit would release the hold and re-plan the address
// while the original transaction is still in some node's mempool -- so the
// sweep would run twice and the second one would be paid for by a hold that had
// already been returned to the project.
func TestAnEVMLegCanNeverExpireUnsent(t *testing.T) {
	fixture := newPreparedNativeFixture(t)

	// Before any allocation exists there is nothing signed, so the exit is
	// refused for lack of evidence rather than on the nonce.
	err := migration36ExpireUnsent(fixture.db, fixture.lease.ExecutionID)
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

	// And now, with a real nonce burned and real signed bytes on record, the
	// refusal must name the nonce.
	err = migration36ExpireUnsent(fixture.db, fixture.lease.ExecutionID)
	if err == nil {
		t.Fatal("a nonce-bearing EVM execution was allowed to expire unsent")
	}
	if !strings.Contains(err.Error(), "nonce-bearing") {
		t.Fatalf("unexpected refusal after signing: %v", err)
	}
}

func migration36ExpireUnsent(db *gorm.DB, executionID any) error {
	return db.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'expired_unsent', updated_at = clock_timestamp()
		 WHERE id = ?
	`, executionID).Error
}
