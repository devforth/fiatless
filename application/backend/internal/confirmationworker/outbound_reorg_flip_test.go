package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The payout, its reorg cases and its lifecycle events on one line.
func flippedPayout(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	var line string
	if err := db.Raw(`
		SELECT withdrawal.status || '/' || COALESCE(withdrawal.failure_code, '-')
		    || ' cases=' || (SELECT count(*) FILTER (WHERE reorg.status = 'resolved') || '/' || count(*)
		                       FROM outbound_canonical_reorg_cases AS reorg WHERE reorg.withdrawal_id = withdrawal.id)
		    || ' frozen=' || (SELECT count(*) FROM ledger_accounts AS account
		                       WHERE account.blockchain_id = withdrawal.blockchain_id AND account.status <> 'active')
		    || ' confirmed=' || (SELECT count(*) FROM outbox_events AS event
		                          WHERE event.aggregate_id = withdrawal.id::text
		                            AND event.event_type = 'payout.confirmed')
		    || ' failed=' || (SELECT count(*) FROM outbox_events AS event
		                       WHERE event.aggregate_id = withdrawal.id::text AND event.event_type = 'payout.failed')
		  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?`, withdrawalID).Row().Scan(&line); err != nil {
		t.Fatal(err)
	}
	return line
}

// Each settlement root's net charge, by role: the root and every reversal chained below it.
func settledByRole(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	var line string
	if err := db.Raw(`
		WITH RECURSIVE chain AS (
		    SELECT root.id, root.role AS root_role, root.direction, root.amount
		      FROM ledger_postings AS root
		     WHERE root.withdrawal_id = ? AND root.source_type = 'withdrawal_settlement'
		    UNION ALL
		    SELECT child.id, chain.root_role, child.direction, child.amount
		      FROM ledger_postings AS child JOIN chain ON child.reverses_posting_id = chain.id
		)
		SELECT COALESCE(string_agg(root_role || '=' || net, ' ' ORDER BY root_role), '')
		  FROM (SELECT root_role,
		               trim_scale(sum(CASE direction WHEN 'debit' THEN amount ELSE -amount END))::text AS net
		          FROM chain GROUP BY root_role) AS roles`, withdrawalID).Row().Scan(&line); err != nil {
		t.Fatal(err)
	}
	return line
}

// The payout's holds of the generation that landed.
func landedHolds(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	var line string
	if err := db.Raw(`
		SELECT string_agg(hold.purpose || ':' || hold.status, ' ' ORDER BY hold.purpose)
		  FROM withdrawal_reservations AS hold
		 WHERE hold.withdrawal_id = ?
		   AND hold.generation = (SELECT max(generation) FROM withdrawal_reservations WHERE withdrawal_id = ?)`,
		withdrawalID, withdrawalID).Row().Scan(&line); err != nil {
		t.Fatal(err)
	}
	return line
}

// getTransaction's amounts of a payout's transaction, which no transaction.* event names: it pays no customer.
func confirmedAmounts(t *testing.T, db *gorm.DB, transactionID uuid.UUID) string {
	t.Helper()
	var told int64
	if err := db.Raw(`SELECT count(*) FROM outbox_events WHERE aggregate_type = 'chain_transaction' AND aggregate_id = ?`,
		transactionID.String()).Scan(&told).Error; err != nil || told != 0 {
		t.Fatalf("the payout's transaction has %d transaction.* events (err %v), want none", told, err)
	}
	var amounts []string
	for _, amount := range getTransactionAmounts(t, lateLinkFixture{db: db, transactionID: transactionID}) {
		amounts = append(amounts, amount["amount"])
	}
	slices.Sort(amounts)
	return strings.Join(amounts, ",")
}

func settleTronPayout(t *testing.T, f *tronReorgFixture, position, feeSun int64, succeeded bool) canonical.Transaction {
	t.Helper()
	f.txHash = f.broadcastPayout(t)
	first := f.payoutAt(t, position, feeSun, succeeded)
	f.transactionID = writeAsScanner(t, f.db, f.blockchainID, first)
	f.confirmAt(t, position)
	if err := f.store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the Tron withdrawal: %v", err)
	}
	return first
}

// The reorg's block goes, and the same bytes land at position where they fared the other way.
func (f tronReorgFixture) reincludeAt(
	t *testing.T, orphaned canonical.BlockReference, position, feeSun int64, succeeded bool,
) canonical.Transaction {
	t.Helper()
	f.rewind(t, orphaned)
	again := f.payoutAt(t, position, feeSun, succeeded)
	writeAsScanner(t, f.db, f.blockchainID, again)
	f.confirmAt(t, position)
	return again
}

