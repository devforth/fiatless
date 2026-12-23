package bitcoinoutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A cycle prices fees and coins only while the claim has a payout to take: a waiting or spent one leaves it idle.
func TestOnlyADueBitcoinPayoutStartsACycle(t *testing.T) {
	f := newOutboundFixture(t)
	due := func() bool {
		t.Helper()
		due, err := f.store.hasDueWork(t.Context(), []uuid.UUID{f.blockchainID})
		if err != nil {
			t.Fatal(err)
		}
		return due
	}
	if !due() {
		t.Fatal("a due payout starts no cycle")
	}
	for name, set := range map[string]string{
		"waiting": `next_attempt_at = clock_timestamp() + interval '1 hour', attempt_count = 0`,
		"spent":   `next_attempt_at = clock_timestamp(), attempt_count = max_attempts`,
	} {
		testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE withdrawals SET last_attempt_at = clock_timestamp(), `+set)
		})
		if due() {
			t.Fatalf("a %s payout starts a cycle", name)
		}
	}
}
