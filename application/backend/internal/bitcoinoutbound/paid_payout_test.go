package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const paidElsewhere = "7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c"

// Signs the payout over coins and hands it to a node, which takes it: a broadcast payout holding its coins.
func (f *outboundFixture) broadcastSigned(t *testing.T, coins ...string) {
	t.Helper()
	for index, coin := range coins {
		f.fund(t, coin, 0, int64(900_000/len(coins))-int64(index))
	}
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("sign the payout: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, []byte) (SendOutcome, string, error) { return SendAccepted, "node-1", nil }); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
}

// A confirmed spend of treasury coins that pays the payout's destination its amount, as the scanner and the UTXO
// ingester record one: the payout's version altered in flight, or the payout made by hand.
func (f *outboundFixture) paidBy(t *testing.T, txid string, inputs []consolidationCoin, change int64) uuid.UUID {
	t.Helper()
	outputs := []treasuryOutput{{address: f.destination(t), sats: 500_000}}
	if change > 0 {
		outputs = append(outputs, treasuryOutput{address: f.treasury, sats: change})
	}
	return f.paidWith(t, txid, inputs, outputs)
}

func (f *outboundFixture) destination(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, f.withdrawalID)
}

func (f *outboundFixture) paidWith(
	t *testing.T, txid string, inputs []consolidationCoin, outputs []treasuryOutput,
) uuid.UUID {
	t.Helper()
	spend := f.confirmedSpend(t, txid, inputs, outputs)
	if got := f.scalar(t, `SELECT COALESCE(public.bitcoin_payout_coin_spender(?, ?, TRUE), '-')`, f.withdrawalID,
		f.blockchainID); got != txid {
		t.Fatalf("the payout reads paid by %s, want %s", got, txid)
	}
	return spend
}

func (f *outboundFixture) confirmedSpend(
	t *testing.T, txid string, inputs []consolidationCoin, outputs []treasuryOutput,
) uuid.UUID {
	t.Helper()
	spend := f.landSpend(t, txid, inputs, outputs)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99
		 WHERE blockchain_id = ? AND next_position < 100`, f.blockchainID)
	f.drainConfirmations(t)
	f.ingest(t)
	return spend
}

func (f *outboundFixture) settleSpent(t *testing.T) (ops.PaidPayout, error) {
	t.Helper()
	return opstest.PaidBy(t, f.db, f.withdrawalID, paidElsewhere)
}

// status/tx_hash/holds by reason/the confirmed event's tx_hash
func (f *outboundFixture) settledOn(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT w.status || '/' || w.tx_hash || '/' ||
		       (SELECT string_agg(status || ':' || COALESCE(release_reason_code, '-'), ',' ORDER BY purpose)
		          FROM withdrawal_reservations WHERE withdrawal_id = w.id) || '/' ||
		       COALESCE((SELECT payload ->> 'tx_hash' FROM outbox_events
		                  WHERE aggregate_id = w.id::text AND event_type = 'payout.confirmed'), '-')
		  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID)
}

// What the ledger has for payouts: its posted balance less every active hold.
func (f *outboundFixture) available(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT trim_scale((SELECT sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)
		                     FROM ledger_postings WHERE chain_asset_id = ?)
		                - (SELECT COALESCE(sum(amount), 0) FROM withdrawal_reservations
		                    WHERE chain_asset_id = ? AND status = 'active'))::text`, f.assetID, f.assetID)
}