// A settled payout its reorg put back with the other outcome takes it: the ledger charges what that inclusion did,
// the merchant is told, and the accounts the reorg froze thaw.
func TestATronPayoutReincludedWithTheOtherOutcomeTakesIt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name              string
		first, again      int64
		succeeded         bool
		settled, charged  string
		holdsAfter, after string
	}{
		{"succeeded, then failed", 420_000, 765_000, true, "2.92", "0.765",
			"network_fee:consumed principal:consumed",
			"failed/protocol_execution_failed cases=1/1 frozen=0 confirmed=1 failed=1"},
		// Free, it settled no fee root: the fee is the failed inclusion's own effect.
		{"succeeded for free, then failed", 0, 765_000, true, "2.5", "0.765",
			"network_fee:released principal:consumed",
			"failed/protocol_execution_failed cases=1/1 frozen=0 confirmed=1 failed=1"},
		{"failed, then succeeded", 420_000, 765_000, false, "0.42", "3.265",
			"network_fee:consumed principal:consumed",
			"confirmed/- cases=1/1 frozen=0 confirmed=1 failed=1"},
		{"failed, then succeeded for free", 420_000, 0, false, "0.42", "2.5",
			"network_fee:consumed principal:consumed",
			"confirmed/- cases=1/1 frozen=0 confirmed=1 failed=1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedTronNetwork(t)
			first := settleTronPayout(t, &f, 42, test.first, test.succeeded)
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.settled {
				t.Fatalf("premise: the settled payout charged %s, want %s", charged, test.settled)
			}

			f.reincludeAt(t, first.Block, 70, test.again, !test.succeeded)
			if got := flippedPayout(t, f.db, f.withdrawalID); got != test.after {
				t.Fatalf("the re-included payout is %q, want %q", got, test.after)
			}
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.charged {
				t.Fatalf("the re-included payout charges %s, want %s: what its new inclusion moved and burned",
					charged, test.charged)
			}
			if holds := landedHolds(t, f.db, f.withdrawalID); holds != test.holdsAfter {
				t.Fatalf("the payout's holds are %q, want %q", holds, test.holdsAfter)
			}
			// getTransaction says what the payout moved at its re-inclusion.
			moved := ""
			if !test.succeeded {
				moved = "-2.5"
			}
			if amounts := confirmedAmounts(t, f.db, f.transactionID); amounts != moved {
				t.Fatalf("the re-inclusion's getTransaction amounts are %q, want %q", amounts, moved)
			}
		})
	}
}

// A payout whose outcome changed can be reorganised again: each re-inclusion leaves the ledger exact, and each change
// of outcome reaches the merchant, the second payout.confirmed or payout.failed included.
func TestATronPayoutWhoseOutcomeChangedIsReorganisedAgainExactly(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name             string
		succeeded, third bool
		second, charged  string
		after            string
	}{
		{"succeeded, failed, then failed again", true, false, "0.765", "0.5",
			"failed/protocol_execution_failed cases=2/2 frozen=0 confirmed=1 failed=1"},
		{"succeeded, failed, then succeeded", true, true, "0.765", "3",
			"confirmed/- cases=2/2 frozen=0 confirmed=2 failed=1"},
		{"failed, succeeded, then failed", false, false, "3.265", "0.5",
			"failed/protocol_execution_failed cases=2/2 frozen=0 confirmed=1 failed=2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedTronNetwork(t)
			first := settleTronPayout(t, &f, 42, 420_000, test.succeeded)
			again := f.reincludeAt(t, first.Block, 70, 765_000, !test.succeeded)
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.second {
				t.Fatalf("premise: the first change of outcome charges %s, want %s", charged, test.second)
			}

			// Past 90, where the confirmation at 70 buried its checkpoint.
			f.reincludeAt(t, again.Block, 120, 500_000, test.third)
			if got := flippedPayout(t, f.db, f.withdrawalID); got != test.after {
				t.Fatalf("after the second re-inclusion the payout is %q, want %q", got, test.after)
			}
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.charged {
				t.Fatalf("after the second re-inclusion the payout charges %s, want %s", charged, test.charged)
			}
			// The first outcome again: announced under the reorg's own key, dated when the payout took it.
			dated, want := "", "none"
			if test.third == test.succeeded {
				want = "true"
			}
			if err := f.db.Raw(`
				SELECT COALESCE(string_agg((event.occurred_at = withdrawal.updated_at)::text, ','), 'none')
				  FROM withdrawals AS withdrawal
				  JOIN outbox_events AS event ON event.aggregate_id = withdrawal.id::text
				   AND event.deduplication_key LIKE '%:withdrawal.' || withdrawal.status || ':reorg:%'
				 WHERE withdrawal.id = ?`, f.withdrawalID).Row().Scan(&dated); err != nil {
				t.Fatal(err)
			}
			if dated != want {
				t.Fatalf("the outcome announced again is dated when the payout took it: %s, want %s", dated, want)
			}
		})
	}
}

