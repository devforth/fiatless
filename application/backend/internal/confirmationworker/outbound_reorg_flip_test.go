package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The payout on one line: how it settled, whether a reorg has it off chain, what its merchant was told, and the
// incidents of its transaction.
func payoutState(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	var line string
	if err := db.Raw(`
		SELECT withdrawal.status || '/' || COALESCE(withdrawal.failure_code, '-') || ' off_chain=' || `+
		outbound.OffChain("withdrawal")+`
		    || ' confirmed=' || (SELECT count(*) FROM outbox_events AS event
		                          WHERE event.aggregate_id = withdrawal.id::text
		                            AND event.event_type = 'payout.confirmed')
		    || ' failed=' || (SELECT count(*) FROM outbox_events AS event
		                       WHERE event.aggregate_id = withdrawal.id::text AND event.event_type = 'payout.failed')
		    || ' incidents=' || COALESCE((
		           SELECT string_agg(incident.kind || ':' || trim_scale(incident.amount)::text, ',' ORDER BY incident.kind)
		             FROM treasury_incidents AS incident
		            WHERE incident.chain_transaction_id = withdrawal.chain_transaction_id), '-')
		  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?`, withdrawalID).Row().Scan(&line); err != nil {
		t.Fatal(err)
	}
	return line
}

// A payout that settled confirmed, through a reorg: its books stay as they settled, and only whether
// it is off chain changes.
func assertPayoutStands(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, offChain bool) {
	t.Helper()
	if got, want := payoutState(t, db, withdrawalID), fmt.Sprintf(
		"confirmed/- off_chain=%t confirmed=1 failed=0 incidents=-", offChain); got != want {
		t.Fatalf("the settled payout is %q, want %q", got, want)
	}
	var touched int64
	if err := db.Raw(`
		SELECT count(*) FROM ledger_postings AS reversal
		  JOIN ledger_postings AS settled ON settled.id = reversal.reverses_posting_id
		 WHERE settled.withdrawal_id = ?`, withdrawalID).
		Scan(&touched).Error; err != nil || touched != 0 {
		t.Fatalf("%d of the payout's postings are reversed (%v), want none", touched, err)
	}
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

// The payout's block goes, and the same bytes land at position, where they fared as succeeded says.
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

// A settled payout whose bytes a reorg put back with the other outcome keeps the one its merchant was told, and one
// incident names what it leaves unbooked; its fee follows the block that holds it now.
func TestASettledPayoutThatLandsOtherwiseKeepsItsOutcomeBesideAnIncident(t *testing.T) {
	t.Parallel()
	const confirmed = "confirmed/- off_chain=false confirmed=1 failed=0 incidents=confirmed_payout_failed:2.5"
	const failed = "failed/protocol_execution_failed off_chain=false confirmed=0 failed=1 " +
		"incidents=failed_payout_landed:-2.5"
	for _, test := range []struct {
		name             string
		first, again     int64
		succeeded        bool
		settled, charged string
		after            string
	}{
		{"succeeded, then failed", 420_000, 765_000, true, "2.92", "3.265", confirmed},
		{"succeeded for free, then failed", 0, 765_000, true, "2.5", "3.265", confirmed},
		{"failed, then succeeded", 420_000, 765_000, false, "0.42", "0.765", failed},
		{"failed, then succeeded for free", 420_000, 0, false, "0.42", "0", failed},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := seedTronNetwork(t)
			first := settleTronPayout(t, &f, 42, test.first, test.succeeded)
			seedTreasuryWalletOf(t, f.db, f.transactionID, "m/44h/195h/0h/0/0")
			if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.settled {
				t.Fatalf("premise: the settled payout charged %s, want %s", charged, test.settled)
			}
			holds := landedHolds(t, f.db, f.withdrawalID)

			again := f.reincludeAt(t, first.Block, 70, test.again, !test.succeeded)
			// getTransaction says what the bytes moved where they are now.
			if amounts := confirmedAmounts(t, f.db, f.transactionID); test.succeeded && amounts != "" {
				t.Fatalf("the failed landing's getTransaction amounts are %q, want none", amounts)
			}
			for round := range 2 {
				if got := payoutState(t, f.db, f.withdrawalID); got != test.after {
					t.Fatalf("landing %d: the payout is %q, want %q", round, got, test.after)
				}
				if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != test.charged {
					t.Fatalf("landing %d: the payout charges %s, want %s", round, charged, test.charged)
				}
				if now := landedHolds(t, f.db, f.withdrawalID); now != holds {
					t.Fatalf("landing %d: the payout's holds are %q, want them as settled, %q", round, now, holds)
				}
				if round == 0 {
					// Again, past 90 where the confirmation at 70 buried its checkpoint: one incident still.
					f.reincludeAt(t, again.Block, 120, test.again, !test.succeeded)
				}
			}
		})
	}
}

