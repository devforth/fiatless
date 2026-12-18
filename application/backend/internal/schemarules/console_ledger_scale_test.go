package schemarules

import (
	"github.com/google/uuid"
)

// The S Payments and Transactions lists (admin-app custom/lib/ledgerQuery.ts) ask AdminForth's list for a page of ten, its id
// after the sort so an airdrop's equal times keep one order across pages, and the count beside it, under each filter,
// search and sort they send; these are the statements its Postgres connector writes for them, the network fence last.
// The customer page asks for a customer's newest five.
func ledgerListReads(f *paymentFixture, network, deposit, wallet uuid.UUID, paymentColumns, movementColumns string) []consoleRead {
	const fence = `"blockchain_id" IN (?)`
	page := func(table, columns, where, order string, limit string) string {
		return `SELECT ` + columns + ` FROM "` + table + `" WHERE ` + where + fence + ` ORDER BY ` + order + ` LIMIT ` + limit + ` OFFSET 0`
	}
	count := func(table, where string) string { return `SELECT COUNT(*) FROM "` + table + `" WHERE ` + where + fence }
	newest := `"event_time" desc, "id" desc`
	window := []any{"2000-01-01T00:00:00Z", "2100-01-01T00:00:00Z", network}
	reads := []consoleRead{
		{"the S payments page", page("customer_payments", paymentColumns, "", newest, "10"), []any{network}, 10},
		{"the S payments confirmed", page("customer_payments", paymentColumns, `"state" = ? AND `, newest, "10"), []any{"confirmed", network}, 10},
		{"the S payments pending", page("customer_payments", paymentColumns, `"state" = ? AND `, newest, "10"), []any{"detected", network}, 10},
		{"the S payments of a state, counted", count("customer_payments", `"state" = ? AND `), []any{"detected", network}, 1},
		{"the S payments of a network", page("customer_payments", paymentColumns, `"blockchain_id" = ? AND `, newest, "10"), []any{network, network}, 10},
		{"the S payments of a network, counted", count("customer_payments", `"blockchain_id" = ? AND `), []any{network, network}, 1},
		{"the S payments of an asset", page("customer_payments", paymentColumns, `"symbol" = ? AND `, newest, "10"), []any{f.coinSymbol, network}, 10},
		{"the S payments of an asset, counted", count("customer_payments", `"symbol" = ? AND `), []any{f.coinSymbol, network}, 1},
		{"the S payments in a window", page("customer_payments", paymentColumns, `"event_time" >= ? AND "event_time" < ? AND `, newest, "10"), window, 10},
		{"the S payments in a window, counted", count("customer_payments", `"event_time" >= ? AND "event_time" < ? AND `), window, 1},
		{"the S payments of customers searched", page("customer_payments", paymentColumns, `"customer" ILIKE ? AND `, newest, "10"), []any{"%many-%", network}, 10},
		{"a customer's newest S payments", page("customer_payments", paymentColumns, `"deposit_wallet_id" = ? AND `, newest, "5"), []any{deposit, network}, 5},
		// Its View all: the customer's name in the search box, its network and its deposit wallet exactly.
		{"a customer's S payments, all of them", page("customer_payments", paymentColumns,
			`"blockchain_id" = ? AND "customer" ILIKE ? AND "deposit_wallet_id" = ? AND `, newest, "10"),
			[]any{network, "%many-%", deposit, network}, 10},
		{"a customer's S payments, all of them, counted", count("customer_payments",
			`"blockchain_id" = ? AND "customer" ILIKE ? AND "deposit_wallet_id" = ? AND `),
			[]any{network, "%many-%", deposit, network}, 1},
		{"the S movements page", page("wallet_transactions", movementColumns, "", newest, "10"), []any{network}, 10},
		{"the S movements confirmed", page("wallet_transactions", movementColumns, `"state" = ? AND `, newest, "10"), []any{"confirmed", network}, 10},
		{"the S movements of a state, counted", count("wallet_transactions", `"state" = ? AND `), []any{"confirmed", network}, 1},
		{"the S movements of a network", page("wallet_transactions", movementColumns, `"blockchain_id" = ? AND `, newest, "10"), []any{network, network}, 10},
		{"the S movements of a network, counted", count("wallet_transactions", `"blockchain_id" = ? AND `), []any{network, network}, 1},
		{"the S movements of an asset", page("wallet_transactions", movementColumns, `"symbol" = ? AND `, newest, "10"), []any{f.coinSymbol, network}, 10},
		{"the S movements of an asset, counted", count("wallet_transactions", `"symbol" = ? AND `), []any{f.coinSymbol, network}, 1},
		{"the S movements in a window", page("wallet_transactions", movementColumns, `"event_time" >= ? AND "event_time" < ? AND `, newest, "10"), window, 10},
		{"the S movements in a window, counted", count("wallet_transactions", `"event_time" >= ? AND "event_time" < ? AND `), window, 1},
		// One box: the hash and the ids, and both addresses for a role that holds their keys.
		{"the S movements searched", page("wallet_transactions", movementColumns,
			`("tx_hash" ILIKE ? OR "id" ILIKE ? OR "sender_address" ILIKE ? OR "recipient_address" ILIKE ?) AND `, newest, "10"),
			[]any{"%aaa%", "%aaa%", "%aaa%", "%aaa%", network}, -1},
		{"the S movements searched, counted", count("wallet_transactions",
			`("tx_hash" ILIKE ? OR "id" ILIKE ? OR "sender_address" ILIKE ? OR "recipient_address" ILIKE ?) AND `),
			[]any{"%aaa%", "%aaa%", "%aaa%", "%aaa%", network}, 1},
		// A wallet's asset, as its page links here.
		{"a wallet's asset's S movements", page("wallet_transactions", movementColumns, `"wallet_id" = ? AND "chain_asset_id" = ? AND `, newest, "10"),
			[]any{wallet, f.assetID, network}, 10},
		{"a wallet's asset's S movements, counted", count("wallet_transactions", `"wallet_id" = ? AND "chain_asset_id" = ? AND `),
			[]any{wallet, f.assetID, network}, 1},
	}
	// What a chart's mark opens, the UTC day of the fixture's blocks: a network's confirmed payments, a customer's asset
	// and the treasury's movements, on Home and on its network.
	day, next := "2026-03-26T00:00:00.000Z", "2026-03-27T00:00:00.000Z"
	for _, mark := range []struct {
		name, table, columns, where string
		args                        []any
		rows                        int
	}{
		{"a network's confirmed S payments of a day", "customer_payments", paymentColumns,
			`"state" = ? AND "blockchain_id" = ? AND "event_time" >= ? AND "event_time" < ? AND `,
			[]any{"confirmed", network, day, next, network}, 10},
		{"a customer's S payments of an asset on a day", "customer_payments", paymentColumns,
			`"state" = ? AND "blockchain_id" = ? AND "event_time" >= ? AND "event_time" < ? AND "deposit_wallet_id" = ? AND "chain_asset_id" = ? AND `,
			[]any{"confirmed", network, day, next, deposit, f.assetID, network}, 10},
		{"the treasury's S movements of a day", "wallet_transactions", movementColumns,
			`"event_time" >= ? AND "event_time" < ? AND "wallet_id" IN (?) AND `, []any{day, next, f.walletID, network}, -1},
		{"the treasury's S movements of a network's day", "wallet_transactions", movementColumns,
			`"blockchain_id" = ? AND "event_time" >= ? AND "event_time" < ? AND "wallet_id" IN (?) AND `,
			[]any{network, day, next, f.walletID, network}, -1},
	} {
		reads = append(reads, consoleRead{mark.name, page(mark.table, mark.columns, mark.where, newest, "10"), mark.args, mark.rows},
			consoleRead{mark.name + ", counted", count(mark.table, mark.where), mark.args, 1})
	}
	for _, direction := range []string{"asc", "desc"} {
		for _, sort := range []string{"customer", "blockchain_id", "state", "event_time"} {
			order := `"` + sort + `" ` + direction + `, "id" ` + direction
			reads = append(reads, consoleRead{"the S payments sorted by " + sort + " " + direction,
				page("customer_payments", paymentColumns, "", order, "10"), []any{network}, 10})
			if sort != "customer" {
				reads = append(reads, consoleRead{"the S movements sorted by " + sort + " " + direction,
					page("wallet_transactions", movementColumns, "", order, "10"), []any{network}, 10})
			}
		}
	}
	return reads
}
