import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import { formatConsoleDateTime } from "./consoleDate.js";
import { homeBalanceRows, networksDelayed, waited, type TreasuryRow } from "./homeBalances.js";
import type { Rate } from "./rates.js";
import type { TreasuryAsset, TreasuryNetwork } from "./treasuryCount.js";

const NOW = Date.parse("2026-09-22T12:00:00Z");
const NET = "net";

function asset(extra: Partial<TreasuryAsset> = {}): TreasuryAsset {
  return {
    asset_id: "eth", symbol: "ETH", decimals: 18,
    custody: {
      amount: "5.5", treasury: "5", deposits: "0.5", deposits_complete: true, position: 100,
      block_hash: "0xabc", read_at: "2026-09-22T11:59:00Z", source: "node",
    },
    counted: "5", gap: "0", gap_state: "none", not_settled_reason: null,
    ledger: { confirmed: "9", held: "0", available: "9" },
    payable: "3.2",
    funding: { counted: true, reason: null, counted_since: "2026-09-20T10:00:00Z", last_count: null },
    ...extra,
  };
}

const network = (assets: TreasuryAsset[], extra: Partial<TreasuryNetwork> = {}): TreasuryNetwork =>
  ({ network_id: NET, name: "Ethereum", namespace: "eip155", assets, ...extra });
const named: TreasuryRow[] = [{ blockchain_id: NET, chain_name: "Ethereum", network: "SEPOLIA", chain_asset_id: "eth", coin_code: "eth" }];
const rate = (extra: Partial<Rate> = {}): Rate => ({
  coin_id: "coin-eth", coin_code: "eth", quote_currency: "USD", price: "2000", status: "fresh", source_count: 2,
  sources: ["a", "b"], as_of: "2026-09-22T11:59:00Z", expires_at: "2026-09-22T12:05:00Z", usable_for_quote: true,
  observations: [], ...extra,
});

test("the main figure is what is on chain, and ready to pay out is the backend's payable", () => {
  const [row] = homeBalanceRows([network([asset()])], named, [], [], NOW);
  assert.equal(row.onChain, "5.5", "custody: the treasury and the deposit addresses");
  // Neither the ledger's 9 nor the chain's 5.5: what the payout gates admit, fees and floors off.
  assert.equal(row.ready, "3.2");
  assert.equal(row.network, "Ethereum SEPOLIA");
  assert.equal(row.symbol, "ETH");
  assert.equal(row.gap, null, "nothing to say when the ledger counts it all");
});

test("a refused asset's row says why it is not ready to pay out, in the viewer's time", () => {
  const since = "2026-10-13T09:30:00Z";
  const [row] = homeBalanceRows([network([asset({
    symbol: "USDT", payable: "0", transfer_refusal: { code: "token_refuses_the_treasury", since },
  })])], named, [], [], NOW);
  assert.equal(row.ready, "0");
  assert.equal(row.refusal, `USDT refuses the treasury's own transfer since ${formatConsoleDateTime(since)}: its sweeps wait ` +
    "and its payouts fail. Settle it with the issuer; this lifts by itself once USDT accepts the treasury's own transfer again.");
  assert.equal(homeBalanceRows([network([asset()])], named, [], [], NOW)[0].refusal, null);
});

test("an unread treasury has no figure and says so; ready stays the backend's answer", () => {
  const [row] = homeBalanceRows([network([asset({ custody: null, counted: null, gap: null, gap_state: "not_read", payable: "0" })])], named, [], [rate()], NOW);
  assert.equal(row.onChain, null);
  assert.equal(row.usd, null);
  assert.equal(row.ready, "0");
  assert.deepEqual(row.gap, { text: "Not read yet", tone: "neutral", exact: null });
});

test("the gap reads in words: uncounted money, and the alarm when the ledger is above the chain", () => {
  const rows = homeBalanceRows([network([
    asset({ asset_id: "btc", symbol: "BTC", gap: "0.00136473", gap_state: "countable" }),
    asset({ asset_id: "eth", gap: "-0.5", gap_state: "negative" }),
  ])], named, [], [], NOW);
  assert.deepEqual(rows.map((row) => row.gap), [
    { text: "0.00136473 BTC not counted", tone: "warning", exact: "0.00136473 BTC" },
    { text: "The ledger counts 0.5 ETH more than the chain holds", tone: "negative", exact: "0.5 ETH" },
  ]);
});

test("staked money is shown apart: never in the on-chain figure, its USD or the gap", () => {
  const custody = asset().custody!;
  const [row] = homeBalanceRows([network([asset({ symbol: "TRX", custody: { ...custody, staked: "1000" } })])], named, [], [rate({ price: "0.25" })], NOW);
  assert.equal(row.onChain, "5.5");
  assert.equal(row.usd, "1.37");
  assert.equal(row.gap, null);
  assert.deepEqual(row.staked, { text: "1,000 TRX staked", title: "1000 TRX staked at the treasury: not spendable, and not in On chain" });
  assert.equal(homeBalanceRows([network([asset()])], named, [], [], NOW)[0].staked, null);
  const page = readFileSync(new URL("./Overview.vue", import.meta.url), "utf8");
  assert.match(page, /<div v-if="row\.staked" :title="row\.staked\.title" [^>]*>\{\{ row\.staked\.text \}\}<\/div>/);
});