// The same, read by a history walk before the scanner: the landing's fee event is new, names the block the scanner holds
// and is charged.
func TestAWalkThatFirstReadsASettledPayoutsOtherLandingChargesItsFee(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	first := settleTronPayout(t, &f, 42, 420_000, true)
	seedTreasuryWalletOf(t, f.db, f.transactionID, "m/44h/195h/0h/0/0")
	f.rewind(t, first.Block)
	again := f.payoutAt(t, 70, 765_000, false)
	if err := writeAsWalk(t, f.db, f.blockchainID, again); err != nil {
		t.Fatal(err)
	}
	f.confirmAt(t, 70)
	const want = "confirmed/- off_chain=false confirmed=1 failed=0 incidents=confirmed_payout_failed:2.5"
	if got := payoutState(t, f.db, f.withdrawalID); got != want {
		t.Fatalf("the payout is %q, want %q", got, want)
	}
	if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != "3.265" {
		t.Fatalf("the payout charges %s, want 3.265", charged)
	}
	var landed, held int
	if err := f.db.Raw(`SELECT count(*), count(*) FILTER (WHERE block_id = ?) FROM chain_events
		WHERE chain_transaction_id = ? AND status <> 'orphaned'`, *again.Block.ID, f.transactionID).Row().
		Scan(&landed, &held); err != nil || landed == 0 || held != landed {
		t.Fatalf("%d of the landing's %d events name the block the scanner holds (%v)", held, landed, err)
	}
}

// Taken back again before it confirmed, the payout stays off chain, and its next landing brings it back.
func TestALandingReorgedOutBeforeItConfirmsLeavesThePayoutOffChain(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	first := settleTronPayout(t, &f, 42, 420_000, true)
	f.rewind(t, first.Block)
	assertPayoutStands(t, f.db, f.withdrawalID, true)
	again := f.payoutAt(t, 70, 765_000, false)
	writeAsScanner(t, f.db, f.blockchainID, again)
	assertPayoutStands(t, f.db, f.withdrawalID, false)
	f.rewind(t, again.Block)
	assertPayoutStands(t, f.db, f.withdrawalID, true)
	f.reincludeAt(t, again.Block, 120, 420_000, true)
	assertPayoutStands(t, f.db, f.withdrawalID, false)
	if charged := payoutCharged(t, f.db, f.withdrawalID, f.transactionID); charged != "2.92" {
		t.Fatalf("landed again as it settled the payout charges %s, want 2.92", charged)
	}
}

