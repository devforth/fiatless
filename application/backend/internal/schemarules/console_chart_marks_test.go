package schemarules

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// What a list shows for a day's mark, as the console's role reads it: the mark's rows by the list's own filters, and
// how many of them the list prices (USD_RATES_SQL finds a rate for).
func listedAndPriced(t *testing.T, f *paymentFixture, listSQL string, args ...any) (listed, priced int) {
	t.Helper()
	rows := caseRead(t, f.db, listSQL, args...)
	var transactions, assets []string
	for _, row := range rows {
		transactions = append(transactions, fmt.Sprint(row["chain_transaction_id"]))
		assets = append(assets, fmt.Sprint(row["chain_asset_id"]))
	}
	rated := caseRead(t, f.db, consoleSQL(t, "resources/usdRates.ts", "USD_RATES_SQL"),
		"{"+strings.Join(transactions, ",")+"}", "{"+strings.Join(assets, ",")+"}")
	return len(rows), len(rated)
}

// How many rows a list shows, as the console's role reads its view with the filters a mark's URL gives it.
func listed(t *testing.T, f *paymentFixture, sql string, args ...any) int {
	t.Helper()
	return len(caseRead(t, f.db, sql, args...))
}

// Each chart counts a day's mark by the time its list filters on, so a mark's count is what the list it opens shows: a
// payment by its block though it confirmed after midnight, a payout by its creation though it confirmed the next day,
// a treasury movement by its block.
func TestEveryChartMarkCountsWhatItsListShows(t *testing.T) {
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsoleMarkReadTreasury000000002", "TConsoleMarkReadDeposit0000000002")
	const day, next = "2026-11-21", "2026-11-22"
	pay := func(position int64, at string) {
		paid := f.transfer(t, f.depositAddress, "2", "TConsoleMarkReadOutsider000000002")
		f.place(t, paid, position, timeAt(t, at))
	}
	pay(100, day+"T23:59:59.999999Z")
	pay(101, next+"T00:00:00Z")
	pay(101, next+"T08:00:00Z")
	// Created on the day, confirmed after midnight; created and confirmed the next day.
	f.confirmedPayout(t, f.assetID, "4", next+"T00:30:00Z")
	f.confirmedPayout(t, f.assetID, "5", next+"T10:00:00Z")
	treasury := func(position int64, at, amount string) {
		f.place(t, f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", f.walletAddress, amount),
			position, timeAt(t, at))
	}
	treasury(100, day+"T23:59:59Z", "7")
	treasury(101, next+"T00:00:01Z", "-1")

	window := func(d string) (string, string) {
		end, _ := time.Parse(time.DateOnly, d)
		return d + "T00:00:00Z", end.AddDate(0, 0, 1).Format(time.DateOnly) + "T00:00:00Z"
	}
	flow := map[string]map[string]any{}
	for _, row := range caseRead(t, f.db, consoleSQL(t, "api/networks.ts", "FLOW_SQL"), f.blockchainID, day, next) {
		flow[fmt.Sprint(row["day"])] = row
	}
	received := map[string]map[string]any{}
	for _, row := range caseRead(t, f.db, consoleSQL(t, "api/customerAssets.ts", "RECEIVED_SQL"), f.depositID,
		day+"T00:00:00Z") {
		received[fmt.Sprint(row["day"])] = row
	}
	var wallets []string
	for _, row := range caseRead(t, f.db, consoleSQL(t, "api/networks.ts", "TREASURY_WALLETS_SQL")) {
		wallets = append(wallets, fmt.Sprint(row["wallet_id"]))
	}
	moved := map[string]map[string]any{}
	for _, row := range caseRead(t, f.db, consoleSQL(t, "api/holdings.ts", "TREASURY_COUNTS_SQL"), day, next) {
		moved[fmt.Sprint(row["day"])] = row
	}
	count := func(row map[string]any, column string) string {
		if row == nil {
			return "0"
		}
		return fmt.Sprint(row[column])
	}
	for _, d := range []string{day, next} {
		from, until := window(d)
		for _, mark := range []struct {
			chart, column string
			row           map[string]any
			list          int
		}{
			{"in and out: in", "payments", flow[d], listed(t, f, `SELECT 1 FROM public.customer_payments
				WHERE state = 'confirmed' AND blockchain_id = $1 AND event_time >= $2 AND event_time < $3`,
				f.blockchainID, from, until)},
			{"in and out: out", "payouts", flow[d], listed(t, f, `SELECT 1 FROM public.withdrawals
				WHERE kind = 'payout' AND status = 'confirmed' AND blockchain_id = $1 AND created_at >= $2
				  AND created_at < $3`, f.blockchainID, from, until)},
			{"a customer's payments", "deposits", received[d], listed(t, f, `SELECT 1 FROM public.customer_payments
				WHERE state = 'confirmed' AND event_time >= $2 AND event_time < $3 AND deposit_wallet_id = $1
				  AND chain_asset_id = $4`, f.depositID, from, until, f.assetID)},
			{"the treasury", "transactions", moved[d], listed(t, f, `SELECT 1 FROM public.wallet_transactions
				WHERE blockchain_id = $1 AND event_time >= $2 AND event_time < $3 AND chain_asset_id = $4
				  AND wallet_id = ANY ($5::uuid[])`, f.blockchainID, from, until, f.assetID,
				"{"+strings.Join(wallets, ",")+"}")},
		} {
			if got, want := count(mark.row, mark.column), fmt.Sprint(mark.list); got != want {
				t.Errorf("%s on %s: the mark counts %s, its list shows %s", mark.chart, d, got, want)
			}
		}
	}
	if count(flow[day], "payments") != "1" || count(flow[day], "payouts") != "1" || count(moved[day], "transactions") != "1" {
		t.Errorf("the day's marks = %v / %v, want one payment, one payout and one treasury movement", flow[day], moved[day])
	}
}

