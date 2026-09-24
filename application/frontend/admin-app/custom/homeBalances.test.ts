import assert from "node:assert/strict";
import test from "node:test";

import { homeBalanceRows, networksDelayed, waited, type TreasuryRow } from "./homeBalances.js";
import type { Rate } from "./rates.js";

const NOW = Date.parse("2026-09-22T12:00:00Z");
const NET = "net";
const treasury = (asset: string | null, confirmed: string | null, extra: Partial<TreasuryRow> = {}): TreasuryRow => ({
  blockchain_id: NET, chain_name: "Ethereum", network: "sepolia", wallet_id: "wallet",
  treasury_history_sync_status: "completed", chain_asset_id: asset, coin_code: "eth", symbol: "ETH",
  confirmed_amount: confirmed, ...extra,
});
const rate = (extra: Partial<Rate> = {}): Rate => ({
  coin_id: "coin-eth", coin_code: "eth", quote_currency: "USD", price: "2000", status: "fresh", source_count: 2,
  sources: ["a", "b"], as_of: "2026-09-22T11:59:00Z", expires_at: "2026-09-22T12:05:00Z", usable_for_quote: true,
  observations: [], ...extra,
});

test("ready to pay out is the ledger's available when the ledger is lower", () => {
  const [row] = homeBalanceRows([treasury("eth", "5")], { [NET]: [{ asset_id: "eth", confirmed: "4", held: "0", available: "3" }] }, [], [], NOW);
  assert.equal(row.balance, "4");
  assert.equal(row.ready, "3");
});

test("ready to pay out is the treasury's confirmed amount when the treasury is lower", () => {
  // Deposits not yet swept are in the ledger but not at the treasury, so they cannot be paid out yet.
  const [row] = homeBalanceRows([treasury("eth", "1.5")], { [NET]: [{ asset_id: "eth", confirmed: "9", held: "0", available: "8" }] }, [], [], NOW);
  assert.equal(row.ready, "1.5");
});

test("an unread ledger or arriving read leaves its figures unknown, never zero", () => {
  const [row] = homeBalanceRows([treasury("eth", "5")], { [NET]: null }, null, [], NOW);
  assert.equal(row.balance, null);
  assert.equal(row.ready, null);
  assert.equal(row.arriving, null);
  assert.equal(homeBalanceRows([treasury("eth", "5")], { [NET]: null }, [], [], NOW)[0].arriving, "0");
});

test("a treasury with unfinished history makes ready unknown", () => {
  const [row] = homeBalanceRows(
    [treasury("eth", "5", { treasury_history_sync_status: "running" })],
    { [NET]: [{ asset_id: "eth", confirmed: "4", held: "0", available: "3" }] }, [], [], NOW,
  );
  assert.equal(row.balance, "4");
  assert.equal(row.ready, null);
  const [empty] = homeBalanceRows(
    [treasury("eth", "5", { treasury_history_sync_status: "running" })],
    { [NET]: [{ asset_id: "eth", confirmed: "4", held: "4", available: "0" }] }, [], [], NOW,
  );
  assert.equal(empty.ready, "0", "nothing available in the ledger is nothing to pay out");
});

test("ready to pay out keeps what the treasury must keep and what payouts in progress hold", () => {
  const xrpl = (asset: string, confirmed: string, standard = "native") =>
    treasury(asset, confirmed, { blockchain_id: "xrpl", chain_code: "xrpl", standard, coin_code: "xrp", symbol: "XRP" });
  const reserves = [{ blockchain_id: "xrpl", reserve: "10.000000" }];
  const ready = (rows: TreasuryRow[], available: string, held: string, reserveList: typeof reserves | null, network = "xrpl", asset = "xrp") =>
    homeBalanceRows(rows, { [network]: [{ asset_id: asset, confirmed: available, held, available }] }, [], [], NOW, [], reserveList)[0].ready;
  // The skeptic's reproduction: 290 in the ledger, 100 XRP at the treasury above a 10 XRP reserve.
  assert.equal(ready([xrpl("xrp", "100")], "290", "0", reserves), "90");
  assert.equal(ready([xrpl("xrp", "100")], "240", "50", reserves), "40");
  // A reserve never observed or unreadable is unknown, never zero, unless the ledger has nothing to give.
  assert.equal(ready([xrpl("xrp", "100")], "290", "0", null), null);
  assert.equal(ready([xrpl("xrp", "100")], "290", "0", []), null);
  assert.equal(ready([xrpl("xrp", "100")], "0", "0", null), "0");
  // An issued currency keeps no reserve of its own.
  assert.equal(ready([xrpl("usd", "100", "xrpl_issued")], "290", "0", null, "xrpl", "usd"), "100");
  // Nothing at the treasury is nothing to pay out, whatever it must keep.
  assert.equal(ready([treasury(null, null, { blockchain_id: "xrpl", chain_code: "xrpl" })], "290", "0", null), "0");
  const sol = treasury("sol", "1", { blockchain_id: "sol", chain_code: "solana", standard: "native" });
  assert.equal(ready([sol], "4.99910912", "0", null, "sol", "sol"), "0.99910912");
});

