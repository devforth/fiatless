package solanaoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/ops"
	"fiatless/internal/outbound"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const payoutPostings = `
	SELECT w.status || ' ' || COALESCE((SELECT string_agg(p.role || '=' || trim_scale(p.amount)::text, ',' ORDER BY p.role)
	                                      FROM project_asset_postings AS p WHERE p.withdrawal_id = w.id), '-')
	  FROM withdrawals AS w WHERE w.id = ?`

func (f *fixture) runtime(t *testing.T, door func(*gorm.DB) error) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) { err = door(runtime) })
	return err
}

// Before: no door settled a Solana payout the old database paid after the restore point, so the recovery stayed open
// with every network held, and the restored lane paid it again under a fresh blockhash once accepted. Now it settles
// on the transfer as the lane did, the rent of the token account it opened included.
func TestARestoredSolanaPayoutSettlesOnTheTransferThatPaidIt(t *testing.T) {
	for _, token := range []bool{false, true} {
		t.Run(map[bool]string{false: "SOL", true: "a token opening its account"}[token], func(t *testing.T) {
			var f *fixture
			var request SigningRequest
			if token {
				f = newSPLFixture(t)
				request = f.splRequest(100_000, 100_100, destinationRentLamports)
			} else {
				f = newFixture(t)
				request = f.request(100_000, 100_100)
			}
			ctx := context.Background()
			var point time.Time
			if err := f.db.Raw(`SELECT clock_timestamp()`).Row().Scan(&point); err != nil {
				t.Fatal(err)
			}
			restore := testutil.Dump(t, f.db)

			// The old database pays it; the chain confirms it and the lane settles it.
			execution := f.claim(t)
			prepared, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, request)
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			if _, err := f.store.Broadcast(ctx, prepared, func(context.Context, string) (SendOutcome, string, error) {
				return SendAccepted, "sig", nil
			}); err != nil {
				t.Fatalf("broadcast: %v", err)
			}
			f.landAt(t, prepared.TxHash, 600_001, token)
			if err := f.store.SettleNext(ctx, "settler-1"); err != nil {
				t.Fatalf("the old database settles: %v", err)
			}
			settled := f.scalar(t, payoutPostings, f.withdrawalID)
			want := "confirmed network_fee=0.000005,principal=2.5"
			if token {
				want = "confirmed network_fee=0.000005,principal=2.5,rent=0.00203928"
			}
			if settled != want {
				t.Fatalf("premise: the old database settled %s", settled)
			}

			restoredDB := restore(t)
			restored := *f
			restored.db = restoredDB
			if restored.store, err = NewStore(restoredDB); err != nil {
				t.Fatal(err)
			}
			testutil.Replay(t, f.db, restoredDB, f.blockchainID, prepared.TxHash)
			if err := restored.runtime(t, func(runtime *gorm.DB) error {
				_, err := ops.BeginRecovery(ctx, runtime, ops.BeginRecoveryRequest{
					RecoveryPoint: point, Operator: "bob", Reason: "restored from the dump before the send"})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := restored.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, outbound.ErrNoWork) {
				t.Fatalf("the restored lane claimed during the recovery: %v", err)
			}
			if err := restored.runtime(t, func(runtime *gorm.DB) error {
				_, err := ops.MatchRecoveredPayout(ctx, runtime, ops.MatchRecoveredPayoutRequest{
					WithdrawalID: f.withdrawalID, TxHash: prepared.TxHash, Operator: "alice",
					Reason: "the old database's log shows it sent"})
				return err
			}); err != nil {
				t.Fatalf("match: %v", err)
			}
			if got := restored.scalar(t, payoutPostings, f.withdrawalID); got != settled {
				t.Fatalf("the restored database settled %s, the old one %s", got, settled)
			}
			mustExec(t, restoredDB, `UPDATE chain_blocks SET block_time = (SELECT opened_at FROM recovery_holds)
				+ interval '5 minutes 1 second' WHERE id IN (SELECT last_block_id FROM chain_sync_checkpoints)`)
			mustExec(t, restoredDB, `UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp(),
				node_heads_observed_at = clock_timestamp()`)
			if err := restored.runtime(t, func(runtime *gorm.DB) error {
				_, _, err := ops.AcceptRecovery(ctx, runtime, ops.AcceptRecoveryRequest{Operator: "alice", Reason: "matched"})
				return err
			}); err != nil {
				t.Fatalf("accept: %v", err)
			}
			if lease, err := restored.store.Claim(ctx, "worker-1", []uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, outbound.ErrNoWork) {
				t.Fatalf("after the accept the lane claimed %v (%v): the payout would be sent again", lease, err)
			}
			if !strings.HasPrefix(restored.scalar(t, payoutPostings, f.withdrawalID), "confirmed ") {
				t.Fatal("the matched payout left confirmed")
			}
		})
	}
}
