package bitcoinoutbound

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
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
	destination := f.scalar(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, f.withdrawalID)
	outputs := []treasuryOutput{{address: destination, sats: 500_000}}
	if change > 0 {
		outputs = append(outputs, treasuryOutput{address: f.treasury, sats: change})
	}
	spend := f.landSpend(t, txid, inputs, outputs)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99
		 WHERE blockchain_id = ? AND next_position < 100`, f.blockchainID)
	f.drainConfirmations(t)
	f.ingest(t)
	if got := f.scalar(t, `SELECT COALESCE(public.bitcoin_payout_coin_spender(?, ?, TRUE), '-')`, f.withdrawalID,
		f.blockchainID); got != txid {
		t.Fatalf("the payout reads paid by %s, want %s", got, txid)
	}
	return spend
}

func (f *outboundFixture) settleSpent(t *testing.T, attested bool) (ops.SettledSpentPayout, error) {
	t.Helper()
	var settled ops.SettledSpentPayout
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		settled, err = ops.SettleSpentPayout(context.Background(), runtime, ops.SettleSpentPayoutRequest{
			WithdrawalID: f.withdrawalID, SpenderIsThisPayout: attested, Operator: "operator@example.test",
			Reason: "the transaction that spent its coin paid its destination the amount"})
	})
	return settled, err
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
// its own txids and fail-spent-payout would fail a paid payout, so nothing ended it, and the treasury branch's debit
// sat beside both holds. The door confirms the payout on it and counts its treasury movement once.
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
	_, err := f.failSpent(t, true)
	var refusal *ops.SpentPayoutRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.SpentPayoutPaid {
		t.Fatalf("fail-spent-payout = %v, want %s: a paid payout is never failed", err, ops.SpentPayoutPaid)
	}
	if _, err := f.settleSpent(t, false); !errors.Is(err, ops.ErrInvalidSpentPayout) {
		t.Fatalf("an unattested settlement = %v, want it refused", err)
	}

	var out bytes.Buffer
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := ops.Run(ctx, runtime, ops.Dependencies{}, &out, []string{"settle-spent-payout", "-withdrawal",
			f.withdrawalID.String(), "-spender-is-this-payout", "-operator", "operator@example.test",
			"-reason", "the transaction that spent its coin paid its destination the amount"}); err != nil {
			t.Fatalf("settle-spent-payout: %v", err)
		}
	})
	if !strings.Contains(out.String(), "on "+paidElsewhere) || !strings.Contains(out.String(), "posted effects: 0") ||
		!strings.Contains(out.String(), "released holds: 2") {
		t.Fatalf("the door printed %q", out.String())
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
	if _, err := f.settleSpent(t, true); !errors.As(err, &refusal) || refusal.Code != ops.SpentPayoutNotAwaiting {
		t.Fatalf("a second settlement = %v, want %s", err, ops.SpentPayoutNotAwaiting)
	}
	if got := f.scalar(t, `SELECT count(*)::text FROM audit_events WHERE target_id = ? AND
		 action = 'withdrawal.confirmed_on_the_transaction_that_paid_it' AND actor_id = 'cli:operator@example.test'`,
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
	settled, err := f.settleSpent(t, true)
	if err != nil || settled.PostedEffects != 2 || settled.ReleasedHolds != 2 || settled.PaidBy != paidElsewhere {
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

// The spend that paid the payout goes with its block and lands again, twice: each landing debits the treasury again.
func TestAPayingSpendIsCountedAgainEachTimeItLandsAgain(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.broadcastSigned(t, nonPalindromicTxID)
	spend := f.paidBy(t, paidElsewhere,
		[]consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury, sats: 900_000}}, 398_000)
	if _, err := f.settleSpent(t, true); err != nil {
		t.Fatalf("settle the payout on the spend that paid it: %v", err)
	}
	f.openTreasuryBranch(t)
	balances := []string{f.ledgerBalance(t)}
	for range 2 {
		if err := f.rewind(t, spend); err != nil {
			t.Fatalf("take the spend's block back: %v", err)
		}
		balances = append(balances, f.ledgerBalance(t))
		f.landAgain(t, spend)
		f.drainConfirmations(t)
		balances = append(balances, f.ledgerBalance(t))
	}
	if got, want := strings.Join(balances, ", "), "0.99498, 1, 0.99498, 1, 0.99498"; got != want {
		t.Fatalf("the ledger read %s, want %s", got, want)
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
	if _, err := f.settleSpent(t, true); err != nil {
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
	settled, err := f.settleSpent(t, true)
	if err != nil || settled.ReleasedCoins != 1 || settled.PostedEffects != 3 {
		t.Fatalf("door = %+v, %v; want the held coin no one spent back and the spend's three movements posted",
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

// The door refuses a payout no paying spend ended, one a live claim holds, and one the operator did not attest.
func TestTheSettlingDoorRefusesWithoutAPayingSpend(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	coin := nonPalindromicTxID
	f.broadcastSigned(t, coin)
	var refusal *ops.SpentPayoutRefusal
	if _, err := f.settleSpent(t, true); !errors.As(err, &refusal) || refusal.Code != ops.SpenderNotProvenPaid {
		t.Fatalf("door with nothing spent = %v, want %s", err, ops.SpenderNotProvenPaid)
	}
	// A spend that pays someone else is fail-spent-payout's, never this door's.
	f.observeSpend(t, foreignSpend, []string{coin + ":0"})
	if _, err := f.settleSpent(t, true); !errors.As(err, &refusal) || refusal.Code != ops.SpenderNotProvenPaid {
		t.Fatalf("door over a spend that paid someone else = %v, want %s", err, ops.SpenderNotProvenPaid)
	}
	if got := f.scalar(t, `SELECT status || '/' || (SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = w.id AND status = 'active') FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID); got !=
		"broadcast/2" {
		t.Fatalf("the refused door left the payout %s, want broadcast/2", got)
	}

	// Its own version paying the destination is settlement's to post, never the door's.
	own := newOutboundFixture(t)
	own.broadcastSigned(t, coin)
	ownTxID := own.scalar(t, `SELECT txid FROM bitcoin_transaction_intents WHERE withdrawal_id = ?`, own.withdrawalID)
	own.observeSpend(t, ownTxID, []string{coin + ":0"})
	if _, err := own.settleSpent(t, true); !errors.As(err, &refusal) || refusal.Code != ops.SpenderNotProvenPaid {
		t.Fatalf("door over the payout's own landed version = %v, want %s", err, ops.SpenderNotProvenPaid)
	}
	if err := own.store.SettleNext(context.Background(), "settler"); err != nil {
		t.Fatalf("settlement of its own landed version: %v", err)
	}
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
	var refusal *ops.SpentPayoutRefusal
	if _, err := f.settleSpent(t, true); !errors.As(err, &refusal) || refusal.Code != ops.SpenderNotProvenPaid {
		t.Fatalf("settle-spent-payout = %v, want %s", err, ops.SpenderNotProvenPaid)
	}
	if failed, err := f.failSpent(t, true); err != nil || failed.SpentBy != foreignSpend || failed.ReleasedHolds != 2 {
		t.Fatalf("fail-spent-payout = %+v, %v; want both holds back for the spend", failed, err)
	}
}