// Re-included and reorganised out again before it confirmed: the first reorg's case still covers the transaction, the
// door leaves it while its bytes are off chain whatever outcome they last carried, and their next inclusion ends it.
func TestAReinclusionReorgedOutBeforeItConfirmsKeepsItsCase(t *testing.T) {
	t.Parallel()
	for _, other := range []bool{false, true} {
		t.Run(fmt.Sprintf("re-included with the other outcome=%t", other), func(t *testing.T) {
			f := seedTronNetwork(t)
			first := settleTronPayout(t, &f, 42, 420_000, true)
			f.rewind(t, first.Block)
			again := f.payoutAt(t, 70, 765_000, !other)
			writeAsScanner(t, f.db, f.blockchainID, again)
			f.rewind(t, again.Block)
			if got := flippedPayout(t, f.db, f.withdrawalID); got != "confirmed/- cases=0/1 frozen=1 confirmed=1 failed=0" {
				t.Fatalf("reorganised out again the payout is %q, want its one case open", got)
			}

			var caseID uuid.UUID
			if err := f.db.Raw(`SELECT id FROM outbound_canonical_reorg_cases WHERE withdrawal_id = ?`,
				f.withdrawalID).Row().Scan(&caseID); err != nil {
				t.Fatal(err)
			}
			var err error
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				_, err = ops.SupersedeReorgCase(t.Context(), runtime, ops.SupersedeReorgCaseRequest{
					CaseID: caseID, Operator: "owner@example.test", Reason: "reorganised out again",
				})
			})
			// Its window is open: the door says to wait for the proof, and the schema refuses the case itself.
			if !errors.Is(err, ops.ErrReorgedPayoutMayLand) {
				t.Fatalf("the door = %v, want ErrReorgedPayoutMayLand", err)
			}
			testutil.RequireRefusal(t, f.db.Transaction(func(tx *gorm.DB) error {
				_, err := outbound.SupersedeReorgCase(tx, f.withdrawalID, outbound.Supersession{
					ActorType: "admin_user", Actor: "owner@example.test", Code: ops.ReorgCaseClosedCode, Reason: "x",
				})
				return err
			}), "23514", "a settled payout's reorg case ends only when its transaction confirms again",
				"end the case of a settled payout whose bytes are off chain")

			f.reincludeAt(t, again.Block, 120, 500_000, true)
			if got := flippedPayout(t, f.db, f.withdrawalID); got != "confirmed/- cases=1/1 frozen=0 confirmed=1 failed=0" {
				t.Fatalf("included once more the payout is %q, want it confirmed with its case resolved", got)
			}
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != "3" {
				t.Fatalf("included once more the payout charges %s, want 3", charged)
			}
		})
	}
}

