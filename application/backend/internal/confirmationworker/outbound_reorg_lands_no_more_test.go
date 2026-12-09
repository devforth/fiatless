package confirmationworker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const landsNoMoreState = `
	SELECT w.status || '/' || COALESCE(w.failure_code, '-') || ' case=' ||
	       COALESCE((SELECT reorg.status || '/' || COALESCE(reorg.superseded_reason_code, '-')
	                   FROM outbound_canonical_reorg_cases AS reorg
	                  WHERE reorg.withdrawal_id = w.id ORDER BY reorg.generation DESC LIMIT 1), 'none') ||
	       ' account=' || (SELECT account.status FROM ledger_accounts AS account WHERE account.id = ?) ||
	       ' posted=' || (SELECT COALESCE(sum(CASE posting.direction WHEN 'credit' THEN posting.amount
	                                              ELSE -posting.amount END), 0)::text
	                        FROM ledger_postings AS posting WHERE posting.ledger_account_id = ?) ||
	       ' failed_events=' || (SELECT count(*) FROM outbox_events AS event
	                              WHERE event.aggregate_id = w.id::text AND event.event_type = 'payout.failed')
	  FROM withdrawals AS w WHERE w.id = ?`

// W8-3: a settled Tron payout whose block a reorg past the count took after its window closed can land no more, and
// its open case froze the network. The door refuses it while the bytes may still land; once the lane's absence proof
// holds, it fails a confirmed payout (failed_by_operator, payout.failed), leaves a failed one failed, keeps the
// reversal of its settlement, so the ledger has its amount and fee back, and thaws the network.
func TestASettledTronPayoutAReorgTookAfterItsWindowEndsFailedAtTheDoor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		succeeded bool
		// A failure announced before, as by a failed inclusion a later one reversed: the door announces it again.
		announced bool
		settled   string
		ended     string
	}{
		{"confirmed", true, false, "confirmed/-", "failed/failed_by_operator case=resolved/closed_by_operator " +
			"account=active posted=1000.00 failed_events=1"},
		{"confirmed after a failure was announced", true, true, "confirmed/-", "failed/failed_by_operator " +
			"case=resolved/closed_by_operator account=active posted=1000.00 failed_events=2"},
		{"failed on chain", false, false, "failed/protocol_execution_failed",
			"failed/protocol_execution_failed case=resolved/closed_by_operator account=active posted=1000.00 failed_events=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedTronNetwork(t)
			ctx := context.Background()
			state := func() string {
				var value string
				if err := f.db.Raw(landsNoMoreState, f.accountID, f.accountID, f.withdrawalID).Scan(&value).Error; err != nil {
					t.Fatal(err)
				}
				return value
			}
			execution, err := f.store.Claim(ctx, "tron-worker", []uuid.UUID{f.blockchainID}, time.Minute)
			if err != nil || execution == nil {
				t.Fatalf("claim: %v", err)
			}
			prepared, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, tronSigningRequest(2*time.Second))
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			if _, err := f.store.Broadcast(ctx, prepared,
				func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
					return tronoutbound.SendAccepted, "node-1", nil
				}); err != nil {
				t.Fatalf("broadcast: %v", err)
			}
			f.txHash = prepared.TxHash
			landed := f.payoutAt(t, 42, 420_000, tc.succeeded)
			f.transactionID = writeAsScanner(t, f.db, f.blockchainID, landed)
			f.confirmAt(t, 42)
			if err := f.store.SettleNext(ctx, "tron-settler"); err != nil {
				t.Fatalf("settle: %v", err)
			}
			if settled := state(); !strings.HasPrefix(settled, tc.settled+" case=none account=active") {
				t.Fatalf("settled: %s", settled)
			}
			f.rewind(t, landed.Block)
			var caseID uuid.UUID
			if err := f.db.Raw(`SELECT id FROM outbound_canonical_reorg_cases WHERE withdrawal_id = ? AND status = 'open'`,
				f.withdrawalID).Row().Scan(&caseID); err != nil {
				t.Fatal(err)
			}
			door := func() (ops.SupersededReorgCase, error) {
				var ended ops.SupersededReorgCase
				var err error
				testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
					ended, err = ops.SupersedeReorgCase(ctx, runtime, ops.SupersedeReorgCaseRequest{
						CaseID: caseID, Operator: "owner@example.test", Reason: "its window closed off the chain",
					})
				})
				return ended, err
			}
			reorged := state()
			if !strings.HasPrefix(reorged, tc.settled+" case=open/- account=frozen posted=1000.00") {
				t.Fatalf("after the reorg: %s", reorged)
			}

			// The bytes may still land: the door and the schema refuse, and nothing moves.
			if _, err := door(); !errors.Is(err, ops.ErrReorgedPayoutMayLand) {
				t.Fatalf("the door before the proof = %v, want ErrReorgedPayoutMayLand", err)
			}
			supersede := func() error {
				return f.db.Transaction(func(tx *gorm.DB) error {
					_, err := outbound.SupersedeReorgCase(tx, f.withdrawalID, outbound.Supersession{
						ActorType: "admin_user", Actor: "owner@example.test", Code: "closed_by_operator", Reason: "x",
					})
					return err
				})
			}
			const settledRefusal = "a settled payout's reorg case ends only when its transaction confirms again"
			if tc.succeeded {
				testutil.RequireRefusal(t, f.db.Exec(`
					UPDATE withdrawals
					   SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'by hand',
					       completed_at = clock_timestamp(), updated_at = clock_timestamp()
					 WHERE id = ?`, f.withdrawalID).Error, "55000", "terminal withdrawal is immutable",
					"fail a confirmed payout whose bytes may still land")
			} else {
				// Already failed, the payout leaves the proof as the case's only guard.
				testutil.RequireRefusal(t, supersede(), "23514", settledRefusal,
					"end a failed payout's case while its bytes may still land")
			}
			if now := state(); now != reorged {
				t.Fatalf("refused, the state moved from %s to %s", reorged, now)
			}

			restore := waitForTronExpiration(t, f.db, f.blockchainID, prepared.Expiration)
			defer restore()
			if tc.succeeded {
				// The case alone does not end while the payout still reads confirmed.
				testutil.RequireRefusal(t, supersede(), "23514", settledRefusal,
					"end a confirmed payout's case without failing it")
			}
			if tc.announced {
				mustExec(t, f.db, `
					INSERT INTO outbox_events (
						id, deduplication_key, event_type, aggregate_type, aggregate_id, payload,
						occurred_at, created_at)
					SELECT gen_random_uuid(), 'withdrawal:' || id::text || ':withdrawal.failed', 'payout.failed',
					       'withdrawal', id::text, public.withdrawal_event_payload(w), now(), now()
					  FROM withdrawals AS w WHERE id = ?`, f.withdrawalID)
			}

			ended, err := door()
			if err != nil || !ended.LandsNoMore || ended.WithdrawalID != f.withdrawalID {
				t.Fatalf("the door = %+v, %v; want the case ended as one that can land no more", ended, err)
			}
			if got := state(); got != tc.ended {
				t.Fatalf("after the door: %s\nwant: %s", got, tc.ended)
			}
			var told string
			if err := f.db.Raw(`SELECT COALESCE(string_agg(payload->>'status' || '/' || (payload->'failure'->>'code'), ','
				ORDER BY created_at), '') FROM outbox_events WHERE aggregate_id = ? AND event_type = 'payout.failed'`,
				f.withdrawalID.String()).Scan(&told).Error; err != nil {
				t.Fatal(err)
			}
			if tc.succeeded && !strings.HasSuffix(told, "failed/failed_by_operator") {
				t.Fatalf("the merchant is told %q, want payout.failed with failed_by_operator last", told)
			}
			var audits int64
			if err := f.db.Raw(`SELECT count(*) FROM audit_events WHERE action = 'withdrawal.failed_after_reorg'
				AND target_id = ? AND actor_id = 'owner@example.test'`, f.withdrawalID.String()).Scan(&audits).Error; err != nil {
				t.Fatal(err)
			}
			if audits != 1 {
				t.Fatalf("%d audit rows name the door's decision, want 1", audits)
			}

			// The network pays again.
			second := uuid.New()
			mustExec(t, f.db, `
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id, amount, destination_type,
					destination_address, fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
				) SELECT ?, blockchain_id, chain_asset_id, 1, 'address', destination_address,
				         'normal', 'queued', now(), 'lands-no-more', now(), now(), gen_random_uuid()::text
				    FROM withdrawals WHERE id = ?`, second, f.withdrawalID)
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				store, err := tronoutbound.NewStore(runtime)
				if err != nil {
					t.Fatal(err)
				}
				claimed, err := store.Claim(ctx, "tron-worker-2", []uuid.UUID{f.blockchainID}, time.Minute)
				if err != nil || claimed == nil || claimed.Lease.WithdrawalID != second {
					t.Fatalf("a new payout's claim = %+v, %v; want it claimed once the network thawed", claimed, err)
				}
			})
		})
	}
}

// Only a Tron payout's bytes are proven to land no more: another family's settled payout a reorg took is told what ends
// its case, its transaction confirming again.
func TestTheDoorLeavesAnotherFamilysReorgedPayoutToItsTransaction(t *testing.T) {
	t.Parallel()
	orphan := settleXRPLLane(t, false, true)
	projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
	var caseID uuid.UUID
	if err := orphan.db.Raw(`SELECT id FROM outbound_canonical_reorg_cases WHERE withdrawal_id = ?`, orphan.withdrawalID).
		Row().Scan(&caseID); err != nil {
		t.Fatal(err)
	}
	var err error
	testutil.WithPostgresRole(t, orphan.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_, err = ops.SupersedeReorgCase(t.Context(), runtime, ops.SupersedeReorgCaseRequest{
			CaseID: caseID, Operator: "owner@example.test", Reason: "its ledger is gone",
		})
	})
	testutil.RequireRefusal(t, err, "23514", "a settled payout's reorg case ends only when its transaction confirms again",
		"end a settled XRPL payout's case while its transaction is off the chain")
}