// BTCPAYOUT-AF1: a spend that is none of the payout's versions pays its destination the amount. Settlement takes only
// its own txids, so nothing ended it, and the treasury branch's debit sat beside both holds. "This transaction paid it"
// confirms the payout on it and counts its treasury movement once.
func TestAPayoutAnotherTransactionPaidIsConfirmedOnItAndCountedOnce(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.openTreasuryBranch(t)
	coin := nonPalindromicTxID
	f.broadcastSigned(t, coin)
	spend := f.paidBy(t, paidElsewhere, []consolidationCoin{{outpoint: coin + ":0", address: f.treasury, sats: 900_000}},
		398_000)
	if got := f.branchPostings(t, spend); got != "2" {
		t.Fatalf("premise: the branch posted %s of the spend's treasury effects, want its input and change", got)
	}
	if got := f.available(t); got != "0.9899644" {
		t.Fatalf("premise: available is %s, want the debit and both holds counted against it", got)
	}
	ctx := context.Background()
	if err := f.store.SettleNext(ctx, "settler"); !errors.Is(err, ErrUnrecognisedSpend) {
		t.Fatalf("settlement = %v, want the spend it did not sign refused", err)
	}
	_, err := f.failSpent(t)
	var refusal *ops.DoorRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.FailPayoutPaidByItsCoins {
		t.Fatalf("failed = %v, want %s: a paid payout is never failed", err, ops.FailPayoutPaidByItsCoins)
	}

	testutil.RequireRefusal(t, f.db.Exec(`UPDATE withdrawals SET status = 'failed', failure_code = 'attempts_exhausted',
		failure_message = 'x', completed_at = clock_timestamp(), next_attempt_at = NULL WHERE id = ?`, f.withdrawalID).Error,
		"23514", "failed_payout_can_land_no_more", "a payout its coins' spender paid written as failed")

	if paid, err := f.settleSpent(t); err != nil || paid.TxHash != paidElsewhere || paid.PostedEffects != 0 ||
		paid.ReleasedHolds != 2 {
		t.Fatalf("the door = %+v, %v; want nothing posted and both holds back", paid, err)
	}
	want := "confirmed/" + paidElsewhere + "/released:paid_by_another_transaction,released:paid_by_another_transaction/" +
		paidElsewhere
	if got := f.settledOn(t); got != want {
		t.Fatalf("the payout is\n%s\nwant\n%s", got, want)
	}
	if got := f.available(t); got != "0.99498" {
		t.Fatalf("available is %s, want the ledger's 0.99498: the spend counted once", got)
	}
	// The link keeps the branch off it; a second door finds the payout settled.
	f.drainConfirmations(t)
	if got := f.branchPostings(t, spend) + "/" + f.ledgerBalance(t); got != "2/0.99498" {
		t.Fatalf("after the confirmation lanes ran again: %s, want 2/0.99498", got)
	}
	if _, err := f.settleSpent(t); !errors.As(err, &refusal) || refusal.Code != ops.PayoutEnded {
		t.Fatalf("a second settlement = %v, want %s", err, ops.PayoutEnded)
	}
	if got := f.scalar(t, `SELECT count(*)::text FROM audit_events WHERE target_id = ? AND
		 action = 'withdrawal.confirmed_on_the_transaction_that_paid_it' AND actor_id = 'owner@example.test'`,
		f.withdrawalID.String()); got != "1" {
		t.Fatalf("%s audit rows, want one under the operator's name", got)
	}
}

// Without the treasury branch (a legacy address, whose versions a third party can alter) nothing posted the spend:
// the door posts its treasury movement as the branch would, once.
func TestTheSpentCoinsDoorPostsAPayingSpendTheLedgerHasNotCounted(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	coin := nonPalindromicTxID
	f.broadcastSigned(t, coin)
	spend := f.paidBy(t, paidElsewhere, []consolidationCoin{{outpoint: coin + ":0", address: f.treasury, sats: 900_000}},
		398_000)
	if got := f.branchPostings(t, spend); got != "0" {
		t.Fatalf("premise: %s of the spend's treasury effects are posted, want none", got)
	}
	settled, err := f.settleSpent(t)
	if err != nil || settled.PostedEffects != 2 || settled.ReleasedHolds != 2 || settled.TxHash != paidElsewhere {
		t.Fatalf("door = %+v, %v; want the spend's input and change posted and both holds back", settled, err)
	}
	if got := f.branchPostings(t, spend) + "/" + f.ledgerBalance(t) + "/" + f.available(t); got != "2/0.99498/0.99498" {
		t.Fatalf("after the door: %s, want 2/0.99498/0.99498", got)
	}
	// The branch opening now finds the spend linked to its payout and posts nothing again.
	f.openTreasuryBranch(t)
	if got := f.branchPostings(t, spend) + "/" + f.ledgerBalance(t); got != "2/0.99498" {
		t.Fatalf("once the branch opened: %s, want 2/0.99498", got)
	}
}

