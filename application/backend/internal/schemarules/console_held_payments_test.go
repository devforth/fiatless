package schemarules

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The console's Held payments, as its own role: newest first over every status, the ones of one time too, each once
// over two pages, and one status alone. However many payments were released, a page and the badge read only their own.
func TestTheConsolePagesHeldPaymentsNewestFirst(t *testing.T) {
	const page, released = 11, 20_000
	f := seedLiveFixture(t)
	statuses := []string{"waiting", "needs_approval", "sending", "returned", "released"}
	testutil.WithTriggersDisabled(t, f.db, "payment_holds", func(tx *gorm.DB) {
		mustExec(t, tx, `
			WITH payments AS (
			    INSERT INTO chain_transactions
			    SELECT (jsonb_populate_record(payment, jsonb_build_object('id', gen_random_uuid(),
			           'tx_hash', repeat(md5(n::text), 2)))).*
			      FROM chain_transactions AS payment, generate_series(1, ?) AS n WHERE payment.id = ?
			    RETURNING id, blockchain_id)
			INSERT INTO payment_holds (blockchain_id, chain_transaction_id, deposit_wallet_id, chain_asset_id, amount, status,
			    answered_at, created_at)
			SELECT blockchain_id, id, ?, ?, 1, 'released', now(), now() - interval '1 day' - random() * interval '1 year'
			  FROM payments`, released, f.recordTransaction(t, tx, "detected", tronHash()), f.depositID, f.assetID)
		for index := range 2*page - 2 {
			// More of one status and one time than a page asks for, so both the page and the status end within it.
			status := "waiting"
			if index > page {
				status = statuses[index%len(statuses)]
			}
			var destination *string
			if status != "waiting" && status != "released" {
				destination = new(liveTreasury)
			}
			payment := "detected"
			if index == 0 {
				payment = "reverted"
			}
			mustExec(t, tx, `
				INSERT INTO payment_holds (blockchain_id, chain_transaction_id, deposit_wallet_id, chain_asset_id, amount,
				    status, destination_address, restored, answered_at, created_at)
				VALUES (?, ?, ?, ?, 1, ?, ?, ?, now(), now() - ? * interval '1 hour')`, f.blockchainID,
				f.recordTransaction(t, tx, payment, tronHash()), f.depositID, f.assetID, status, destination, status == "waiting",
				index/(page+1))
		}
	})
	mustExec(t, f.db, `ANALYZE payment_holds`)
	var want []string
	if err := f.db.Raw(`SELECT id::text FROM payment_holds ORDER BY created_at DESC, id DESC LIMIT ?`, 2*page-2).
		Scan(&want).Error; err != nil {
		t.Fatal(err)
	}
	list := consoleSQL(t, "api/heldPayments.ts", "HELD_PAYMENTS_SQL")
	read := func(filter string, after ...any) []map[string]any {
		return asConsole(t, f.db, list, append([]any{filter}, after...)...)
	}
	all := "{waiting,needs_approval,sending,returned,released}"
	const last = "ffffffff-ffff-ffff-ffff-ffffffffffff"
	first := read(all, "infinity", last)
	if len(first) != page {
		t.Fatalf("the first page holds %d rows, want %d", len(first), page)
	}
	cursor := first[page-2]
	second := read(all, cursor["position"], cursor["id"])
	var got []string
	for _, row := range slices.Concat(first[:page-1], second[:page-1]) {
		got = append(got, fmt.Sprint(row["id"]))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("two pages list %v, want %v", got, want)
	}
	waiting := read("{waiting}", "infinity", last)
	if len(waiting) != page || waiting[0]["status"] != "waiting" || waiting[0]["customer"] == nil || waiting[0]["symbol"] == nil ||
		waiting[0]["native"] != true || waiting[0]["restored"] != true {
		t.Fatalf("the waiting ones are %v, want a page with their customer and coin, the network's own, all restored", waiting)
	}
	if released := read("{released}", "infinity", last); released[0]["restored"] != false {
		t.Fatalf("a released one is %v, want it not restored", released[0])
	}
	if n := badgeCount(t, f, "HELD_PAYMENTS_WAITING_SQL"); n != "13" {
		t.Fatalf("the badge counts %s, want the 12 waiting on the chain and the one to approve", n)
	}

	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		if err := console.Transaction(func(tx *gorm.DB) error {
			before := testutil.RowsRead(t, tx, "payment_holds")
			for _, statement := range []struct {
				sql  string
				args []any
			}{
				{list, []any{all, "infinity", last}},
				{consoleSQL(t, "menuBadges.ts", "HELD_PAYMENTS_WAITING_SQL"), nil},
			} {
				var rows []map[string]any
				if err := tx.Raw(gormPlaceholders(statement.sql), statement.args...).Scan(&rows).Error; err != nil {
					return err
				}
			}
			// Each row and its index entry: a page of each status, and what waits.
			if read := testutil.RowsRead(t, tx, "payment_holds") - before; read > 2*(int64(len(statuses))*page+14) {
				t.Errorf("a page and the badge read %d rows of %d", read, released)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// The transactions list marks what took a held payment to its address, by a lane's send, which names that address, or a
// Bitcoin run, and no sweep; Bitcoin's list of runs names it too, and Cases and the set-aside items a lane's send.
func TestTheConsoleKnowsAHeldPaymentsTransaction(t *testing.T) {
	t.Parallel()
	f := seedConsolidation(t)
	wallet, hold := testutil.SeedDepositWallet(t, f.db, f.blockchainID, "held-customer"), uuid.New()
	testutil.WithTriggersDisabled(t, f.db, "payment_holds", func(tx *gorm.DB) {
		mustExec(t, tx, `INSERT INTO payment_holds (id, blockchain_id, chain_transaction_id, deposit_wallet_id, chain_asset_id,
			amount, status, destination_address, answered_at)
			SELECT ?, blockchain_id, ?, ?, id, 1, 'sending', 'tb1qshop', now() FROM chain_assets
			 WHERE blockchain_id = ? AND standard = 'native'`, hold, f.chainTxID, wallet, f.blockchainID)
	})
	marked := func(what string, want bool, address any) {
		t.Helper()
		rows := asConsole(t, f.db, consoleSQL(t, "resources/wallet_transactions.ts", "HELD_PAYMENT_SENDS_SQL"),
			"{"+f.chainTxID.String()+"}", "{"+f.chainTxID.String()+"}")
		if got := len(rows) == 1 && rows[0]["id"] == f.chainTxID.String() && rows[0]["address"] == address; got != want || len(rows) > 1 {
			t.Fatalf("the transaction of %s is marked by %v, want %t", what, rows, want)
		}
	}
	// The fixture's one transaction is each move's in turn.
	if _, err := f.signSweep(t, sweepIntent{runID: f.runID, reservationID: f.reservationID, txid: strings.Repeat("33", 32),
		inputCount: f.inputCount, inputTotalSat: f.totalSat, treasurySat: 995_000, feeSat: 5_000, vsize: 400}); err != nil {
		t.Fatal(err)
	}
	marked("a consolidation", false, nil)
	listed := func(want string) {
		t.Helper()
		runs, err := ops.ReadConsolidations(t.Context(), f.db, f.blockchainID, 1)
		if err != nil || len(runs) != 1 || runs[0].Kind != want {
			t.Fatalf("the network page lists %+v (%v), want the run as a %s", runs, err, want)
		}
	}
	listed("consolidation")
	of := func(table string, id uuid.UUID, hold *uuid.UUID) {
		testutil.WithTriggersDisabled(t, f.db, table, func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE `+table+` SET payment_hold_id = ? WHERE id = ?`, hold, id)
		})
	}
	of("bitcoin_sweep_runs", f.runID, &hold)
	marked("a held payment's run", true, nil)
	listed("held_payment")
	of("bitcoin_sweep_runs", f.runID, nil)

	var send uuid.UUID
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		send = testutil.QueueSend(t, tx, hold, "1", "1000")
		mustExec(t, tx, `UPDATE withdrawals SET status = 'confirmed', next_attempt_at = NULL, tx_hash = ?, chain_transaction_id = ?,
			broadcast_at = now(), completed_at = clock_timestamp() WHERE id = ?`, strings.Repeat("33", 32), f.chainTxID, send)
	})
	mustExec(t, f.db, `INSERT INTO lane_item_quarantine (lane, item_id, blockchain_id, failure_code, consecutive_failures,
		first_failed_at, quarantined_at) VALUES ('payout', ?, ?, 'x', 5, now(), now())`, send, f.blockchainID)
	named := func(want string, hold any) {
		t.Helper()
		cases := asConsole(t, f.db, consoleSQL(t, "resources/withdrawals.ts", "MOVE_KIND_SQL"), "{"+send.String()+"}")
		aside := asConsole(t, f.db, consoleSQL(t, "api/quarantine.ts", "SET_ASIDE_SQL"))
		if len(cases) != 1 || cases[0]["kind"] != want || cases[0]["payment_hold_id"] != hold ||
			len(aside) != 1 || aside[0]["move_kind"] != want || aside[0]["payment_hold_id"] != hold {
			t.Fatalf("its case reads %v and its set-aside item %v, want %s of %v", cases, aside, want, hold)
		}
	}
	// The search by an address, a part of it or its other case too.
	found := func(text string, want int) {
		t.Helper()
		rows := asConsole(t, f.db, consoleSQL(t, "resources/wallet_transactions.ts", "HELD_PAYMENT_SENDS_TO_SQL"), text)
		if len(rows) != want || want == 1 && rows[0]["id"] != f.chainTxID.String() {
			t.Fatalf("the search for %q finds %v, want %d", text, rows, want)
		}
	}
	marked("a held payment's send", true, "tb1qshop")
	named("held_payment", hold.String())
	found("tb1qshop", 1)
	found("TB1QSH", 1)
	found("tb1qother", 0)
	of("withdrawals", send, nil)
	marked("a sweep", false, nil)
	named("sweep", nil)
	found("tb1qshop", 0)
}