// A change of outcome a deferred check refuses at COMMIT parks its transaction for the cycle, as a refusal at its
// statement does, so the network's confirmations go on; once the check admits it, the payout takes the outcome.
func TestAChangeOfOutcomeRefusedAtCommitDoesNotHoldTheQueue(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	first := settleTronPayout(t, &f, 42, 420_000, true)
	f.rewind(t, first.Block)
	writeAsScanner(t, f.db, f.blockchainID, f.payoutAt(t, 70, 765_000, false))
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, chaintron.Stream, 70)
	_, required, _ := confirmationPolicyHead(t, f.db, f.blockchainID)
	testutil.BuryCheckpointBlock(t, f.db, f.blockchainID, chaintron.Stream, int64(required))
	refuseAtCommit(t, f.db, "withdrawals", "UPDATE",
		"OLD.status IS DISTINCT FROM NEW.status AND NEW.id = '"+f.withdrawalID.String()+"'")

	result, err := drainAsRuntime(t, f.db, f.blockchainID, chaintron.Stream)
	requireParkedAtCommit(t, result, err, f.transactionID)
	if got := flippedPayout(t, f.db, f.withdrawalID); got != "confirmed/- cases=0/1 frozen=1 confirmed=1 failed=0" {
		t.Fatalf("after the refused commit the payout is %q, want it as it settled with its case open", got)
	}

	mustExec(t, f.db, `DROP TRIGGER test_refuse_at_commit ON withdrawals`)
	if _, err := drainAsRuntime(t, f.db, f.blockchainID, chaintron.Stream); err != nil {
		t.Fatalf("drain once the check admits it: %v", err)
	}
	if got := flippedPayout(t, f.db, f.withdrawalID); got != "failed/protocol_execution_failed cases=1/1 frozen=0 confirmed=1 failed=1" {
		t.Fatalf("once the check admits it the payout is %q, want it failed with its case resolved", got)
	}
}

// Re-confirms the orphaned payout where it fared the other way, as the scanner and the confirmation lane would.
func reincludeWithTheOtherOutcome(
	t *testing.T, orphan laneOrphan, recordTransfer func(t *testing.T, db *gorm.DB, txID uuid.UUID),
) {
	t.Helper()
	testutil.WithPostgresRole(t, orphan.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, err := NewProcessor(runtime, "reorg-flip")
		if err != nil {
			t.Fatal(err)
		}
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			now, err := dbclock.Wall(tx)
			if err != nil {
				return err
			}
			if err := tx.Exec(`
				UPDATE chain_events SET status = 'canonical', finality = 'finalized', updated_at = ?
				 WHERE chain_transaction_id = ?`, now, orphan.transactionID).Error; err != nil {
				return err
			}
			detected := tx.Exec(`
				UPDATE chain_transactions AS transaction
				   SET state = 'detected', succeeded = NOT transaction.succeeded, reverted_at = NULL,
				       confirmed_at = NULL,
				       inclusion_block_id = inclusion.block_id, inclusion_position = inclusion.block_position,
				       inclusion_block_hash = inclusion.block_hash, scanner_stale = false, updated_at = ?
				  FROM (SELECT event.block_id, event.block_position, event.block_hash
				          FROM chain_events AS event WHERE event.chain_transaction_id = ? LIMIT 1) AS inclusion
				 WHERE transaction.id = ? AND transaction.state = 'reverted'`,
				now, orphan.transactionID, orphan.transactionID)
			if detected.Error != nil || detected.RowsAffected != 1 {
				return fmt.Errorf("re-include the transaction: rows=%d err=%v", detected.RowsAffected, detected.Error)
			}
			// A success decodes to its transfer; the failure it replaces recorded none.
			var succeeded bool
			if err := tx.Raw(`SELECT succeeded FROM chain_transactions WHERE id = ?`,
				orphan.transactionID).Row().Scan(&succeeded); err != nil {
				return err
			}
			if succeeded {
				recordTransfer(t, tx, orphan.transactionID)
			}
			if err := tx.Exec(`
				UPDATE chain_transactions
				   SET state = 'confirmed', confirmed_at = ?,
				       current_confirmation_count = required_confirmation_count, remaining_confirmation_count = 0,
				       progress_percent = 100, confirmation_calculated_at = ?, scanner_lag = 0, updated_at = ?
				 WHERE id = ?`, now, now, now, orphan.transactionID).Error; err != nil {
				return err
			}
			var transaction models.ChainTransaction
			if err := tx.First(&transaction, "id = ?", orphan.transactionID).Error; err != nil {
				return err
			}
			return processor.resolveOutboundCanonicalReorg(t.Context(), tx, &transaction, now)
		}); err != nil {
			t.Fatalf("resolve the re-included payout: %v", err)
		}
	})
}

