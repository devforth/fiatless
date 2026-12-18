package schemarules

import (
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The treasury charts value a past day at that day's close: as the console's role reads them, each asked coin's closes
// in the window and its last one before it, which the window's first days carry forward; never another coin's.
func TestTheConsoleReadsEachCoinsDailyClosesAsItsOwnRole(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	coin := func(code string) uuid.UUID {
		id := uuid.New()
		mustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, ?, ?)`, id, code, code, code)
		return id
	}
	eth, xrp, other := coin("eth"), coin("xrp"), coin("doge")
	closeOf := func(id uuid.UUID, day, price string) {
		mustExec(t, db, `INSERT INTO market_rate_daily (coin_id, day, price, observed_at)
			VALUES (?, ?::date, ?, ?::date + interval '23 hours 59 minutes')`, id, day, price, day)
	}
	closeOf(eth, "2026-11-01", "1700")
	closeOf(eth, "2026-11-10", "1800")
	closeOf(eth, "2026-11-21", "2000")
	closeOf(eth, "2026-11-23", "2100")
	closeOf(xrp, "2026-11-22", "2")
	closeOf(other, "2026-11-21", "0.1")

	var got []string
	for _, row := range caseRead(t, db, consoleSQL(t, "api/holdings.ts", "CLOSES_SQL"),
		"{"+eth.String()+","+xrp.String()+"}", "2026-11-20", "2026-11-22") {
		name := map[string]string{eth.String(): "eth", xrp.String(): "xrp"}[fmt.Sprint(row["coin"])]
		got = append(got, fmt.Sprintf("%s %v %v", name, row["day"], row["price"]))
	}
	want := map[string]bool{"eth 2026-11-21 2000": true, "xrp 2026-11-22 2": true, "eth 2026-11-10 1800": true}
	if len(got) != len(want) {
		t.Fatalf("closes read = %v, want %v", got, want)
	}
	for _, row := range got {
		if !want[row] {
			t.Errorf("closes read = %v, want %v", got, want)
		}
	}
}