// Included again in a new canonical block, as the scanner writes a transaction a reorg took back.
func (f *outboundFixture) landAgain(t *testing.T, transactionID uuid.UUID) {
	t.Helper()
	f.spends++
	position, blockID := 60+f.spends, uuid.New()
	blockHash := strings.Repeat("e", 62) + fmt.Sprintf("%02x", 10+f.spends)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
		blockID, f.blockchainID, position, blockHash, strings.Repeat("f", 64))
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET inclusion_block_id = ?, inclusion_position = ?, inclusion_block_hash = ?, state = 'detected',
		       processed_position = NULL, scanner_stale = false, confirmed_at = NULL, reverted_at = NULL,
		       required_position = ? + required_confirmation_count - 1, updated_at = clock_timestamp()
		 WHERE id = ?`, blockID, position, blockHash, position, transactionID)
	mustExec(t, f.db, `
		UPDATE chain_events
		   SET block_id = ?, block_position = ?, block_hash = ?, status = 'canonical', updated_at = clock_timestamp()
		 WHERE chain_transaction_id = ?`, blockID, position, blockHash, transactionID)
}

// The transaction that paid the payout goes with its block and lands again, twice: each landing debits the treasury
// again, for a payout that never signed too.
func TestAPayingSpendIsCountedAgainEachTimeItLandsAgain(t *testing.T) {
	t.Parallel()
	for name, branchOpen := range map[string]bool{"signed": false, "never signed": false, "never signed, branch open": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			if branchOpen {
				f.openTreasuryBranch(t)
			}
			if name == "signed" {
				f.broadcastSigned(t, nonPalindromicTxID)
			} else {
				f.fund(t, nonPalindromicTxID, 0, 900_000)
			}
			spend := f.confirmedSpend(t, paidElsewhere,
				[]consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury, sats: 900_000}},
				[]treasuryOutput{{address: f.destination(t), sats: 500_000}, {address: f.treasury, sats: 398_000}})
			if _, err := f.settleSpent(t); err != nil {
				t.Fatalf("confirm the payout on the transaction that paid it: %v", err)
			}
			if !branchOpen {
				f.openTreasuryBranch(t)
			}
			balances := []string{f.ledgerBalance(t)}
			for range 2 {
				if err := f.rewind(t, spend); err != nil {
					t.Fatalf("take the transaction's block back: %v", err)
				}
				balances = append(balances, f.ledgerBalance(t))
				f.landAgain(t, spend)
				f.drainConfirmations(t)
				balances = append(balances, f.ledgerBalance(t))
			}
			if got, want := strings.Join(balances, ", "), "0.99498, 1, 0.99498, 1, 0.99498"; got != want {
				t.Fatalf("the ledger read %s, want %s", got, want)
			}
		})
	}
}

// A Count read the treasury at or above the spend: its movement is in the pin, and the door posts none of it. A Count
// from before the spend, of a block a reorg took since, never saw it.
func TestTheSpentCoinsDoorPostsNothingACountCounted(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{"a Count that saw it": "0/1", "a Count of a block a reorg took": "2/0.99498"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			doorAfterACount(t, want != "0/1", want)
		})
	}
}

func doorAfterACount(t *testing.T, replaced bool, want string) {
	f := newOutboundFixture(t)
	coin := nonPalindromicTxID
	f.broadcastSigned(t, coin)
	spend := f.paidBy(t, paidElsewhere, []consolidationCoin{{outpoint: coin + ":0", address: f.treasury, sats: 900_000}},
		398_000)
	audit := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.test', 'treasury.count', 'chain_asset', ?, clock_timestamp())`,
		audit, f.assetID.String())
	mustExec(t, f.db, `
		INSERT INTO treasury_counts (
			blockchain_id, chain_asset_id, position, block_hash, custody_balance, counted, gap, console_audit_event_id,
			reason, created_by, created_at)
		SELECT ?, ?, inclusion_position, CASE WHEN ? THEN repeat('ab', 32) ELSE inclusion_block_hash END, 0, 0, 0, ?,
		       'counted', 'owner@example.test', CASE WHEN ? THEN created_at - interval '1 minute' ELSE clock_timestamp() END
		  FROM chain_transactions WHERE id = ?`, f.blockchainID, f.assetID, replaced, audit, replaced, spend)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		SELECT gen_random_uuid(), blockchain_id, inclusion_position, repeat('ab', 32), repeat('77', 32), now(), 'orphaned'
		  FROM chain_transactions WHERE id = ?`, spend)
	if _, err := f.settleSpent(t); err != nil {
		t.Fatalf("the door: %v", err)
	}
	if got := f.branchPostings(t, spend) + "/" + f.ledgerBalance(t); got != want {
		t.Fatalf("after the door: %s, want %s", got, want)
	}
}

// Paid by hand with one of two held coins while the payout waited between sends: it parks at once, the door
// broadcasts and confirms it on that payment, and the other coin goes back.
func TestAQueuedPayoutPaidByHandWithOneOfItsCoinsSettles(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	first, second := nonPalindromicTxID, strings.Repeat("7d", 32)
	f.fund(t, first, 0, 300_000)
	f.fund(t, second, 0, 299_999)
	f.signAndLoseTheAnswer(t)
	if got := f.scalar(t, `SELECT status || '/' || (SELECT count(*) FROM bitcoin_utxos WHERE status = 'reserved')
		 FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "queued/2" {
		t.Fatalf("premise: the payout is %s, want queued holding both coins", got)
	}
	other := strings.Repeat("d4", 32)
	f.fund(t, other, 1, 400_000)
	spend := f.paidBy(t, paidElsewhere, []consolidationCoin{
		{outpoint: first + ":0", address: f.treasury, sats: 300_000},
		{outpoint: other + ":1", address: f.treasury, sats: 400_000},
	}, 198_000)
	if _, err := f.store.ParkUnresolvableSigning(context.Background(), []uuid.UUID{f.blockchainID},
		"bitcoin-gate"); err != nil {
		t.Fatalf("park a payout another transaction paid: %v", err)
	}
	if got := f.scalar(t, `SELECT attention_reason_code FROM outbound_reconciliation_cases WHERE withdrawal_id = ?`,
		f.withdrawalID); got != codeSignedCoinsSpentElsewhere {
		t.Fatalf("parked as %s, want %s", got, codeSignedCoinsSpentElsewhere)
	}
	settled, err := f.settleSpent(t)
	if err != nil || settled.PostedEffects != 3 {
		t.Fatalf("door = %+v, %v; want the spend's three movements posted",
			settled, err)
	}
	if got := f.settledOn(t); got != "confirmed/"+paidElsewhere+
		"/released:paid_by_another_transaction,released:paid_by_another_transaction/"+paidElsewhere {
		t.Fatalf("the payout is %s", got)
	}
	if got := f.scalar(t, `
		SELECT (SELECT string_agg(txid || ':' || status, ',' ORDER BY txid) FROM bitcoin_utxos
		         WHERE txid IN (?, ?)) || '/' ||
		       (SELECT status || ':' || release_reason_code FROM bitcoin_utxo_reservations WHERE withdrawal_id = ?) || '/' ||
		       (SELECT string_agg(event_type, ',' ORDER BY event_type) FROM outbox_events
		         WHERE aggregate_id = ?::text AND event_type IN ('payout.broadcast', 'payout.confirmed')) || '/' ||
		       (SELECT status || ':' || resolution_code FROM outbound_reconciliation_cases WHERE withdrawal_id = ?)`,
		first, second, f.withdrawalID, f.withdrawalID, f.withdrawalID); got != first+":spent,"+second+
		":available/released:paid_by_another_transaction/payout.broadcast,payout.confirmed/"+
		"cancelled:paid_by_another_transaction" {
		t.Fatalf("after the door: %s", got)
	}
	if got := f.ledgerBalance(t) + "/" + f.available(t); got != "0.99498/0.99498" {
		t.Fatalf("ledger/available = %s, want 1 - 0.007 + 0.00198 posted once and nothing held", got)
	}
	_ = spend
}