// The generic lanes settle alike, so the Solana payout carries a rent root and the XRPL one does not.
func TestAGenericLanePayoutReincludedWithTheOtherOutcomeTakesIt(t *testing.T) {
	t.Parallel()
	for _, lane := range []struct {
		name              string
		settle            func(t *testing.T, succeeded bool) laneOrphan
		confirmed, failed string
		holds             string
	}{
		{"solana spl with account rent",
			func(t *testing.T, succeeded bool) laneOrphan {
				return settleSolanaLane(t, true, succeeded, destinationRentLamports)
			},
			"network_fee=0.000005 principal=2.5 rent=0.00203928", "network_fee=0.000005 principal=0 rent=0",
			"account_rent:consumed network_fee:consumed principal:consumed"},
		{"xrpl native",
			func(t *testing.T, succeeded bool) laneOrphan { return settleXRPLLane(t, false, succeeded) },
			"network_fee=0.000012 principal=12.5", "network_fee=0.000012 principal=0",
			"network_fee:consumed principal:consumed"},
	} {
		for _, succeeded := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/settled succeeded=%t", lane.name, succeeded), func(t *testing.T) {
				orphan := lane.settle(t, succeeded)
				projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
				reincludeWithTheOtherOutcome(t, orphan, testutil.RecordPayoutTransfer)

				wantStatus, wantRoles := "confirmed/- cases=1/1 frozen=0 confirmed=1 failed=1", lane.confirmed
				if succeeded {
					wantStatus, wantRoles = "failed/protocol_execution_failed cases=1/1 frozen=0 confirmed=1 failed=1",
						lane.failed
				}
				if got := flippedPayout(t, orphan.db, orphan.withdrawalID); got != wantStatus {
					t.Fatalf("the re-included payout is %q, want %q", got, wantStatus)
				}
				if got := settledByRole(t, orphan.db, orphan.withdrawalID); got != wantRoles {
					t.Fatalf("the settlement charges %q, want %q", got, wantRoles)
				}
				if got := landedHolds(t, orphan.db, orphan.withdrawalID); got != lane.holds {
					t.Fatalf("the payout's holds are %q, want %q", got, lane.holds)
				}
			})
		}
	}
}

// A failed Solana token payout re-included as a success whose CreateIdempotent found the account open paid no rent.
func TestASolanaReinclusionThatPaidNoRentPostsNone(t *testing.T) {
	t.Parallel()
	orphan := settleSolanaLane(t, true, false, destinationRentLamports)
	projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
	reincludeWithTheOtherOutcome(t, orphan, testutil.RecordPayoutTransferToAnOpenAccount)
	if got := flippedPayout(t, orphan.db, orphan.withdrawalID); got != "confirmed/- cases=1/1 frozen=0 confirmed=1 failed=1" {
		t.Fatalf("the re-included payout is %q, want it confirmed", got)
	}
	if got := settledByRole(t, orphan.db, orphan.withdrawalID); got != "network_fee=0.000005 principal=2.5" {
		t.Fatalf("the settlement charges %q, want the principal and fee and no rent", got)
	}
	if got := landedHolds(t, orphan.db, orphan.withdrawalID); got !=
		"account_rent:released network_fee:consumed principal:consumed" {
		t.Fatalf("the payout's holds are %q, want the rent left released", got)
	}
}

// A Tron payout settled as succeeded, reorged out and written again as detected: the case still open. With
// sameOutcome it succeeded there too; otherwise it failed.
func pendingOutcomeChange(t *testing.T, sameOutcome bool) tronReorgFixture {
	t.Helper()
	f := seedTronNetwork(t)
	first := settleTronPayout(t, &f, 42, 420_000, true)
	f.rewind(t, first.Block)
	writeAsScanner(t, f.db, f.blockchainID, f.payoutAt(t, 70, 765_000, sameOutcome))
	return f
}

const confirmInPlace = `
	UPDATE chain_transactions
	   SET state = 'confirmed', confirmed_at = clock_timestamp(),
	       current_confirmation_count = required_confirmation_count, remaining_confirmation_count = 0,
	       progress_percent = 100, updated_at = clock_timestamp()
	 WHERE id = ?`

const failPayout = `
	UPDATE withdrawals
	   SET status = 'failed', failure_code = 'protocol_execution_failed', failure_message = 'failed on re-inclusion',
	       completed_at = clock_timestamp(), updated_at = clock_timestamp()
	 WHERE id = ?`

// Runs steps as the lane's role in one transaction it then rolls back; returns the last step's error.
func tryAsRuntime(t *testing.T, db *gorm.DB, steps ...func(tx *gorm.DB) error) error {
	t.Helper()
	var last error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_ = runtime.Transaction(func(tx *gorm.DB) error {
			for index, step := range steps {
				last = step(tx)
				if last != nil && index != len(steps)-1 {
					t.Fatalf("premise step %d: %v", index, last)
				}
			}
			return errors.New("roll back")
		})
	})
	return last
}