// Another attempt landed and failed, so the ledger has its fee in the settlement's place. A second reorg of the settled
// transaction charges nothing again, though the alert still counts the payout.
func TestASecondReorgBesideAFailedAttemptChargesNothingAgain(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	f.rewind(t, settleTronPayout(t, &f, 42, 420_000, true).Block)
	other := f
	other.txHash = strings.Repeat("0c", 32)
	testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO signed_transaction_intents
			SELECT (jsonb_populate_record(signed, jsonb_build_object('id', gen_random_uuid(), 'tx_hash', ?::text,
			           'signing_generation', 2, 'signed_transaction_sha256', sha256('another attempt')))).*
			  FROM signed_transaction_intents AS signed WHERE withdrawal_id = ?`, other.txHash, f.withdrawalID)
	})
	other.transactionID = writeAsScanner(t, f.db, f.blockchainID, other.payoutAt(t, 70, 300_000, false))
	other.confirmAt(t, 70)
	again := f.payoutAt(t, 200, 420_000, true)
	writeAsScanner(t, f.db, f.blockchainID, again)
	f.rewind(t, again.Block)
	if got := settledByRole(t, f.db, f.withdrawalID); got != "network_fee=0 principal=0" {
		t.Fatalf("the settlement charges %q, want nothing", got)
	}
	var counted bool
	if err := f.db.Raw(`SELECT `+outbound.Unpaid("payout")+` FROM withdrawals AS payout WHERE id = ?`,
		f.withdrawalID).Row().Scan(&counted); err != nil || !counted {
		t.Fatalf("the alert counts the unpaid payout: %t (%v), want true", counted, err)
	}
}

// Past the Tron lane: a payout whose own landing fared the other way keeps its settled principal on every family that
// settles through the shared path, and only its fee and rent follow the chain.
func TestAGenericLanePayoutThatLandsOtherwiseKeepsItsPrincipal(t *testing.T) {
	t.Parallel()
	for _, lane := range []struct {
		name              string
		settle            func(t *testing.T, succeeded bool) laneOrphan
		confirmed, failed string
		// What the native coin pays once it landed otherwise: the fee, and the rent where the landing succeeded.
		failedNative, succeededNative string
		amount                        string
	}{
		{"solana spl with account rent",
			func(t *testing.T, succeeded bool) laneOrphan {
				return settleSolanaLane(t, true, succeeded, destinationRentLamports)
			},
			"network_fee=0.000005 principal=2.5 rent=0", "network_fee=0.000005", "0.000005", "0.00204428", "2.5"},
		{"xrpl native",
			func(t *testing.T, succeeded bool) laneOrphan { return settleXRPLLane(t, false, succeeded) },
			"network_fee=0.000012 principal=12.5", "network_fee=0.000012", "12.500012", "0.000012", "12.5"},
	} {
		for _, succeeded := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/settled succeeded=%t", lane.name, succeeded), func(t *testing.T) {
				orphan := lane.settle(t, succeeded)
				seedTreasuryWalletOf(t, orphan.db, orphan.transactionID, "m/44h/0h")
				projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
				reinclude(t, orphan, true)

				state := "confirmed/- off_chain=false confirmed=1 failed=0 incidents=confirmed_payout_failed:" + lane.amount
				roles, native := lane.confirmed, lane.failedNative
				if !succeeded {
					state = "failed/protocol_execution_failed off_chain=false confirmed=0 failed=1 " +
						"incidents=failed_payout_landed:-" + lane.amount
					roles, native = lane.failed, lane.succeededNative
				}
				if got := payoutState(t, orphan.db, orphan.withdrawalID); got != state {
					t.Fatalf("the payout is %q, want %q", got, state)
				}
				if got := settledByRole(t, orphan.db, orphan.withdrawalID); got != roles {
					t.Fatalf("the settlement charges %q, want %q", got, roles)
				}
				if got := nativeCharged(t, orphan.db, orphan.withdrawalID); got != native {
					t.Fatalf("the native coin pays %s, want %s", got, native)
				}
			})
		}
	}
}

// Its transaction landing again decides nothing by itself: a settled payout's row stays as it is but for a confirmed
// one a person fails once its transaction is confirmed as failed.
func TestASettledPayoutIsFailedOnlyByAPersonAndOnlyWhereItDidNotPay(t *testing.T) {
	t.Parallel()
	failAs := func(code string, payoutID uuid.UUID, also string) func(tx *gorm.DB) error {
		return exec(`UPDATE withdrawals SET status = 'failed', failure_code = ?, failure_message = 'by hand',
			completed_at = clock_timestamp(), updated_at = clock_timestamp()`+also+` WHERE id = ?`, code, payoutID)
	}
	// As the door does it: what the payout paid is back in the ledger first.
	byHand := func(f tronReorgFixture, also string) func(tx *gorm.DB) error {
		return func(tx *gorm.DB) error {
			processor, err := NewProcessor(tx, "by-hand")
			if err != nil {
				return err
			}
			var landed models.ChainTransaction
			if err := tx.First(&landed, "id = ?", f.transactionID).Error; err != nil {
				return err
			}
			charges := []settledCharge{settledPrincipal}
			if landed.State == models.ChainTransactionStateReverted {
				charges = append(charges, settledFee)
			}
			for _, charge := range charges {
				if err := processor.followCharge(tx, &landed, f.withdrawalID, charge, ledger.ExactAmount{},
					time.Now()); err != nil {
					return err
				}
			}
			return failAs(ops.OperatorFailedCode, f.withdrawalID, also)(tx)
		}
	}
	flipped, same := pendingLanding(t, false), pendingLanding(t, true)
	standing, taken, failed := seedTronNetwork(t), seedTronNetwork(t), seedTronNetwork(t)
	settleTronPayout(t, &standing, 42, 420_000, true)
	taken.rewind(t, settleTronPayout(t, &taken, 42, 420_000, true).Block)
	first := settleTronPayout(t, &failed, 42, 420_000, false)
	failed.reincludeAt(t, first.Block, 70, 420_000, true)

	for _, test := range []struct {
		name  string
		f     tronReorgFixture
		steps []func(tx *gorm.DB) error
	}{
		{"while its transaction stands as it settled", standing, []func(tx *gorm.DB) error{byHand(standing, "")}},
		{"while a reorg has its transaction and nothing proves it dead", taken, []func(tx *gorm.DB) error{byHand(taken, "")}},
		{"before its transaction confirms again", flipped, []func(tx *gorm.DB) error{byHand(flipped, "")}},
		{"where its transaction confirmed with the same outcome", same, []func(tx *gorm.DB) error{
			exec(confirmInPlace, same.transactionID), byHand(same, "")}},
		{"with its hash changed too", flipped, []func(tx *gorm.DB) error{
			exec(confirmInPlace, flipped.transactionID),
			byHand(flipped, ", tx_hash = tx_hash || '0'")}},
		{"as failed by the chain", flipped, []func(tx *gorm.DB) error{
			exec(confirmInPlace, flipped.transactionID),
			failAs("protocol_execution_failed", flipped.withdrawalID, "")}},
		{"in its completion time alone", flipped, []func(tx *gorm.DB) error{
			exec(confirmInPlace, flipped.transactionID),
			exec(`UPDATE withdrawals SET completed_at = clock_timestamp(), updated_at = clock_timestamp() WHERE id = ?`,
				flipped.withdrawalID)}},
		{"from failed to confirmed", failed, []func(tx *gorm.DB) error{exec(`
			UPDATE withdrawals SET status = 'confirmed', failure_code = NULL, failure_message = NULL,
			       updated_at = clock_timestamp() WHERE id = ?`, failed.withdrawalID)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := tryAsRuntime(t, test.f.db, test.steps...)
			testutil.RequireRefusal(t, err, "55000", "terminal withdrawal is immutable", "change a settled payout "+test.name)
		})
	}
	t.Run("once its transaction confirmed again as failed", func(t *testing.T) {
		if err := tryAsRuntime(t, flipped.db, exec(confirmInPlace, flipped.transactionID),
			byHand(flipped, "")); err != nil {
			t.Fatalf("a person could not fail a payout whose transaction failed on landing again: %v", err)
		}
	})

	// A hold a failed payout released stays released, though its transaction then paid.
	postingID := uuid.New()
	err := tryAsRuntime(t, failed.db, consumeReleasedHold(postingID, failed.withdrawalID, "principal", "principal")...)
	testutil.RequireRefusal(t, err, "55000", "terminal withdrawal reservations are immutable",
		"consume the released hold of a failed payout that landed")
}

// A Tron payout settled as succeeded, reorged out and written again as detected: with sameOutcome it succeeded there
// too, otherwise it failed.
func pendingLanding(t *testing.T, sameOutcome bool) tronReorgFixture {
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

// Consumes the payout's released hold of purpose, as a settlement of role would.
func consumeReleasedHold(postingID, withdrawalID uuid.UUID, purpose, role string) []func(tx *gorm.DB) error {
	return []func(tx *gorm.DB) error{
		exec(`
			INSERT INTO ledger_postings (
				id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
				role, source_type, withdrawal_id, created_by, effective_at, created_at)
			SELECT ?, hold.ledger_account_id, hold.blockchain_id, hold.chain_asset_id, 'debit',
			       hold.amount, ?, 'withdrawal_settlement', hold.withdrawal_id,
			       'released-hold-test', clock_timestamp(), clock_timestamp()
			  FROM withdrawal_reservations AS hold
			 WHERE hold.withdrawal_id = ? AND hold.purpose = ? AND hold.status = 'released'`,
			postingID, role, withdrawalID, purpose),
		exec(`
			UPDATE withdrawal_reservations
			   SET status = 'consumed', settlement_posting_id = ?, release_reason_code = NULL,
			       released_by = NULL, updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND purpose = ?`, postingID, withdrawalID, purpose),
	}
}

// A hold an abandoned attempt released stays released, whatever attempt then landed and settled.
func TestAHoldAnAbandonedAttemptReleasedIsNeverConsumed(t *testing.T) {
	t.Parallel()
	orphan := seedSettledSolanaLane(t, true, destinationRentLamports, 0)
	err := tryAsRuntime(t, orphan.db, consumeReleasedHold(uuid.New(), orphan.withdrawalID, "account_rent", "rent")...)
	testutil.RequireRefusal(t, err, "55000", "terminal withdrawal reservations are immutable",
		"consume the rent an abandoned attempt of a confirmed payout released")
}