// The schema's own fences: a hold goes back as paid only once its payout is confirmed on the paying spend, never as
// coins spent elsewhere beside one, and a queued payout follows no other transaction onto the chain.
func TestTheSchemaConfirmsAPayoutOnlyOnTheSpendThatPaidIt(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	coin := nonPalindromicTxID
	f.broadcastSigned(t, coin)
	f.paidBy(t, paidElsewhere, []consolidationCoin{{outpoint: coin + ":0", address: f.treasury, sats: 900_000}}, 398_000)
	for code, refused := range map[string]string{
		ops.PaidPayoutCode: "a payout hold is released as paid by another transaction only once the payout is confirmed",
		ops.SpentPayoutCode: "a payout hold is released for coins spent elsewhere only once a confirmed transaction " +
			"that is none of its versions spent one of its coins, and none paid its destination the amount",
	} {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			err := runtime.Exec(`
				UPDATE withdrawal_reservations
				   SET status = 'released', release_reason_code = ?, released_by = 'operator@example.test',
				       terminal_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE withdrawal_id = ? AND status = 'active'`, code, f.withdrawalID).Error
			if err == nil || !strings.Contains(err.Error(), refused) {
				t.Fatalf("release as %s = %v, want %q", code, err, refused)
			}
		})
	}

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
	testutil.WithPostgresRole(t, both.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err := runtime.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'released', release_reason_code = ?, released_by = 'operator@example.test',
			       terminal_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND status = 'active'`, ops.SpentPayoutCode, both.withdrawalID).Error
		if err == nil || !strings.Contains(err.Error(), "and none paid its destination the amount") {
			t.Fatalf("release as %s beside a paying spend = %v, want it refused", ops.SpentPayoutCode, err)
		}
	})
	var refusal *ops.SpentPayoutRefusal
	if _, err := both.failSpent(t, true); !errors.As(err, &refusal) || refusal.Code != ops.SpentPayoutPaid {
		t.Fatalf("fail-spent-payout beside a paying spend = %v, want %s", err, ops.SpentPayoutPaid)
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