func exec(query string, args ...any) func(tx *gorm.DB) error {
	return func(tx *gorm.DB) error { return tx.Exec(query, args...).Error }
}

// Only the payout's own transaction, confirmed again with the other outcome under its open case, changes a settled
// payout's status, and nothing else about the payout changes with it.
func TestASettledPayoutChangesOutcomeOnlyWithItsReinclusion(t *testing.T) {
	t.Parallel()
	flipped := pendingOutcomeChange(t, false)
	same := pendingOutcomeChange(t, true)
	untouched := seedTronNetwork(t)
	settleTronPayout(t, &untouched, 42, 420_000, true)

	for _, test := range []struct {
		name  string
		f     tronReorgFixture
		steps []func(tx *gorm.DB) error
	}{
		{"with no reorg case", untouched, []func(tx *gorm.DB) error{exec(failPayout, untouched.withdrawalID)}},
		{"before its transaction confirms again", flipped,
			[]func(tx *gorm.DB) error{exec(failPayout, flipped.withdrawalID)}},
		{"where its transaction confirmed with the same outcome", same, []func(tx *gorm.DB) error{
			exec(confirmInPlace, same.transactionID), exec(failPayout, same.withdrawalID)}},
		{"with its hash changed too", flipped, []func(tx *gorm.DB) error{
			exec(confirmInPlace, flipped.transactionID),
			exec(`UPDATE withdrawals SET status = 'failed', failure_code = 'protocol_execution_failed',
			       failure_message = 'x', tx_hash = tx_hash || '0' WHERE id = ?`,
				flipped.withdrawalID)}},
		{"to a failure of another kind", flipped, []func(tx *gorm.DB) error{
			exec(confirmInPlace, flipped.transactionID),
			exec(`UPDATE withdrawals SET status = 'failed', failure_code = 'insufficient_balance',
			       failure_message = 'x' WHERE id = ?`, flipped.withdrawalID)}},
		// The door's code, which only bytes that can land no more admit.
		{"as failed by an operator", flipped, []func(tx *gorm.DB) error{
			exec(confirmInPlace, flipped.transactionID),
			exec(`UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator',
			       failure_message = 'x' WHERE id = ?`, flipped.withdrawalID)}},
		{"in its completion time alone", same, []func(tx *gorm.DB) error{
			exec(confirmInPlace, same.transactionID),
			exec(`UPDATE withdrawals SET completed_at = clock_timestamp(), updated_at = clock_timestamp() WHERE id = ?`,
				same.withdrawalID)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := tryAsRuntime(t, test.f.db, test.steps...)
			testutil.RequireRefusal(t, err, "55000", "terminal withdrawal is immutable", "fail a settled payout "+test.name)
		})
	}
	t.Run("once its transaction confirmed again as failed", func(t *testing.T) {
		if err := tryAsRuntime(t, flipped.db, exec(confirmInPlace, flipped.transactionID),
			exec(failPayout, flipped.withdrawalID)); err != nil {
			t.Fatalf("the payout could not take its re-inclusion's outcome: %v", err)
		}
	})
}

