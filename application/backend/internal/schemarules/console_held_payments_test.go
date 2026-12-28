package schemarules

import (
	"fmt"
	"slices"
	"testing"

	"gorm.io/gorm"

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
				    status, destination_address, answered_at, created_at)
				VALUES (?, ?, ?, ?, 1, ?, ?, now(), now() - ? * interval '1 hour')`, f.blockchainID,
				f.recordTransaction(t, tx, payment, tronHash()), f.depositID, f.assetID, status, destination, index/(page+1))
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
		waiting[0]["native"] != true {
		t.Fatalf("the waiting ones are %v, want a page with their customer and coin, the network's own", waiting)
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