// The door refuses a hash the chain has not confirmed, a transaction that paid someone else, and the payout's own.
func TestTheSettlingDoorRefusesWithoutAPayingSpend(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	coin := nonPalindromicTxID
	f.broadcastSigned(t, coin)
	_, err := f.settleSpent(t)
	opstest.RequireRefusal(t, err, ops.PaidByNotConfirmed, "nothing spent")
	f.observeSpend(t, foreignSpend, []string{coin + ":0"})
	_, err = opstest.PaidBy(t, f.db, f.withdrawalID, foreignSpend)
	opstest.RequireRefusal(t, err, ops.PaidByNotThis, "a spend that paid someone else")
	if got := f.scalar(t, `SELECT status || '/' || (SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = w.id AND status = 'active') FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID); got !=
		"broadcast/2" {
		t.Fatalf("the refused door left the payout %s, want broadcast/2", got)
	}

	own := newOutboundFixture(t)
	own.broadcastSigned(t, coin)
	ownTxID := own.scalar(t, `SELECT txid FROM bitcoin_transaction_intents WHERE withdrawal_id = ?`, own.withdrawalID)
	own.observeSpend(t, ownTxID, []string{coin + ":0"})
	_, err = opstest.PaidBy(t, own.db, own.withdrawalID, ownTxID)
	opstest.RequireRefusal(t, err, ops.PaidByOwnSend, "the payout's own landed version")
	if err := own.store.SettleNext(context.Background(), "settler"); err != nil {
		t.Fatalf("settlement of its own landed version: %v", err)
	}

	// Someone else's money reached the destination and the treasury: nothing left the treasury for this payout.
	foreign := newOutboundFixture(t)
	foreign.confirmedSpend(t, foreignSpend, []consolidationCoin{{outpoint: coin + ":0", address: foreign.destination(t),
		sats: 600_000}}, []treasuryOutput{{address: foreign.destination(t), sats: 500_000},
		{address: foreign.treasury, sats: 90_000}})
	_, err = opstest.PaidBy(t, foreign.db, foreign.withdrawalID, foreignSpend)
	opstest.RequireRefusal(t, err, ops.PaidByNotThis, "a transaction that spent none of the treasury's coins")
}

// A spend whose outcome nobody recorded has no movement to read: it counts as one that did not pay the payout.
func TestASpendWithNoMovementToReadDidNotPayThePayout(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.broadcastSigned(t, nonPalindromicTxID)
	f.observeSpend(t, foreignSpend, []string{nonPalindromicTxID + ":0"})
	testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE chain_transactions SET succeeded = NULL WHERE tx_hash = ?`, foreignSpend)
	})
	if got := f.scalar(t, `SELECT COALESCE(public.withdrawal_transfer_movement(?, id), '-') FROM chain_transactions
		 WHERE tx_hash = ?`, f.withdrawalID, foreignSpend); got != "-" {
		t.Fatalf("premise: the spend's movement reads %s, want none", got)
	}
	_, err := opstest.PaidBy(t, f.db, f.withdrawalID, foreignSpend)
	opstest.RequireRefusal(t, err, ops.PaidByNotThis, "a spend with no movement")
	if failed, err := opstest.Fail(t, f.db, f.withdrawalID); err != nil || failed.ReleasedHolds != 2 {
		t.Fatalf("failed = %+v, %v; want both holds back for the spend", failed, err)
	}
}

