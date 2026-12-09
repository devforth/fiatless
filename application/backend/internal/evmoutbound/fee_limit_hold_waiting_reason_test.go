package evmoutbound_test

import (
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
)

// R27-SCALE-HOLDBACK: a token held over its fee limit leaves its payouts unwritten, so the merchant's waiting_reason
// reads the token's one row: network_unavailable while it holds, nothing once it lapses or its own payout leaves the
// queue (MONEYPOLISH-HOLD-ROW).
func TestAPayoutOfATokenHeldOverItsFeeLimitWaitsAsNetworkUnavailable(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	payout := f.queuePayout(t, "0.05")
	reason := func() string {
		t.Helper()
		record, err := repositoriestest.NewExternalStore(t, f.db, f.asset.BlockchainID).GetWithdrawal(t.Context(), payout.ID)
		if err != nil {
			t.Fatal(err)
		}
		if record.WaitingReason == nil {
			return ""
		}
		return string(*record.WaitingReason)
	}
	if got := reason(); got != "" {
		t.Fatalf("premise: the payout waits as %q before any hold", got)
	}
	holder := f.queuePayout(t, "0.06")
	if err := f.db.Exec(`INSERT INTO outbound_fee_limit_holds (blockchain_id, chain_asset_id, withdrawal_id, held_until)
		VALUES (?, ?, ?, clock_timestamp() + interval '10 minutes')`,
		f.asset.BlockchainID, f.asset.NativeAssetID, holder.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got := reason(); got != "network_unavailable" {
		t.Fatalf("a payout of a held token waits as %q, want network_unavailable", got)
	}
	// As the lane reads it: a hold whose own payout left the queue holds nothing, though it has not lapsed.
	if err := f.db.Exec(`UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator',
		failure_message = 'test', next_attempt_at = NULL, completed_at = clock_timestamp(),
		updated_at = clock_timestamp() WHERE id = ?`, holder.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got := reason(); got != "" {
		t.Fatalf("a payout of a token whose hold's payout left the queue waits as %q, want nothing", got)
	}
	if err := f.db.Exec(`UPDATE outbound_fee_limit_holds SET withdrawal_id = ?`, f.queuePayout(t, "0.07").ID).
		Error; err != nil {
		t.Fatal(err)
	}
	if got := reason(); got != "network_unavailable" {
		t.Fatalf("a payout of a token held again waits as %q, want network_unavailable", got)
	}
	if err := f.db.Exec(`UPDATE outbound_fee_limit_holds SET held_until = clock_timestamp() - interval '1 second'`).
		Error; err != nil {
		t.Fatal(err)
	}
	if got := reason(); got != "" {
		t.Fatalf("a payout of a token whose hold lapsed waits as %q, want nothing", got)
	}
}