test("a custody whose deposit history is still being read is flagged partial", () => {
  const complete = asset();
  const partial = asset({ custody: { ...complete.custody!, deposits_complete: false } });
  assert.equal(homeBalanceRows([network([complete])], named, [], [], NOW)[0].partial, false);
  assert.equal(homeBalanceRows([network([partial])], named, [], [], NOW)[0].partial, true);
});

test("the round-2 marker is gone: Home shows the gap line instead", () => {
  const page = readFileSync(new URL("./Overview.vue", import.meta.url), "utf8");
  assert.doesNotMatch(page, /uncounted|Top-ups sent straight/);
  assert.match(page, /row\.gap\.text/);
  assert.match(page, /<td class="px-4 py-2 text-right"><Amount :value="row\.ready" \/><\/td>/, "ready to pay out is the payable, as read");
  assert.match(page, /read\("\/admin\/api\/treasury"\)/);
  assert.doesNotMatch(page, /overview\/ledger/, "Home reads the ledger through the treasury read now");
});

test("arriving is exact, unknown when unread, and an asset only arriving still gets a row", () => {
  const rows = homeBalanceRows(
    [network([asset()])], named,
    [
      { blockchain_id: NET, chain_asset_id: "eth", symbol: "ETH", amount: "0.000000000000000001" },
      { blockchain_id: NET, chain_asset_id: "usdc", symbol: "USDC", amount: "2.5" },
    ],
    [], NOW, [{ id: "usdc", symbol: "USDC.e", coin_id: "coin-usdc" }],
  );
  assert.deepEqual(rows.map((row) => [row.symbol, row.arriving, row.onChain, row.ready]), [
    ["ETH", "0.000000000000000001", "5.5", "3.2"],
    ["USDC", "2.5", null, null],
  ]);
  assert.equal(homeBalanceRows([network([asset()])], named, null, [], NOW)[0].arriving, null);
  assert.equal(homeBalanceRows([network([asset()])], named, [], [], NOW)[0].arriving, "0");
});

test("a network the names read does not know keeps the treasury's own name", () => {
  const [row] = homeBalanceRows([network([asset()], { name: "Ethereum" })], [], [], [], NOW);
  assert.equal(row.network, "Ethereum");
});

test("USD is of the on-chain figure, exactly, and omitted when the rate is not eligible", () => {
  const usd = (entry: Rate, extra: Partial<TreasuryAsset> = {}) => homeBalanceRows([network([asset(extra)])], named, [], [entry], NOW)[0].usd;
  assert.equal(usd(rate()), "11,000");
  assert.equal(usd(rate({ price: "1" }), { custody: { ...asset().custody!, amount: "123456789.123456789012345678" } }), "123,456,789.12");
  assert.equal(usd(rate({ status: "disputed" })), null);
  assert.equal(usd(rate({ usable_for_quote: false })), null);
  assert.equal(usd(rate({ expires_at: "2026-09-22T11:00:00Z" })), null);
  assert.equal(usd(rate({ price: null })), null);
  // No coin code for the asset: the catalog's coin id finds the rate.
  const viaCatalog = homeBalanceRows([network([asset()])], [], [], [rate({ coin_code: "other" })], NOW, [{ id: "eth", coin_id: "coin-eth" }]);
  assert.equal(viaCatalog[0].usd, "11,000");
});

test("a network is delayed unless it is scanned, at the head, fresh, not failing and not halted", () => {
  const ok = { last_successful_scan_at: "2026-09-22T11:59:00Z", scanner_lag: "0", scanner_stale: false, halted_at: null, failing: false };
  assert.equal(networksDelayed([ok, ok]), 0);
  assert.equal(networksDelayed([ok, { ...ok, scanner_lag: "3" }]), 1);
  assert.equal(networksDelayed([{ ...ok, scanner_lag: null }, { ...ok, scanner_stale: true }, { ...ok, halted_at: "2026-09-22T10:00:00Z" }, { ...ok, last_successful_scan_at: null }]), 4);
  // A node slower than the run names last_error alone: the payout guard refuses, so Home does not say OK.
  assert.equal(networksDelayed([ok, { ...ok, failing: true }]), 1);
});

test("waiting time reads in minutes, hours or days", () => {
  assert.equal(waited("2026-09-22T11:18:00Z", NOW), "42 min");
  assert.equal(waited("2026-09-22T09:00:00Z", NOW), "3 h");
  assert.equal(waited("2026-09-19T12:00:00Z", NOW), "3 d");
  assert.equal(waited(null, NOW), "");
});