// The runtime's own release of the payout's holds under the code is refused.
func (f *outboundFixture) requireHoldsKept(t *testing.T, code, refused string) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		testutil.RequireRefusal(t, runtime.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'released', release_reason_code = ?, released_by = 'operator@example.test',
			       terminal_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND status = 'active'`, code, f.withdrawalID).Error, "55000", refused, code)
	})
}

// The schema's own fences: a hold goes back as paid only once its payout is confirmed on the paying spend, never as
// failed beside one, and a queued payout follows no other transaction onto the chain.
func TestTheSchemaConfirmsAPayoutOnlyOnTheSpendThatPaidIt(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	coin := nonPalindromicTxID
	f.broadcastSigned(t, coin)
	f.paidBy(t, paidElsewhere, []consolidationCoin{{outpoint: coin + ":0", address: f.treasury, sats: 900_000}}, 398_000)
	for code, refused := range map[string]string{
		ops.PaidPayoutCode:     "a payout hold is released as paid by another transaction only once the payout is confirmed",
		ops.OperatorFailedCode: "no transaction that spent its coins paid it",
	} {
		f.requireHoldsKept(t, code, refused)
	}
	// Following the paying spend, not yet confirmed on it.
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE withdrawals SET status = 'confirming', chain_transaction_id = (
			SELECT id FROM chain_transactions WHERE tx_hash = ?) WHERE id = ?`, paidElsewhere, f.withdrawalID)
	})
	f.requireHoldsKept(t, ops.PaidPayoutCode, "only once the payout is confirmed")

	// One coin went to a spend that paid someone else and the other to one that paid the destination: never failed.
	both := newOutboundFixture(t)
	second := strings.Repeat("7d", 32)
	both.broadcastSigned(t, coin, second)
	// The second coin was made above the block that spent the first.
	both.spends = 5
	both.recordSpend(t, second, nil)
	testutil.WithTriggersDisabled(t, both.db, "bitcoin_utxos", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE bitcoin_utxos SET chain_transaction_id = (
			SELECT id FROM chain_transactions WHERE tx_hash = txid) WHERE txid = ?`, second)
	})
	both.spends = 0
	both.observeSpend(t, foreignSpend, []string{coin + ":0"})
	both.spends = 6
	both.paidBy(t, paidElsewhere, []consolidationCoin{{outpoint: second + ":0", address: both.treasury,
		sats: 449_999}}, 0)
	if got := both.scalar(t, `SELECT concat(bitcoin_payout_coin_spender(id, blockchain_id, FALSE), '/',
		bitcoin_payout_coin_spender(id, blockchain_id, TRUE)) FROM withdrawals WHERE id = ?`, both.withdrawalID); got !=
		foreignSpend+"/"+paidElsewhere {
		t.Fatalf("the coins read spent by/paid by %s", got)
	}
	both.requireHoldsKept(t, ops.OperatorFailedCode, "no transaction that spent its coins paid it")
	var refusal *ops.DoorRefusal
	if _, err := both.failSpent(t); !errors.As(err, &refusal) || refusal.Code != ops.FailPayoutPaidByItsCoins {
		t.Fatalf("failed beside a paying spend = %v, want %s", err, ops.FailPayoutPaidByItsCoins)
	}

	queued := newOutboundFixture(t)
	queued.fund(t, coin, 0, 900_000)
	queued.signAndLoseTheAnswer(t)
	queued.paidBy(t, paidElsewhere, []consolidationCoin{{outpoint: coin + ":0", address: queued.treasury,
		sats: 900_000}}, 398_000)
	err := queued.db.Exec(`
		UPDATE withdrawals SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
		       next_attempt_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ?`, foreignSpend, queued.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "invalid withdrawal status transition queued -> broadcast")

	// With no paying spend the arm is false, not NULL: a NULL would admit every queued -> broadcast, on any hash.
	unpaid := newOutboundFixture(t)
	unpaid.fund(t, coin, 0, 900_000)
	unpaid.signAndLoseTheAnswer(t)
	err = unpaid.db.Exec(`
		UPDATE withdrawals SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
		       next_attempt_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ?`, foreignSpend, unpaid.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "invalid withdrawal status transition queued -> broadcast")
}

// An equal payment by hand from another coin leaves the payout's own version alive: no statement ends the payout on it
// or frees what it holds.
func TestTheSchemaEndsNoPayoutOnAPaymentWhileItsOwnVersionMayLand(t *testing.T) {
	t.Parallel()
	pay := func(f *outboundFixture) uuid.UUID {
		t.Helper()
		other := strings.Repeat("7d", 32)
		f.fund(t, other, 0, 900_000)
		payment := f.confirmedSpend(t, paidElsewhere, []consolidationCoin{{outpoint: other + ":0", address: f.treasury,
			sats: 900_000}}, []treasuryOutput{{address: f.destination(t), sats: 500_000}})
		if got := f.scalar(t, `SELECT payout_is_paid_by(?, ?) || '/' || payout_can_land_no_more(?)`, f.withdrawalID,
			payment, f.withdrawalID); got != "true/false" {
			t.Fatalf("premise: paid by the payment/dead = %s, want true/false", got)
		}
		return payment
	}
	queued := newOutboundFixture(t)
	queued.fund(t, nonPalindromicTxID, 0, 900_000)
	queued.signAndLoseTheAnswer(t)
	pay(queued)
	assertPostgresRefusal(t, queued.db.Exec(`UPDATE withdrawals SET status = 'broadcast', tx_hash = ?,
		broadcast_at = clock_timestamp(), next_attempt_at = NULL, updated_at = clock_timestamp() WHERE id = ?`,
		paidElsewhere, queued.withdrawalID).Error, "23514", "invalid withdrawal status transition queued -> broadcast")

	sent := newOutboundFixture(t)
	sent.broadcastSigned(t, nonPalindromicTxID)
	payment := pay(sent)
	mustExec(t, sent.db, `INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
		VALUES (?, ?, 'withdrawal')`, payment, sent.blockchainID)
	end := func(release bool) error {
		return sent.db.Transaction(func(tx *gorm.DB) error {
			mustExec(t, tx, `UPDATE withdrawals SET status = 'confirmed', chain_transaction_id = ?, tx_hash = ?,
				completed_at = clock_timestamp(), updated_at = clock_timestamp() WHERE id = ?`, payment, paidElsewhere,
				sent.withdrawalID)
			if !release {
				return nil
			}
			_, err := outbound.ReleaseHolds(tx, sent.withdrawalID, "operator@example.test", ops.PaidPayoutCode)
			return err
		})
	}
	testutil.RequireRefusal(t, end(false), "23514", "payout_ends_on_its_own_transaction", "confirm it on the payment")
	testutil.RequireRefusal(t, end(true), "55000", "nothing it signed can land", "free its holds")
}

// One payment by hand spends the coins of two equal payouts: it ends as paid as many of them as it has outputs of their
// amount, and the other one ends as not paid.
func TestOnePaymentSettlesOneEqualPayoutForEachOfItsOutputs(t *testing.T) {
	t.Parallel()
	for outputs, want := range map[int]string{1: "confirmed,failed/1", 2: "confirmed,confirmed/2"} {
		t.Run(fmt.Sprint(outputs), func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			f.openTreasuryBranch(t)
			coin1, coin2 := nonPalindromicTxID, strings.Repeat("7d", 32)
			first := f.withdrawalID
			f.broadcastSigned(t, coin1)
			second := f.seedWithdrawal(t, "0.005")
			f.withdrawalID = second
			f.broadcastSigned(t, coin2)
			paid := []treasuryOutput{{address: f.treasury, sats: 1_798_000 - int64(outputs)*500_000}}
			for range outputs {
				paid = append(paid, treasuryOutput{address: f.destination(t), sats: 500_000})
			}
			f.paidWith(t, paidElsewhere, []consolidationCoin{
				{outpoint: coin1 + ":0", address: f.treasury, sats: 900_000},
				{outpoint: coin2 + ":0", address: f.treasury, sats: 900_000}}, paid)

			f.withdrawalID = first
			if _, err := f.settleSpent(t); err != nil {
				t.Fatalf("the first payout, paid: %v", err)
			}
			f.withdrawalID = second
			_, settleErr := f.settleSpent(t)
			_, failErr := f.failSpent(t)
			var refusal *ops.DoorRefusal
			if outputs == 1 && (!errors.As(settleErr, &refusal) || refusal.Code != ops.PaidByNotThis || failErr != nil) {
				t.Fatalf("the second payout, not paid: settled %v, failed %v; want only the failure to pass", settleErr, failErr)
			}
			if outputs == 2 && (settleErr != nil || !errors.As(failErr, &refusal)) {
				t.Fatalf("the second payout, paid too: settled %v, failed %v; want only the settlement to pass", settleErr, failErr)
			}
			if got := f.scalar(t, `SELECT string_agg(status, ',' ORDER BY status) || '/' ||
				(SELECT count(*) FROM outbox_events WHERE event_type = 'payout.confirmed' AND aggregate_id IN (?::text, ?::text))
				FROM withdrawals WHERE id IN (?, ?)`, first, second, first, second); got != want {
				t.Fatalf("payouts/payout.confirmed events = %s, want %s", got, want)
			}
			if got := f.available(t) + "/" + f.ledgerBalance(t); got != map[int]string{1: "0.99498/0.99498",
				2: "0.98998/0.98998"}[outputs] {
				t.Fatalf("available/ledger = %s, want the one transaction counted once and nothing held", got)
			}
		})
	}
}

// One payment by hand pays two payouts of other terms, and ends the first: the second waits for a person, whom nobody
// asked yet, while a new payout equal to the first, which nothing paid, is sent.
func TestAPaymentOfTwoPayoutsHoldsTheSecondOnceTheFirstIsSettled(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.openTreasuryBranch(t)
	first := f.withdrawalID
	f.broadcastSigned(t, nonPalindromicTxID)
	elsewhere, _ := taprootAddress(t, testKey(8))
	second := f.seedWithdrawalTo(t, "0.003", elsewhere)
	f.paidWith(t, paidElsewhere, []consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury, sats: 900_000}},
		[]treasuryOutput{{address: f.destination(t), sats: 500_000}, {address: elsewhere, sats: 300_000}})
	f.fund(t, strings.Repeat("7d", 32), 0, 5_000_000)
	claimed := func() uuid.UUID {
		t.Helper()
		execution, err := f.store.Claim(context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, time.Minute)
		if errors.Is(err, ErrNoWork) {
			return uuid.Nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return execution.Lease.WithdrawalID
	}
	if got := claimed(); got != uuid.Nil {
		t.Fatalf("premise: the lane claimed %s, want the second payout (%s) held by the payment", got, second)
	}
	f.withdrawalID = first
	if _, err := f.settleSpent(t); err != nil {
		t.Fatalf("settle the first payout: %v", err)
	}
	if got := claimed(); got != uuid.Nil {
		t.Fatalf("once the first payout is settled the lane claimed %s, want the second (%s) still held", got, second)
	}
	again := f.seedWithdrawal(t, "0.005")
	if got := claimed(); got != again {
		t.Fatalf("the lane claimed %s, want the new payout %s nothing paid", got, again)
	}
}

// While a payout's amount was never charged, the schema does not confirm it on a transaction that is short of its depth or
// did not pay it, nor while what it signed may land, nor while it holds anything. And it does not send a linked payout
// back to broadcast while its transaction stands.
func TestTheSchemaRefusesTheWrongConfirmationsOfAnUnchargedPayout(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	f.signAndLoseTheAnswer(t)
	other := strings.Repeat("7d", 32)
	f.fund(t, other, 0, 900_000)
	byHand := f.confirmedSpend(t, foreignSpend, []consolidationCoin{{outpoint: other + ":0", address: f.treasury, sats: 900_000}},
		[]treasuryOutput{{address: f.destination(t), sats: 500_000}})
	refused := func(when, state, says, sql string, args ...any) {
		t.Helper()
		testutil.RequireRefusal(t, f.runtime(t, func(runtime *gorm.DB) error {
			return runtime.Exec(sql, args...).Error
		}), state, says, when)
	}
	const unpaid = "the ledger was never charged"
	confirmRefused := func(when, says string, on uuid.UUID) {
		t.Helper()
		mustExec(t, f.db, `INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
			VALUES (?, ?, 'withdrawal') ON CONFLICT DO NOTHING`, on, f.blockchainID)
		refused("confirmed "+when, "23514", says, `
			UPDATE withdrawals SET status = 'confirmed', chain_transaction_id = landed.id, tx_hash = landed.tx_hash,
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			  FROM chain_transactions AS landed WHERE landed.id = ? AND withdrawals.id = ?`, on, f.withdrawalID)
	}
	// A state no lane writes, set past the triggers so that only the rule in question is left to refuse the next one.
	stand := func(status string, on *uuid.UUID) {
		t.Helper()
		testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE withdrawals SET status = @status, chain_transaction_id = @on, next_attempt_at = NULL,
				tx_hash = COALESCE((SELECT tx_hash FROM chain_transactions WHERE id = @on), tx_hash, @hash),
				broadcast_at = COALESCE(broadcast_at, clock_timestamp()),
				completed_at = CASE WHEN @status = 'confirmed' THEN clock_timestamp() END WHERE id = @id`,
				map[string]any{"status": status, "on": on, "hash": paidElsewhere, "id": f.withdrawalID})
		})
	}
	holds := func(status string) {
		t.Helper()
		testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE withdrawal_reservations SET status = @status,
				release_reason_code = CASE WHEN @status = 'released' THEN @code END,
				released_by = CASE WHEN @status = 'released' THEN 'operator@example.test' END,
				terminal_at = CASE WHEN @status = 'released' THEN clock_timestamp() END WHERE withdrawal_id = @id`,
				map[string]any{"status": status, "code": ops.PaidPayoutCode, "id": f.withdrawalID})
		})
	}

	paying := f.landSpend(t, paidElsewhere, []consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury,
		sats: 900_000}}, []treasuryOutput{{address: f.destination(t), sats: 500_000}, {address: f.treasury, sats: 398_000}})
	stand("broadcast", nil)
	holds("released")
	confirmRefused("on an equal payment by hand while its own version may land", "did not sign transaction", byHand)
	// The debit check refuses this one too, so the text tells which rule answered.
	confirmRefused("on the spend that pays it, short of its depth", "requires a confirmed chain transaction", paying)
	holds("active")
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE withdrawals SET status = 'queued', tx_hash = NULL, broadcast_at = NULL,
			next_attempt_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
	})

	f.drainConfirmations(t)
	f.ingest(t)
	refused("sent by a transaction that did not pay it", "23514", "invalid withdrawal status transition queued -> broadcast", `
		UPDATE withdrawals SET status = 'broadcast', tx_hash = (SELECT tx_hash FROM chain_transactions WHERE id = ?),
		       broadcast_at = clock_timestamp(), next_attempt_at = NULL, updated_at = clock_timestamp() WHERE id = ?`,
		f.chainTxID, f.withdrawalID)
	stand("broadcast", nil)
	confirmRefused("on the spend that paid it with its holds kept", unpaid, paying)
	holds("released")
	confirmRefused("on a transaction that did not pay it", "did not sign transaction", f.chainTxID)
	holds("active")
	stand("confirmed", &f.chainTxID)
	f.requireHoldsKept(t, ops.PaidPayoutCode, "a transaction that paid it")
	stand("confirming", &paying)
	refused("back to broadcast while its transaction stands", "23514",
		"invalid withdrawal status transition confirming -> broadcast", `UPDATE withdrawals SET status = 'broadcast',
		chain_transaction_id = NULL, updated_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
}