// A hold a failed payout released is consumed again only by that payout's re-inclusion as succeeded.
func TestAReleasedHoldIsConsumedOnlyByAReinclusionThatSucceeded(t *testing.T) {
	t.Parallel()
	consume := func(f tronReorgFixture) []func(tx *gorm.DB) error {
		postingID := uuid.New()
		return []func(tx *gorm.DB) error{
			exec(`
				INSERT INTO ledger_postings (
					id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
					role, source_type, withdrawal_id, created_by, effective_at, created_at)
				SELECT ?, hold.ledger_account_id, hold.blockchain_id, hold.chain_asset_id, 'debit',
				       hold.amount, 'principal', 'withdrawal_settlement', hold.withdrawal_id,
				       'reorg-flip-test', clock_timestamp(), clock_timestamp()
				  FROM withdrawal_reservations AS hold WHERE hold.withdrawal_id = ? AND hold.purpose = 'principal'`,
				postingID, f.withdrawalID),
			exec(`
				UPDATE withdrawal_reservations
				   SET status = 'consumed', settlement_posting_id = ?, release_reason_code = NULL,
				       released_by = NULL, updated_at = clock_timestamp()
				 WHERE withdrawal_id = ? AND purpose = 'principal'`, postingID, f.withdrawalID),
		}
	}
	failed := seedTronNetwork(t)
	settleTronPayout(t, &failed, 42, 420_000, false)
	err := tryAsRuntime(t, failed.db, consume(failed)...)
	testutil.RequireRefusal(t, err, "55000", "terminal withdrawal reservations are immutable",
		"consume the released hold of a failed payout no reorg took")

	f := seedTronNetwork(t)
	first := settleTronPayout(t, &f, 42, 420_000, false)
	f.rewind(t, first.Block)
	writeAsScanner(t, f.db, f.blockchainID, f.payoutAt(t, 70, 765_000, true))
	confirmPayout := exec(`
		UPDATE withdrawals
		   SET status = 'confirmed', failure_code = NULL, failure_message = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
	err = tryAsRuntime(t, f.db, append([]func(tx *gorm.DB) error{exec(confirmInPlace, f.transactionID)},
		consume(f)...)...)
	testutil.RequireRefusal(t, err, "55000", "terminal withdrawal reservations are immutable",
		"consume the released hold while the payout still reads failed")
	if err := tryAsRuntime(t, f.db, append([]func(tx *gorm.DB) error{exec(confirmInPlace, f.transactionID),
		confirmPayout}, consume(f)...)...); err != nil {
		t.Fatalf("the re-inclusion that succeeded could not consume the hold its failure released: %v", err)
	}
}

// A hold an abandoned attempt released stays released, whatever attempt then landed and settled.
func TestAHoldAnAbandonedAttemptReleasedIsNeverConsumed(t *testing.T) {
	t.Parallel()
	orphan := seedSettledSolanaLane(t, true, destinationRentLamports, 0)
	postingID := uuid.New()
	err := tryAsRuntime(t, orphan.db,
		exec(`
			INSERT INTO ledger_postings (
				id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
				role, source_type, withdrawal_id, created_by, effective_at, created_at)
			SELECT ?, hold.ledger_account_id, hold.blockchain_id, hold.chain_asset_id, 'debit',
			       hold.amount, 'rent', 'withdrawal_settlement', hold.withdrawal_id,
			       'reorg-flip-test', clock_timestamp(), clock_timestamp()
			  FROM withdrawal_reservations AS hold
			 WHERE hold.withdrawal_id = ? AND hold.purpose = 'account_rent' AND hold.status = 'released'`,
			postingID, orphan.withdrawalID),
		exec(`
			UPDATE withdrawal_reservations
			   SET status = 'consumed', settlement_posting_id = ?, release_reason_code = NULL,
			       released_by = NULL, updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND purpose = 'account_rent'`, postingID, orphan.withdrawalID))
	testutil.RequireRefusal(t, err, "55000", "terminal withdrawal reservations are immutable",
		"consume the rent an abandoned attempt of a confirmed payout released")
}

// Every orphan reversal of the case re-debited, as a same-outcome reappearance leaves it.
const redebitTheCase = `
	WITH redebit AS (
	    INSERT INTO ledger_postings (
	        id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
	        role, source_type, audit_event_id, reverses_posting_id, created_by, effective_at, created_at)
	    SELECT gen_random_uuid(), posting.ledger_account_id, posting.blockchain_id, posting.chain_asset_id,
	           'debit', posting.amount, 'reversal', 'reversal', reorg.audit_event_id, posting.id,
	           'reorg-flip-test', clock_timestamp(), clock_timestamp()
	      FROM outbound_canonical_reorg_cases AS reorg
	      JOIN outbound_canonical_reorg_posting_links AS link ON link.case_id = reorg.id AND link.role = 'orphan_reversal'
	      JOIN ledger_postings AS posting ON posting.id = link.posting_id
	     WHERE reorg.withdrawal_id = ? AND reorg.status <> 'resolved'
	    RETURNING id
	)
	INSERT INTO outbound_canonical_reorg_posting_links (case_id, posting_id, role, created_at)
	SELECT reorg.id, redebit.id, 'reappearance_redebit', clock_timestamp()
	  FROM redebit, outbound_canonical_reorg_cases AS reorg
	 WHERE reorg.withdrawal_id = ? AND reorg.status <> 'resolved'`

// A case over a settled payout resolves only once the payout carries the outcome its transaction confirmed with.
func TestASettledPayoutsCaseResolvesOnlyWithTheOutcomeItsTransactionCarries(t *testing.T) {
	t.Parallel()
	f := pendingOutcomeChange(t, false)
	reappear := exec(`
		UPDATE outbound_canonical_reorg_cases
		   SET status = 'reappeared', reappeared_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE withdrawal_id = ? AND status = 'open'`, f.withdrawalID)
	resolve := exec(`
		UPDATE outbound_canonical_reorg_cases
		   SET status = 'resolved', resolved_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE withdrawal_id = ? AND status = 'reappeared'`, f.withdrawalID)
	restore := exec(redebitTheCase, f.withdrawalID, f.withdrawalID)
	err := tryAsRuntime(t, f.db, exec(confirmInPlace, f.transactionID), reappear, restore, resolve)
	testutil.RequireRefusal(t, err, "23514",
		"a settled payout's reorg case resolves only once the payout carries its transaction's outcome",
		"resolve the case of a payout still confirmed after its transaction failed")
	if err := tryAsRuntime(t, f.db, exec(confirmInPlace, f.transactionID), reappear, restore,
		exec(failPayout, f.withdrawalID), resolve); err != nil {
		t.Fatalf("the case of a payout that took its failure could not resolve: %v", err)
	}
}

// Back as it settled, a settled payout's transaction ends its case by confirming: the door leaves that case alone.
func TestTheDoorLeavesASettledCaseWhoseTransactionCameBackAsItSettled(t *testing.T) {
	t.Parallel()
	f := pendingOutcomeChange(t, true)
	var caseID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM outbound_canonical_reorg_cases WHERE withdrawal_id = ?`, f.withdrawalID).
		Row().Scan(&caseID); err != nil {
		t.Fatal(err)
	}
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_, err = ops.SupersedeReorgCase(t.Context(), runtime, ops.SupersedeReorgCaseRequest{
			CaseID: caseID, Operator: "owner@example.test", Reason: "back on chain as it settled",
		})
	})
	testutil.RequireRefusal(t, err, "23514", "a settled payout's reorg case ends only when its transaction confirms again",
		"end the case of a settled payout whose transaction came back as it settled")
	if got := flippedPayout(t, f.db, f.withdrawalID); got != "confirmed/- cases=0/1 frozen=1 confirmed=1 failed=0" {
		t.Fatalf("a refused door left the payout %q", got)
	}
}