// The money chart sums the dollars of payments and payouts that kept a USD rate, never today's price, and counts the
// rest apart: as many as the list the day opens shows without a price.
func TestAFlowDayCountsUnpricedWhatItsListShowsWithoutAPrice(t *testing.T) {
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsoleMarkReadTreasury000000001", "TConsoleMarkReadDeposit0000000001")
	const day = "2026-11-21"
	pay := func(amount string) seededEffect {
		paid := f.transfer(t, f.depositAddress, amount, "TConsoleMarkReadOutsider000000001")
		f.place(t, paid, 100, timeAt(t, day+"T08:00:00Z"))
		return paid
	}
	rate := func(transaction any, price string) {
		mustExec(t, f.db, `INSERT INTO transaction_usd_rates (chain_transaction_id, chain_asset_id, usd_rate, rated_at)
			VALUES (?, ?, ?, now())`, transaction, f.assetID, price)
	}
	rate(pay("2").transactionID, "1.5")
	pay("3")
	pay("5")
	f.confirmedPayout(t, f.assetID, "4", day+"T10:00:00Z")
	f.confirmedPayout(t, f.assetID, "6", day+"T11:00:00Z")
	var payout string
	if err := f.db.Raw(`SELECT chain_transaction_id::text FROM withdrawals WHERE amount = 4`).Scan(&payout).Error; err != nil {
		t.Fatal(err)
	}
	rate(payout, "2")

	flow := caseRead(t, f.db, consoleSQL(t, "api/networks.ts", "FLOW_SQL"), f.blockchainID, day, day)
	if len(flow) != 1 {
		t.Fatalf("the day's flow = %v, want one row", flow)
	}
	got := fmt.Sprintf("in %v %v/%v out %v %v/%v", flow[0]["in_usd"], flow[0]["payments"], flow[0]["payments_unpriced"],
		flow[0]["out_usd"], flow[0]["payouts"], flow[0]["payouts_unpriced"])
	if want := "in 3.0 3/2 out 8 2/1"; got != want {
		t.Errorf("the day's dollars and counts = %q, want %q", got, want)
	}

	from, until := day+"T00:00:00Z", "2026-11-22T00:00:00Z"
	listed, priced := listedAndPriced(t, f, `SELECT chain_transaction_id, chain_asset_id FROM public.customer_payments
		WHERE blockchain_id = $1 AND state = 'confirmed' AND event_time >= $2 AND event_time < $3`,
		f.blockchainID, from, until)
	if fmt.Sprint(listed, " ", listed-priced) != fmt.Sprint(flow[0]["payments"], " ", flow[0]["payments_unpriced"]) {
		t.Errorf("Payments lists %d, %d of them without a price; the chart says %v and %v", listed, listed-priced,
			flow[0]["payments"], flow[0]["payments_unpriced"])
	}
	listed, priced = listedAndPriced(t, f, `SELECT chain_transaction_id, chain_asset_id FROM public.withdrawals
		WHERE blockchain_id = $1 AND kind = 'payout' AND status = 'confirmed' AND created_at >= $2 AND created_at < $3`,
		f.blockchainID, from, until)
	if fmt.Sprint(listed, " ", listed-priced) != fmt.Sprint(flow[0]["payouts"], " ", flow[0]["payouts_unpriced"]) {
		t.Errorf("Payouts lists %d, %d of them without a price; the chart says %v and %v", listed, listed-priced,
			flow[0]["payouts"], flow[0]["payouts_unpriced"])
	}
}