// Neither a transaction another live payout signed nor a spend short of its depth ends a payout.
func TestNoDoorEndsAPayoutOnAnotherOnesSendOrAnUnconfirmedSpend(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.broadcastSigned(t, nonPalindromicTxID)
	own := f.scalar(t, `SELECT txid FROM bitcoin_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID)
	f.confirmedSpend(t, own, []consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury, sats: 900_000}},
		[]treasuryOutput{{address: f.destination(t), sats: 500_000}, {address: f.treasury, sats: 398_000}})
	_, err := opstest.PaidBy(t, f.db, f.seedWithdrawal(t, "0.005"), own)
	opstest.RequireRefusal(t, err, ops.PaidByNotThis, "an equal payout on what this one sent")

	short := newOutboundFixture(t)
	short.broadcastSigned(t, nonPalindromicTxID)
	short.observeSpend(t, foreignSpend, []string{nonPalindromicTxID + ":0"})
	mustExec(t, short.db, `
		INSERT INTO confirmation_policies (id, blockchain_id, version, required_confirmation_count, created_by,
		       change_reason, activated_at)
		SELECT gen_random_uuid(), blockchain_id, version + 1, 2, 'test', 'a depth of two', now()
		  FROM confirmation_policies WHERE blockchain_id = ?`, short.blockchainID)
	depth := func(required int, state string) {
		t.Helper()
		testutil.WithTriggersDisabled(t, short.db, "chain_transactions", func(tx *gorm.DB) {
			mustExec(t, tx, `
				UPDATE chain_transactions SET state = ?, effective_policy_id = policy.id,
				       effective_policy_version = policy.version, required_confirmation_count = policy.required_confirmation_count,
				       remaining_confirmation_count = policy.required_confirmation_count - 1,
				       progress_percent = 100 / policy.required_confirmation_count,
				       confirmed_at = CASE WHEN policy.required_confirmation_count = 1 THEN now() END
				  FROM confirmation_policies AS policy
				 WHERE policy.blockchain_id = chain_transactions.blockchain_id AND policy.required_confirmation_count = ?
				   AND tx_hash = ?`, state, required, foreignSpend)
		})
	}
	depth(2, "confirming")
	_, err = opstest.Fail(t, short.db, short.withdrawalID, foreignSpend)
	opstest.RequireRefusal(t, err, ops.PayoutSendMayLand, "a spend short of its depth")
	depth(1, "confirmed")
	if failed, err := opstest.Fail(t, short.db, short.withdrawalID, foreignSpend); err != nil || failed.ReleasedHolds != 2 {
		t.Fatalf("at its depth the door = %+v, %v; want both holds back", failed, err)
	}
}
