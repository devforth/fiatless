package confirmationworker

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/ops"
)

// The customer's history as its walk leaves it: floor is where this install allocated the address.
func (f tronUnrequested) setHistory(t *testing.T, customer string, floor int64, status string) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE deposit_wallets
		   SET history_floor_position = ?, history_sync_status = ?,
		       history_sync_completed_at = CASE WHEN ?::text = 'completed' THEN clock_timestamp() END
		 WHERE id = ?`, floor, status, status, f.customers[customer])
}

// TRX the project's ledger nets at customer's address, and what the address holds as the console reads it.
func (f tronUnrequested) trxAt(t *testing.T, customer string) (ledgerNet, held string) {
	t.Helper()
	if err := f.db.Raw(`
		SELECT trim_scale(COALESCE(sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END),
		                           0))::text,
		       (SELECT trim_scale(confirmed_amount)::text FROM wallet_asset_balances
		         WHERE wallet_id = ? AND chain_asset_id = ?)
		  FROM project_asset_postings AS posting JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		 WHERE effect.address = ? AND effect.chain_asset_id = ?`, f.wallets[customer], f.native, f.addresses[customer],
		f.native).Row().Scan(&ledgerNet, &held); err != nil {
		t.Fatal(err)
	}
	return ledgerNet, held
}

// A refused accept leaves the address as it found it: nothing requested, named, posted or audited.
func (f tronUnrequested) requireNothingAccepted(t *testing.T, customer string) {
	t.Helper()
	if written := f.scalarText(t, `
		SELECT (SELECT count(*) FROM deposit_wallet_requested_assets WHERE deposit_wallet_id = ? AND chain_asset_id = ?)
		     + (SELECT count(*) FROM chain_effects WHERE address = ? AND chain_asset_id = ? AND wallet_id IS NOT NULL)
		     + (SELECT count(*) FROM audit_events WHERE action = 'unrequested_arrival.accepted')`,
		f.customers[customer], f.native, f.addresses[customer], f.native); written != "0" {
		t.Fatalf("a refused accept wrote %s requested assets, named effects and audit rows", written)
	}
}

func (f tronUnrequested) scalarText(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Row().Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

// A reused seed: T1's address lived before this install allocated it at 200. That life counts whole when an arrival
// there is accepted (in, out, fees and an earlier install's top-up), as a requested asset's history posts; a spend a
// reorg took and our own top-up since stay out. The credit is what the address still holds of it, never the 12.
func TestAnAcceptNetsTheAddressLifeBeforeItsFloor(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1 := f.addresses["t1"]
	f.setHistory(t, "t1", 200, "completed")
	f.confirm(t, 100, f.treasury, trxTransfer(t1, "1000000"))
	f.confirm(t, 110, f.stranger, trxTransfer(t1, "10000000"))
	spend := trxTransfer(f.stranger, "8000000")
	spend.FeeSun = "500000"
	f.confirm(t, 120, t1, spend)
	reorged := f.confirm(t, 130, t1, trxTransfer(f.stranger, "1000000"))
	revertThroughTheScanner(t, lateLinkFixture{db: f.db, transactionID: reorged})
	f.confirm(t, 200, f.treasury, trxTransfer(t1, "300000"))
	f.confirm(t, 210, f.stranger, trxTransfer(t1, "2000000"))
	f.confirm(t, 220, f.treasury, trxTransfer(t1, "1100000"))
	if got, want := f.incidents(t), []string{"customer-t1 trx 12 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}

	resolved, decided, err := f.resolve(t, "t1", ops.ArrivalAccept)
	if err != nil || !decided || resolved.Amount != "4.5" || resolved.Transactions != 4 {
		t.Fatalf("accept = %+v, decided %t, %v; want 4.5 over the four transactions before and after the floor",
			resolved, decided, err)
	}
	f.drain(t, 220)
	if ledgerNet, held := f.trxAt(t, "t1"); ledgerNet != "4.5" || held != "5.9" {
		t.Fatalf("the ledger nets %s TRX at T1, which holds %s; want 4.5 of the 5.9, our top-ups from the floor on "+
			"left out", ledgerNet, held)
	}
}

// Someone else holds T1's key: a spend no lane of ours made takes 8 of the 10 a stranger paid. Accepting is refused
// while it confirms and after, naming what would be credited and what the address holds, and writes nothing.
func TestAnAcceptAboveWhatTheAddressHoldsIsRefused(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1 := f.addresses["t1"]
	f.confirm(t, 100, f.stranger, trxTransfer(t1, "10000000"))
	f.write(t, 101, t1, trxTransfer(f.stranger, "8000000"))

	_, _, err := f.resolve(t, "t1", ops.ArrivalAccept)
	requireArrivalRefusal(t, err, ops.ArrivalNotInCustody)
	if !strings.Contains(err.Error(), "the ledger would count 10 TRX at the address, which holds 10 TRX confirmed "+
		"with 8 TRX of it leaving in transactions still confirming that the ledger does not count; accept once they "+
		"confirm, or dismiss the arrival") {
		t.Fatalf("while the spend confirms, the refusal %q does not name the 8 leaving, and say to wait", err)
	}
	f.drain(t, 101)
	_, _, err = f.resolve(t, "t1", ops.ArrivalAccept)
	requireArrivalRefusal(t, err, ops.ArrivalNotInCustody)
	if !strings.Contains(err.Error(), "accepting would credit 10 TRX and the ledger would count 10 TRX at the "+
		"address, which holds 2 TRX confirmed: money left the address that no lane of ours recorded; do not accept "+
		"it, dismiss the arrival and find where the money went") {
		t.Fatalf("the refusal %q does not name the 10 and the 2, and say not to accept", err)
	}
	f.requireNothingAccepted(t, "t1")
	if dismissed, decided, err := f.resolve(t, "t1", ops.ArrivalDismiss); err != nil || !decided ||
		dismissed.Amount != "10" {
		t.Fatalf("dismiss = %+v, decided %t, %v", dismissed, decided, err)
	}
}

// Everything that arrived before the floor left again before it: nothing is left to credit, and the door says so.
func TestAnAcceptOfMoneySpentBeforeTheFloorIsRefused(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1 := f.addresses["t1"]
	f.setHistory(t, "t1", 200, "completed")
	f.confirm(t, 100, f.stranger, trxTransfer(t1, "10000000"))
	spend := trxTransfer(f.stranger, "9500000")
	spend.FeeSun = "500000"
	f.confirm(t, 110, t1, spend)

	_, _, err := f.resolve(t, "t1", ops.ArrivalAccept)
	requireArrivalRefusal(t, err, ops.ArrivalNotInCustody)
	if !strings.Contains(err.Error(), "the 10 TRX that arrived net to 0 with what the address spent before this "+
		"install allocated it") {
		t.Fatalf("the refusal %q does not say the 10 is gone", err)
	}
	f.requireNothingAccepted(t, "t1")
}

// Before the floor the walk may not have read, or the worker confirmed, every spend yet: the door waits for both.
func TestAnAcceptWaitsForTheHistoryBeforeTheFloor(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1 := f.addresses["t1"]
	f.setHistory(t, "t1", 200, "running")
	f.confirm(t, 100, f.stranger, trxTransfer(t1, "10000000"))

	_, _, err := f.resolve(t, "t1", ops.ArrivalAccept)
	requireArrivalRefusal(t, err, ops.ArrivalHistoryIncomplete)
	if !strings.Contains(err.Error(), "its history is running") ||
		!strings.Contains(err.Error(), "fiatless history-resume -wallet "+f.customers["t1"].String()) {
		t.Fatalf("the refusal %q does not name the history or its door", err)
	}
	f.setHistory(t, "t1", 200, "completed")
	f.write(t, 110, t1, trxTransfer(f.stranger, "8000000"))
	_, _, err = f.resolve(t, "t1", ops.ArrivalAccept)
	requireArrivalRefusal(t, err, ops.ArrivalHistoryIncomplete)
	// Named, so an operator can find one that never confirms (an event left at coordinates the scanner never kept).
	if !strings.Contains(err.Error(), "some of those movements are still confirming (transaction "+
		fmt.Sprintf("%064x", 110+0x7a)+")") {
		t.Fatalf("the refusal %q does not name the spend still confirming", err)
	}
	f.requireNothingAccepted(t, "t1")
	f.drain(t, 110)
	if resolved, decided, err := f.resolve(t, "t1", ops.ArrivalAccept); err != nil || !decided || resolved.Amount != "2" {
		t.Fatalf("accept once the history completed and confirmed = %+v, decided %t, %v; want 2", resolved, decided, err)
	}
}

// What the ledger already counts at the address weighs too: a debit the treasury branch posted there for a move no
// lane of ours made (T1 to the treasury) leaves room for exactly the 10 that arrived.
func TestAnAcceptWeighsWhatTheLedgerAlreadyCountsAtTheAddress(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1 := f.addresses["t1"]
	f.confirm(t, 100, f.stranger, trxTransfer(t1, "10000000"))
	moved := f.confirm(t, 101, t1, trxTransfer(f.treasury, "3000000"))
	var debit confirmedEffectRow
	if err := f.db.Raw(`
		SELECT effect.id AS effect_id, effect.blockchain_id, effect.chain_asset_id, effect.amount::text AS amount,
		       effect.kind, effect.effect_index
		  FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ? AND effect.address = ? AND effect.amount < 0`, moved, t1).
		Scan(&debit).Error; err != nil || debit.Amount != "-3.000000" && debit.Amount != "-3" {
		t.Fatalf("T1's side of the move: %+v, %v", debit, err)
	}
	processor, err := NewProcessor(f.db, "treasury-branch")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := processor.postEffects(f.db, []confirmedEffectRow{debit}, time.Now().UTC()); err != nil {
		t.Fatalf("post T1's debit as the treasury branch does: %v", err)
	}

	resolved, decided, err := f.resolve(t, "t1", ops.ArrivalAccept)
	if err != nil || !decided || resolved.Amount != "10" {
		t.Fatalf("accept = %+v, decided %t, %v; want the 10, the address holding 7 with 3 already debited", resolved,
			decided, err)
	}
	f.drain(t, 101)
	if ledgerNet, held := f.trxAt(t, "t1"); ledgerNet != "7" || held != "7" {
		t.Fatalf("the ledger nets %s TRX at T1, which holds %s; want 7 and 7", ledgerNet, held)
	}
}

// A spend the ledger will count once it confirms (T1 asked for TRX by now, so the writer names it) holds nothing up:
// both what the ledger counts and what the address holds drop by it, and accepting the 10 leaves 7 of each.
func TestAnAcceptIsNotHeldUpByASpendTheLedgerWillCount(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1 := f.addresses["t1"]
	f.confirm(t, 100, f.stranger, trxTransfer(t1, "10000000"))
	mustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		VALUES (?, ?, ?, 1)`, f.customers["t1"], f.blockchainID, f.native)
	f.write(t, 101, t1, trxTransfer(f.stranger, "3000000"))

	if resolved, decided, err := f.resolve(t, "t1", ops.ArrivalAccept); err != nil || !decided || resolved.Amount != "10" {
		t.Fatalf("accept beside a named spend still confirming = %+v, decided %t, %v; want the 10", resolved, decided, err)
	}
	f.drain(t, 101)
	if ledgerNet, held := f.trxAt(t, "t1"); ledgerNet != "7" || held != "7" {
		t.Fatalf("the ledger nets %s TRX at T1, which holds %s; want 7 and 7", ledgerNet, held)
	}
}
