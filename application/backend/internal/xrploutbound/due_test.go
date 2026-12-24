package xrploutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The node is read for a payout or a sweep only while the claim would take it: a waiting or spent one leaves its lane
// idle.
func TestOnlyADueXRPLWithdrawalIsReadFor(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	s.sweep(t, "24", 12)
	// A fresh reading, so only a due payout asks for another.
	s.spendable(t, 50_000_000)
	sweeps := *s.store
	sweeps.sweeps = true
	read := func() (payout bool, sweepTreasury string) {
		t.Helper()
		payout, err := s.store.needsTreasuryRead(t.Context(), []uuid.UUID{s.blockchainID}, treasuryAddress, true)
		if err != nil {
			t.Fatal(err)
		}
		if sweepTreasury, err = sweeps.dueSweepTreasury(t.Context(), s.blockchainID); err != nil {
			t.Fatal(err)
		}
		return payout, sweepTreasury
	}
	if payout, treasury := read(); !payout || treasury != treasuryAddress {
		t.Fatalf("both due: payout %t and sweep treasury %q to read, want true and %s", payout, treasury, treasuryAddress)
	}
	for name, set := range map[string]string{
		"waiting": `next_attempt_at = clock_timestamp() + interval '1 hour', attempt_count = 0`,
		"spent":   `next_attempt_at = clock_timestamp(), attempt_count = max_attempts`,
	} {
		testutil.WithTriggersDisabled(t, s.db, "withdrawals", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE withdrawals SET last_attempt_at = clock_timestamp(), `+set)
		})
		if payout, treasury := read(); payout || treasury != "" {
			t.Fatalf("both %s: payout %t and sweep treasury %q to read, want neither", name, payout, treasury)
		}
	}
}
