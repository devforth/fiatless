package xrploutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The node is read for an issued payout or a sweep only while the claim would take it: a waiting or spent one leaves
// its lane idle.
func TestOnlyADueXRPLWithdrawalIsReadFor(t *testing.T) {
	t.Parallel()
	issued := newIssuedFixture(t, false)
	s := sweepFixtureOn(t, issued.fixture)
	s.sweep(t, "24", 12)
	sweeps := *s.store
	sweeps.sweeps = true
	read := func() (tokens int, treasury string) {
		t.Helper()
		assets, err := s.store.dueIssuedAssets(t.Context(), []uuid.UUID{s.blockchainID})
		if err != nil {
			t.Fatal(err)
		}
		if treasury, err = sweeps.dueSweepTreasury(t.Context(), s.blockchainID); err != nil {
			t.Fatal(err)
		}
		return len(assets), treasury
	}
	if tokens, treasury := read(); tokens != 1 || treasury != treasuryAddress {
		t.Fatalf("both due: %d issued assets and treasury %q to read, want 1 and %s", tokens, treasury, treasuryAddress)
	}
	for name, set := range map[string]string{
		"waiting": `next_attempt_at = clock_timestamp() + interval '1 hour', attempt_count = 0`,
		"spent":   `next_attempt_at = clock_timestamp(), attempt_count = max_attempts`,
	} {
		testutil.WithTriggersDisabled(t, s.db, "withdrawals", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE withdrawals SET last_attempt_at = clock_timestamp(), `+set)
		})
		if tokens, treasury := read(); tokens != 0 || treasury != "" {
			t.Fatalf("both %s: %d issued assets and treasury %q to read, want none", name, tokens, treasury)
		}
	}
}