test("a balance whose treasury top-ups are not counted carries a marker, and only that one", () => {
  const rows = homeBalanceRows(
    [treasury("eth", "5"), treasury("usdt", "7", { symbol: "USDT" })],
    { [NET]: [] }, [], [], NOW, [], [], [{ blockchain_id: NET, chain_asset_id: "eth", reason: "family_off" }],
  );
  assert.deepEqual(rows.map((row) => [row.key, row.uncounted]), [["eth", true], ["usdt", false]]);
  assert.equal(homeBalanceRows([treasury("eth", "5")], { [NET]: [] }, [], [], NOW, [], [], null)[0].uncounted, false);
});

test("an asset only in the ledger and arriving gets a row, named from the catalog", () => {
  const rows = homeBalanceRows(
    [treasury(null, null)],
    { [NET]: [{ asset_id: "usdc", confirmed: "10", held: "0", available: "10" }] },
    [{ blockchain_id: NET, chain_asset_id: "usdc", symbol: "USDC", amount: "2.5" }],
    [rate({ coin_id: "coin-usdc", coin_code: "usdc", price: "1" })], NOW, [{ id: "usdc", symbol: "USDC.e", coin_id: "coin-usdc" }],
  );
  assert.equal(rows.length, 1);
  assert.equal(rows[0].symbol, "USDC.e");
  assert.equal(rows[0].network, "Ethereum sepolia");
  // Nothing at the treasury yet: nothing can be paid out.
  assert.equal(rows[0].ready, "0");
  assert.equal(rows[0].arriving, "2.5");
  assert.equal(rows[0].usd, "10");
});

test("exact decimals keep all 18 places through min and USD", () => {
  const amount = "123456789.123456789012345678";
  const [row] = homeBalanceRows(
    [treasury("eth", "123456789.123456789012345679")],
    { [NET]: [{ asset_id: "eth", confirmed: amount, held: "0", available: amount }] },
    [{ blockchain_id: NET, chain_asset_id: "eth", symbol: "ETH", amount: "0.000000000000000001" }],
    [rate({ price: "1" })], NOW,
  );
  assert.equal(row.ready, amount);
  assert.equal(row.arriving, "0.000000000000000001");
  assert.equal(row.usd, "123,456,789.12");
});

test("USD is omitted when the rate is not eligible", () => {
  const ledgers = { [NET]: [{ asset_id: "eth", confirmed: "2", held: "0", available: "2" }] };
  const usd = (entry: Rate) => homeBalanceRows([treasury("eth", "2")], ledgers, [], [entry], NOW)[0].usd;
  assert.equal(usd(rate()), "4,000");
  assert.equal(usd(rate({ status: "disputed" })), null);
  assert.equal(usd(rate({ usable_for_quote: false })), null);
  assert.equal(usd(rate({ expires_at: "2026-09-22T11:00:00Z" })), null);
  assert.equal(usd(rate({ price: null })), null);
  assert.equal(homeBalanceRows([treasury("eth", "2")], ledgers, [], [], NOW)[0].usd, null);
});

test("a network is delayed unless it is scanned, at the head, fresh and not halted", () => {
  const ok = { last_successful_scan_at: "2026-09-22T11:59:00Z", scanner_lag: "0", scanner_stale: false, halted_at: null };
  assert.equal(networksDelayed([ok, ok]), 0);
  assert.equal(networksDelayed([ok, { ...ok, scanner_lag: "3" }]), 1);
  assert.equal(networksDelayed([{ ...ok, scanner_lag: null }, { ...ok, scanner_stale: true }, { ...ok, halted_at: "2026-09-22T10:00:00Z" }, { ...ok, last_successful_scan_at: null }]), 4);
});

test("waiting time reads in minutes, hours or days", () => {
  assert.equal(waited("2026-09-22T11:18:00Z", NOW), "42 min");
  assert.equal(waited("2026-09-22T09:00:00Z", NOW), "3 h");
  assert.equal(waited("2026-09-19T12:00:00Z", NOW), "3 d");
  assert.equal(waited(null, NOW), "");
});