// By hand, a case whose transaction came back with the other outcome ends only once the payout's settlement stands
// again as it was: its standing reversals would otherwise outlive the case.
func TestAChangedOutcomesCaseEndsByHandOnlyWithItsSettlementRestored(t *testing.T) {
	t.Parallel()
	f := pendingOutcomeChange(t, false)
	audit := uuid.New()
	supersede := []func(tx *gorm.DB) error{
		exec(`
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
			VALUES (?, 'admin_user', 'owner@example.test', 'withdrawal.canonical_reorg_superseded', 'withdrawal', ?,
			        '{}'::jsonb, clock_timestamp())`, audit, f.withdrawalID.String()),
		exec(`
			UPDATE outbound_canonical_reorg_cases
			   SET status = 'resolved', resolved_at = clock_timestamp(), updated_at = clock_timestamp(),
			       superseded_reason_code = 'closed_by_operator'
			 WHERE withdrawal_id = ? AND status = 'open'`, f.withdrawalID),
	}
	err := tryAsRuntime(t, f.db, supersede...)
	testutil.RequireRefusal(t, err, "23514",
		"a settled payout's case ends by hand only once its reversed settlement is re-debited",
		"supersede a changed outcome's case with its reversals standing")

	restore := exec(`
		INSERT INTO ledger_postings (
		    id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
		    role, source_type, audit_event_id, reverses_posting_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), posting.ledger_account_id, posting.blockchain_id, posting.chain_asset_id,
		       'debit', posting.amount, 'reversal', 'reversal', ?, posting.id,
		       'reorg-flip-test', clock_timestamp(), clock_timestamp()
		  FROM outbound_canonical_reorg_cases AS reorg
		  JOIN outbound_canonical_reorg_posting_links AS link ON link.case_id = reorg.id AND link.role = 'orphan_reversal'
		  JOIN ledger_postings AS posting ON posting.id = link.posting_id
		 WHERE reorg.withdrawal_id = ? AND reorg.status = 'open'`, audit, f.withdrawalID)
	if err := tryAsRuntime(t, f.db, supersede[0], restore, supersede[1]); err != nil {
		t.Fatalf("a changed outcome's case with its settlement restored could not end by hand: %v", err)
	}
}
