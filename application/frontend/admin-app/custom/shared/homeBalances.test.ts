import assert from "node:assert/strict";
import test from "node:test";

import { formatConsoleDateTime } from "./consoleDate.js";
import {
  assetSymbol,
  attentionLines,
  homeBalanceRows,
  homeHero,
  latestRows,
  networkCards,
  networksDelayed,
  totalNote,
  dayCloses,
  pricedDays,
  treasuryDays,
  usdText,
  waited,
  type AttentionPayout,
  type Checkpoint,
  type LatestItem,
  type TreasuryRow,
} from "./homeBalances.js";
import type { Rate } from "./rates.js";
import type { TreasuryAsset, TreasuryNetwork } from "./treasuryCount.js";
import type { Shortfall } from "./treasuryReceive.js";

const NOW = Date.parse("2026-09-22T12:00:00Z");
const NET = "net";

function asset(extra: Partial<TreasuryAsset> = {}): TreasuryAsset {
  return {
    asset_id: "eth",
    symbol: "ETH",
    decimals: 18,
    custody: {
      amount: "5.5",
      treasury: "5",
      deposits: "0.5",
      deposits_complete: true,
      position: 100,
      block_hash: "0xabc",
      read_at: "2026-09-22T11:59:00Z",
      source: "node",
    },
    counted: "5",
    gap: "0",
    gap_state: "none",
    not_settled_reason: null,
    ledger: { confirmed: "9", held: "0", available: "9" },
    payable: "3.2",
    funding: { counted: true, reason: null, counted_since: "2026-09-20T10:00:00Z", last_count: null },
    ...extra,
  };
}

const network = (assets: TreasuryAsset[], extra: Partial<TreasuryNetwork> = {}): TreasuryNetwork => ({
  network_id: NET,
  name: "Ethereum",
  namespace: "eip155",
  assets,
  ...extra,
});
const named: TreasuryRow[] = [
  { blockchain_id: NET, chain_name: "Ethereum", network: "SEPOLIA", chain_asset_id: "eth", coin_code: "eth" },
];
const rate = (extra: Partial<Rate> = {}): Rate => ({
  coin_code: "eth",
  price: "2000",
  status: "fresh",
  as_of: "2026-09-22T11:59:00Z",
  expires_at: "2026-09-22T12:05:00Z",
  usable_for_quote: true,
  ...extra,
});

test("the main figure is what is on chain, and no row carries a fee-reduced figure", () => {
  const [row] = homeBalanceRows([network([asset()])], named, [], [], NOW);
  assert.equal(row.onChain, "5.5", "custody: the treasury and the deposit addresses");
  // A payout's own form is the one place that shows what it can take.
  assert.equal("ready" in row, false);
  assert.equal(row.network, "Ethereum SEPOLIA");
  assert.equal(row.symbol, "ETH");
  assert.equal(row.gap, null, "nothing to say when the ledger counts it all");
});

test("a refused asset's row says why its payouts are refused, in the viewer's time", () => {
  const since = "2026-10-13T09:30:00Z";
  const [row] = homeBalanceRows(
    [
      network([
        asset({
          symbol: "USDT",
          payable: "0",
          transfer_refusal: { code: "token_refuses_the_treasury", since },
        }),
      ]),
    ],
    named,
    [],
    [],
    NOW,
  );
  assert.equal(
    row.refusal,
    `USDT refuses the treasury's own transfer since ${formatConsoleDateTime(since)}: its sweeps wait ` +
      "and its payouts fail. Settle it with the issuer; this lifts by itself once USDT accepts the treasury's own transfer again.",
  );
  assert.equal(homeBalanceRows([network([asset()])], named, [], [], NOW)[0].refusal, null);
});

test("an unread treasury has no figure and says so", () => {
  const [row] = homeBalanceRows(
    [network([asset({ custody: null, counted: null, gap: null, gap_state: "not_read", payable: "0" })])],
    named,
    [],
    [rate()],
    NOW,
  );
  assert.equal(row.onChain, null);
  assert.equal(row.usd, null);
  assert.deepEqual(row.gap, { text: "Not read yet", tone: "neutral", exact: null });
});

test("the gap reads in words: uncounted money, and the alarm when the ledger is above the chain", () => {
  const rows = homeBalanceRows(
    [
      network([
        asset({ asset_id: "btc", symbol: "BTC", gap: "0.00136473", gap_state: "countable" }),
        asset({ asset_id: "eth", gap: "-0.5", gap_state: "negative" }),
      ]),
    ],
    named,
    [],
    [],
    NOW,
  );
  assert.deepEqual(
    rows.map((row) => row.gap),
    [
      { text: "0.00136473 BTC not counted", tone: "warning", exact: "0.00136473 BTC" },
      { text: "The ledger counts 0.5 ETH more than the chain holds", tone: "negative", exact: "0.5 ETH" },
    ],
  );
});

test("staked money is shown apart: never in the on-chain figure, its USD or the gap", () => {
  const custody = asset().custody!;
  const [row] = homeBalanceRows(
    [network([asset({ symbol: "TRX", custody: { ...custody, staked: "1000" } })])],
    named,
    [],
    [rate({ price: "0.25" })],
    NOW,
  );
  assert.equal(row.onChain, "5.5");
  assert.equal(row.usd, "1.37");
  assert.equal(row.gap, null);
  assert.deepEqual(row.staked, {
    text: "1,000 TRX staked",
    title: "1000 TRX staked at the treasury: not spendable, and not in On chain",
  });
  assert.equal(homeBalanceRows([network([asset()])], named, [], [], NOW)[0].staked, null);
  // Home's network strip shows it as its own line, with the long form as its title.
  const [card] = networkCards([row], [], null);
  assert.deepEqual(card.notes, [{ text: "1,000 TRX staked", tone: "neutral", title: row.staked!.title }]);
  assert.deepEqual(card.holds, ["5.5 TRX"]);
});

test("a custody whose deposit history is still being read is flagged partial", () => {
  const complete = asset();
  const partial = asset({ custody: { ...complete.custody!, deposits_complete: false } });
  assert.equal(homeBalanceRows([network([complete])], named, [], [], NOW)[0].partial, false);
  assert.equal(homeBalanceRows([network([partial])], named, [], [], NOW)[0].partial, true);
});

// A deposit confirmed after the reading shows at once, marked, never the reading's older figure.
test("a movement confirmed after the reading shows at once as verifying, valued and summed as on chain", () => {
  const read = asset();
  const moved = asset({ custody: { ...read.custody!, verifying: "105.5" } });
  const [row] = homeBalanceRows([network([moved])], named, [], [rate()], NOW);
  assert.deepEqual([row.onChain, row.verifying, row.usd], ["105.5", true, "211,000"]);
  const [card] = networkCards([row], [], null);
  assert.deepEqual(
    [card.value, card.holds, card.notes],
    ["≈ $211,000", ["105.5 ETH"], [{ text: "ETH: verifying", tone: "neutral" }]],
  );
  for (const settled of [read, asset({ custody: { ...read.custody!, verifying: null } })]) {
    const [plain] = homeBalanceRows([network([settled])], named, [], [], NOW);
    assert.deepEqual([plain.onChain, plain.verifying], ["5.5", false]);
  }
});

test("a network card names an uncounted gap as its own warning line", () => {
  const [card] = networkCards(
    homeBalanceRows(
      [network([asset({ asset_id: "btc", symbol: "BTC", gap: "0.001", gap_state: "countable" })])],
      named,
      [],
      [],
      NOW,
    ),
    [],
    null,
  );
  assert.deepEqual(card.notes, [{ text: "0.001 BTC not counted", tone: "warning", title: "0.001 BTC" }]);
});

test("the hero sums custody and customer addresses in dollars; an unpriced asset stays out and is named", () => {
  const rows = homeBalanceRows(
    [
      network([
        asset(),
        asset({
          asset_id: "xrp",
          symbol: "XRP",
          payable: "10",
          custody: { ...asset().custody!, amount: "984.4", deposits: "0" },
        }),
      ]),
    ],
    named,
    [],
    [rate()],
    NOW,
  );
  assert.deepEqual(homeHero(rows), { total: "≈ $11,000", deposits: "≈ $1,000", unpriced: ["XRP"], single: [] });
  assert.deepEqual(homeHero([]), { total: "—", deposits: "—", unpriced: [], single: [] });
  // Money held with no price has unknown dollars, never "≈ $0"; nothing held is zero.
  const unpriced = homeBalanceRows([network([asset({ payable: "0" })])], named, [], [], NOW);
  assert.deepEqual(homeHero(unpriced), { total: "—", deposits: "—", unpriced: ["ETH"], single: [] });
  assert.equal(usdText("17850.99"), "≈ $17,850", "whole dollars, never rounded up");
  assert.equal(usdText("0.4"), "< $1");
});

test("the hero names what it leaves out only behind its mark: no helper line, no Ready row, prices on testnet in the note", () => {
  assert.equal(totalNote({ unpriced: [], single: [] }, true), "", "every coin priced: no mark, not even on testnet");
  assert.equal(
    totalNote({ unpriced: ["TRX"], single: [] }, false),
    "TRX has no price, so its value is left out of the total.",
  );
  assert.equal(
    totalNote({ unpriced: ["USDC", "TRX", "XRP"], single: [] }, true),
    "USDC, TRX and XRP have no price, so their value is left out of the total. The rest is at mainnet prices.",
  );
  assert.equal(totalNote({ unpriced: [], single: ["BNB"] }, false), "BNB is priced from one source.");
  assert.equal(
    totalNote({ unpriced: ["TRX"], single: ["BNB", "SOL"] }, true),
    "TRX has no price, so its value is left out of the total. BNB and SOL are priced from one source. The rest is at mainnet prices.",
  );
  assert.equal(totalNote({ unpriced: [], single: ["BNB"] }, true), "BNB is priced from one source. At mainnet prices.");
});

test("usd text keeps whole dollars", () => {
  assert.equal(usdText("0.4"), "< $1");
  assert.equal(usdText("0"), "≈ $0");
  assert.equal(usdText(null), "—");
});

test("a network's word is only for the exception: halted, short, or a scanner off the head; healthy is a grey check", () => {
  const rows = homeBalanceRows([network([asset()])], named, [], [rate()], NOW);
  const ok = {
    blockchain_id: NET,
    last_successful_scan_at: "2026-09-22T11:59:00Z",
    scanner_lag: "0",
    scanner_stale: false,
    halted_at: null,
    failing: false,
  };
  const short = [
    { network_id: NET, asset_id: "eth", symbol: "ETH", queued: "4", queued_count: 1, payable: "3.2", shortfall: "0.8" },
  ];
  const word = (point: Checkpoint | undefined, shortfalls: typeof short | null) => {
    const [card] = networkCards(rows, point ? [point] : [], shortfalls);
    return [card.word, card.tone];
  };
  assert.deepEqual(word(ok, null), ["", "ok"]);
  assert.deepEqual(word(ok, short), ["Short", "warn"]);
  assert.deepEqual(word({ ...ok, halted_at: "2026-09-22T10:00:00Z" }, short), ["Halted", "bad"]);
  assert.deepEqual(word({ ...ok, scanner_stale: true }, null), ["Stalled", "warn"]);
  assert.deepEqual(word(undefined, null), ["Stalled", "warn"], "a network no scanner reported is not called healthy");
  const [card] = networkCards(rows, [ok], null);
  assert.equal(card.name, "Ethereum Sepolia");
  assert.equal(card.value, "≈ $11,000");
  // In the order of the names people read, case aside: a byte order puts "BNB" before "Bitcoin".
  const both = homeBalanceRows(
    [
      network([asset()], { network_id: "bsc" }),
      network([asset({ asset_id: "btc", symbol: "BTC" })], { network_id: "btcnet" }),
    ],
    [
      {
        blockchain_id: "bsc",
        chain_name: "BNB Smart Chain",
        network: "TESTNET",
        chain_asset_id: "eth",
        coin_code: "bnb",
      },
      { blockchain_id: "btcnet", chain_name: "Bitcoin", network: "SIGNET", chain_asset_id: "btc", coin_code: "btc" },
    ],
    [],
    [],
    NOW,
  );
  assert.deepEqual(
    networkCards(both, [], null).map((entry) => entry.name),
    ["Bitcoin Signet", "BNB Smart Chain Testnet"],
  );
});

test("a shortfall is one line with Top up for the key holder, and the words to ask otherwise", () => {
  const short: Shortfall = {
    network_id: NET,
    asset_id: "btc",
    symbol: "BTC",
    queued: "0.0085",
    queued_count: 1,
    payable: "0.0081",
    shortfall: "0.0004",
  };
  const waiting: AttentionPayout = {
    id: "w1",
    blockchain_id: NET,
    chain_asset_id: "btc",
    status: "queued",
    amount: "0.0085",
    chain_name: "Bitcoin",
    network: "SIGNET",
  };
  const failed: AttentionPayout = { ...waiting, id: "w2", chain_asset_id: "eth", status: "failed", amount: "0.4" };
  const build = (canTopUp: boolean, shortfalls: Shortfall[] | null) =>
    attentionLines({
      shortfalls,
      canTopUp,
      payouts: [waiting, failed],
      coinOf: (id) => (id === "btc" ? "coin-btc" : undefined),
      symbolOf: (id) => id.toUpperCase(),
      payoutHref: (id) => `/p/${id}`,
      payoutsHref: "/p",
    });
  const [line, other] = build(true, [short]);
  assert.deepEqual(line, {
    key: "short:btc",
    what: "Bitcoin payout waiting",
    short: "0.0004 BTC short",
    detail: "",
    href: "/p/w1",
    tone: "warn",
    topUp: `/receive?coin=coin-btc&network=${NET}`,
    ask: false,
  });
  assert.deepEqual([other.what, other.detail, other.href, other.tone], ["Payout failed", "0.4 ETH", "/p/w2", "bad"]);
  const [asked] = build(false, [short]);
  assert.equal(asked.topUp, null);
  assert.equal(asked.ask, true);
  // Without the shortfall (no balances key) the waiting payout is still a line, with no amount short.
  assert.deepEqual(
    build(true, null).map((entry) => entry.what),
    ["Payout waiting", "Payout failed"],
  );
  assert.equal(build(true, [{ ...short, queued_count: 3 }])[0].what, "3 Bitcoin payouts waiting");
  assert.equal(build(true, [{ ...short, queued_count: 3 }])[0].href, "/p", "several payouts lead to the list");
});

test("payouts waiting for approval are one line first, with the oldest wait, leading to the list on To approve", () => {
  const now = Date.parse("2026-12-03T10:00:00Z");
  const build = (approval: { waiting: number; oldest: string | null } | null | undefined, payoutsHref = "/p") =>
    attentionLines({
      shortfalls: null,
      canTopUp: false,
      approval,
      now,
      coinOf: () => undefined,
      symbolOf: () => "",
      payoutHref: (id) => `/p/${id}`,
      payoutsHref,
      payouts: [
        {
          id: "w2",
          blockchain_id: NET,
          chain_asset_id: "eth",
          status: "failed",
          amount: "0.4",
          chain_name: "Ethereum",
          network: "SEPOLIA",
        },
      ],
    });
  const [line, failed] = build({ waiting: 1, oldest: "2026-12-03T08:00:00Z" });
  assert.deepEqual(
    [line.key, line.what, line.href, line.tone, line.topUp, line.ask],
    ["approval", "Payout to approve", "/p?status=needs_approval", "warn", null, false],
  );
  assert.match(line.detail, /^Oldest requested 2 h ago$/);
  assert.equal(failed.what, "Payout failed");
  assert.equal(build({ waiting: 3, oldest: null })[0].what, "3 payouts to approve");
  assert.equal(build({ waiting: 3, oldest: null })[0].detail, "");
  for (const none of [null, undefined, { waiting: 0, oldest: null }]) {
    assert.deepEqual(
      build(none).map((entry) => entry.what),
      ["Payout failed"],
      JSON.stringify(none),
    );
  }
  assert.equal(build({ waiting: 1, oldest: null }, "")[0].href, "", "no list link without the payouts page");
});

test("a payout line takes the unit its attention read names, though Home holds no balance or catalog row for it", () => {
  const failed: AttentionPayout = {
    id: "w9",
    blockchain_id: NET,
    chain_asset_id: "unheld",
    status: "failed",
    amount: "2",
    chain_name: "Solana",
    network: "DEVNET",
    symbol: "USDC",
  };
  const lines = (payout: AttentionPayout) =>
    attentionLines({
      shortfalls: null,
      canTopUp: false,
      payouts: [payout],
      coinOf: () => undefined,
      symbolOf: () => "",
      payoutHref: (id) => `/p/${id}`,
      payoutsHref: "/p",
    });
  assert.equal(lines(failed)[0].detail, "2 USDC");
  assert.equal(lines({ ...failed, symbol: null })[0].detail, "2", "with no unit anywhere the amount stands alone");
});

test("a payout line's unit comes from the asset catalog when the balances could not be read", () => {
  const rows = homeBalanceRows([network([asset()])], named, [], [], NOW);
  const catalog = [
    { id: "eth", symbol: "ETH" },
    { id: "usdc", symbol: "USDC" },
  ];
  assert.equal(assetSymbol("eth", rows, []), "ETH");
  assert.equal(assetSymbol("usdc", rows, catalog), "USDC");
  assert.equal(assetSymbol("usdc", [], catalog), "USDC");
  assert.equal(assetSymbol("btc", [], catalog), "");
});

test("Latest is newest first, six at most, money in signed + and out −, with the S words", () => {
  const item = (id: string, at: string, extra: Partial<LatestItem> = {}): LatestItem => ({
    id,
    network_id: NET,
    chain_name: "Tron",
    network: "NILE",
    symbol: "USDT",
    amount: "120",
    state: "confirming",
    at,
    ...extra,
  });
  const rows = latestRows(
    [
      { kind: "payment", item: item("p1", "2026-09-22T11:59:00Z") },
      {
        kind: "payout",
        item: item("w1", "2026-09-22T10:00:00Z", {
          chain_name: "Bitcoin",
          network: "SIGNET",
          symbol: "BTC",
          amount: "0.0085",
          state: "queued",
          waiting_for_funds: true,
        }),
      },
      { kind: "payout", item: item("w2", "2026-09-22T09:00:00Z", { state: "confirmed" }) },
      {
        kind: "sweep",
        item: item("s1", "2026-09-22T08:00:00Z", {
          amount: "12.5",
          state: "confirmed",
          sent: true,
          title: "Ethereum Sepolia",
        }),
      },
      ...["a", "b", "c"].map((id) => ({
        kind: "payment" as const,
        item: item(id, "2026-09-21T00:00:00Z", { state: "reverted" }),
      })),
    ],
    NOW,
  );
  assert.equal(rows.length, 6);
  assert.deepEqual(
    rows.slice(0, 4).map((row) => [row.type, row.network, row.word, row.tone, row.amount, row.ago]),
    [
      ["Payment", "Tron Nile", "Confirming", "ok", "+120 USDT", "1 min ago"],
      ["Payout", "Bitcoin Signet", "Waiting for funds", "warn", "−0.0085 BTC", "2 h ago"],
      ["Payout", "Tron Nile", "Confirmed", "good", "−120 USDT", "3 h ago"],
      ["Sweep", "Ethereum Sepolia", "Done", "good", "12.5 USDT", "4 h ago"],
    ],
  );
  assert.equal(rows[4].word, "Reverted");
  // No page key: plain rows.
  assert.ok(rows.every((row) => row.href === ""));
});

test("the treasury's own movement in is a Top-up and one out is Treasury; each row opens its page only for its key", () => {
  const item = (id: string, amount: string, at: string): LatestItem => ({
    id,
    network_id: NET,
    chain_name: "Tron",
    network: "NILE",
    symbol: "TRX",
    amount,
    state: "confirmed",
    at,
  });
  const rows = latestRows(
    [
      { kind: "treasury", item: item("t1", "100", "2026-09-22T11:59:00Z") },
      { kind: "treasury", item: item("t2", "-0.05", "2026-09-22T11:58:00Z") },
      {
        kind: "sweep",
        item: { ...item("s1", "0", "2026-09-22T11:57:00Z"), amount: null, state: "queued", waiting_code: "gas_top_up" },
      },
    ],
    NOW,
    (kind, entry) => (kind === "sweep" ? "" : `/resource/${kind}/${entry.id}`),
  );
  assert.deepEqual(
    rows.map((row) => [row.type, row.amount, row.word, row.href]),
    [
      ["Top-up", "+100 TRX", "Confirmed", "/resource/treasury/t1"],
      ["Treasury", "−0.05 TRX", "Confirmed", "/resource/treasury/t2"],
      ["Sweep", "", "Waiting for gas", ""],
    ],
  );
});

test("the treasury's month leaves out an unprovable network and a coin never closed, with no line naming them", () => {
  const days = ["2026-09-20", "2026-09-21"];
  const closes = dayCloses(days, [
    { coin: "c-eth", day: "2026-09-20", price: "2000" },
    { coin: "c-eth", day: "2026-09-21", price: "2100" },
    { coin: "c-btc", day: "2026-09-21", price: "90000" },
  ]);
  const values = treasuryDays(
    [
      { network_id: NET, asset_id: "eth", coin: "c-eth", provable: true, amounts: ["1", "2"] },
      { network_id: NET, asset_id: "xrp", coin: "c-xrp", provable: true, amounts: ["0", "5"] },
      { network_id: "btcnet", asset_id: "btc", coin: "c-btc", provable: false, amounts: null },
    ],
    days,
    closes,
  );
  // Each day at its own close: never today's price for yesterday.
  assert.deepEqual(values, [
    { usd: 2000, from: null },
    { usd: 4200, from: null },
  ]);
});

test("a treasury none of whose coins was ever closed, as while rates are off, has unknown dollars, never a zero line", () => {
  const days = ["2026-09-20", "2026-09-21"];
  const held = [{ network_id: NET, asset_id: "eth", coin: "c-eth", provable: true, amounts: ["1", "2"] }];
  assert.deepEqual(treasuryDays(held, days, dayCloses(days, [])), [null, null]);
  assert.deepEqual(pricedDays(days, treasuryDays(held, days, dayCloses(days, []))).days, []);
  // One coin closed is enough: the rest is left out, as the total leaves an unpriced coin out.
  const closes = dayCloses(days, [{ coin: "c-xrp", day: "2026-09-20", price: "2" }]);
  const mixed = [...held, { network_id: NET, asset_id: "xrp", coin: "c-xrp", provable: true, amounts: ["0", "0"] }];
  assert.deepEqual(treasuryDays(mixed, days, closes), [
    { usd: 0, from: null },
    { usd: 0, from: null },
  ]);
});

test("a day with no close of its own carries the last earlier one and names its day; before a first close it is unknown", () => {
  const days = ["2026-09-19", "2026-09-20", "2026-09-21", "2026-09-22"];
  const closes = dayCloses(days, [
    // Before the window: the first days carry it.
    { coin: "c-eth", day: "2026-09-10", price: "1800" },
    { coin: "c-eth", day: "2026-09-21", price: "2000" },
    { coin: "c-xrp", day: "2026-09-21", price: "2" },
  ]);
  assert.deepEqual(closes.get("c-xrp"), [
    null,
    null,
    { price: "2", day: "2026-09-21" },
    { price: "2", day: "2026-09-21" },
  ]);
  const held = (xrp: string[]) =>
    treasuryDays(
      [
        { network_id: NET, asset_id: "eth", coin: "c-eth", provable: true, amounts: ["1", "1", "1", "1"] },
        { network_id: NET, asset_id: "xrp", coin: "c-xrp", provable: true, amounts: xrp },
      ],
      days,
      closes,
    );
  const values = held(["10", "10", "10", "10"]);
  assert.deepEqual(values, [null, null, { usd: 2020, from: null }, { usd: 2020, from: "2026-09-21" }]);
  assert.deepEqual(pricedDays(days, values), {
    days: ["2026-09-21", "2026-09-22"],
    usd: [2020, 2020],
    from: [null, "2026-09-21"],
  });
  // Nothing held needs no price: a day it held none is known, the oldest carried close named.
  const later = held(["0", "10", "10", "10"]);
  assert.deepEqual(later[0], { usd: 1800, from: "2026-09-10" });
  // A chart draws after the last unknown day, never across one.
  assert.deepEqual(pricedDays(days, later).days, ["2026-09-21", "2026-09-22"]);
  assert.deepEqual(pricedDays(days, [null, null, null, null]), { days: [], usd: [], from: [] });
});

test("arriving is exact, unknown when unread, and an asset only arriving still gets a row", () => {
  const rows = homeBalanceRows(
    [network([asset()])],
    named,
    [
      { blockchain_id: NET, chain_asset_id: "eth", symbol: "ETH", amount: "0.000000000000000001" },
      { blockchain_id: NET, chain_asset_id: "usdc", symbol: "USDC", amount: "2.5" },
    ],
    [],
    NOW,
    [{ id: "usdc", symbol: "USDC.e", coin_id: "coin-usdc", coin_code: "usdc" }],
  );
  assert.deepEqual(
    rows.map((row) => [row.symbol, row.arriving, row.onChain]),
    [
      ["ETH", "0.000000000000000001", "5.5"],
      ["USDC", "2.5", null],
    ],
  );
  assert.equal(homeBalanceRows([network([asset()])], named, null, [], NOW)[0].arriving, null);
  assert.equal(homeBalanceRows([network([asset()])], named, [], [], NOW)[0].arriving, "0");
});

test("a network the names read does not know keeps the treasury's own name", () => {
  const [row] = homeBalanceRows([network([asset()], { name: "Ethereum" })], [], [], [], NOW);
  assert.equal(row.network, "Ethereum");
});

test("USD is of the on-chain figure, exactly, and omitted when the rate is no price", () => {
  const usd = (entry: Rate, extra: Partial<TreasuryAsset> = {}) =>
    homeBalanceRows([network([asset(extra)])], named, [], [entry], NOW)[0].usd;
  assert.equal(usd(rate()), "11,000");
  assert.equal(
    usd(rate({ price: "1" }), { custody: { ...asset().custody!, amount: "123456789.123456789012345678" } }),
    "123,456,789.12",
  );
  assert.equal(usd(rate({ status: "disputed" })), null);
  assert.equal(usd(rate({ status: "stale" })), null);
  assert.equal(usd(rate({ status: "degraded", price: "2001" })), "11,005.5", "one source is still a price");
  assert.equal(usd(rate({ expires_at: "2026-09-22T11:00:00Z" })), null);
  assert.equal(usd(rate({ price: null })), null);
  // No treasury row names the asset's coin: the console's catalog does, by code.
  const viaCatalog = homeBalanceRows([network([asset()])], [], [], [rate({ coin_code: "other" }), rate()], NOW, [
    { id: "eth", coin_id: "coin-eth", coin_code: "eth" },
  ]);
  assert.equal(viaCatalog[0].usd, "11,000");
  assert.equal(
    homeBalanceRows([network([asset()])], [], [], [rate()], NOW, [{ id: "eth", coin_id: "coin-eth" }])[0].usd,
    null,
    "a coin id alone joined a rate",
  );
});

// USDC had one fresh source as often as two, and the In custody figure swung by its 9,990.
test("a price from one source is counted in the total and named beside it, never dropped", () => {
  const usdc: TreasuryRow = {
    blockchain_id: NET,
    chain_name: "Ethereum",
    network: "SEPOLIA",
    chain_asset_id: "usdc",
    coin_code: "usdc",
  };
  const held = (rates: Rate[]) =>
    homeBalanceRows(
      [
        network([
          asset(),
          asset({
            asset_id: "usdc",
            symbol: "USDC",
            payable: "9990",
            custody: { ...asset().custody!, amount: "9990", deposits: "0" },
          }),
        ]),
      ],
      [...named, usdc],
      [],
      rates,
      NOW,
    );
  const single = held([rate(), rate({ coin_code: "usdc", price: "0.9998", status: "degraded" })]);
  assert.deepEqual(
    homeHero(single),
    { total: "≈ $20,988", deposits: "≈ $1,000", unpriced: [], single: ["USDC"] },
    "11,000 for the ETH and 9,988.002 for the USDC",
  );
  assert.equal(single.find((row) => row.key === "usdc")?.single, true);
  assert.equal(totalNote(homeHero(single), false), "USDC is priced from one source.");
  // Two sources: counted the same, and nothing to say.
  const fresh = homeHero(held([rate(), rate({ coin_code: "usdc", price: "0.9998" })]));
  assert.deepEqual([fresh.total, fresh.single, totalNote(fresh, false)], ["≈ $20,988", [], ""]);
  // A stale price is no price: left out and named as before.
  const stale = homeHero(held([rate(), rate({ coin_code: "usdc", price: "0.9998", status: "stale" })]));
  assert.deepEqual([stale.total, stale.unpriced, stale.single], ["≈ $11,000", ["USDC"], []]);
});

test("a network is delayed unless it is scanned, at the head, fresh, not failing and not halted", () => {
  const ok = {
    last_successful_scan_at: "2026-09-22T11:59:00Z",
    scanner_lag: "0",
    scanner_stale: false,
    halted_at: null,
    failing: false,
  };
  assert.equal(networksDelayed([ok, ok]), 0);
  assert.equal(networksDelayed([ok, { ...ok, scanner_lag: "3" }]), 1);
  assert.equal(
    networksDelayed([
      { ...ok, scanner_lag: null },
      { ...ok, scanner_stale: true },
      { ...ok, halted_at: "2026-09-22T10:00:00Z" },
      { ...ok, last_successful_scan_at: null },
    ]),
    4,
  );
  // A node slower than the run names last_error alone: the payout guard refuses, so Home does not say OK.
  assert.equal(networksDelayed([ok, { ...ok, failing: true }]), 1);
});

test("waiting time reads in minutes, hours or days", () => {
  assert.equal(waited("2026-09-22T11:18:00Z", NOW), "42 min");
  assert.equal(waited("2026-09-22T09:00:00Z", NOW), "3 h");
  assert.equal(waited("2026-09-19T12:00:00Z", NOW), "3 d");
  assert.equal(waited(null, NOW), "");
});

// Latest's Sweeps tab reads a sweep's words as its network page does (sweepMark), never a pass state.
test("a sweep in Latest reads as on its network page: Sweeping, Done, Failed or Cancelled", () => {
  const sweep = (state: string, extra: Partial<LatestItem> = {}) =>
    latestRows(
      [
        {
          kind: "sweep",
          item: {
            id: "s",
            network_id: NET,
            chain_name: "Tron",
            network: "NILE",
            symbol: "TRX",
            amount: "5",
            state,
            at: "2026-09-22T11:00:00Z",
            ...extra,
          },
        },
      ],
      NOW,
    )[0];
  assert.deepEqual(
    ["signing", "confirming"].map((state) => sweep(state).word),
    ["Sweeping", "Sweeping"],
  );
  assert.deepEqual(
    [sweep("failed", { failure_code: "sweep_stale" }).word, sweep("failed", { failure_code: "sweep_stale" }).icon],
    ["Cancelled", "failed"],
  );
  assert.deepEqual([sweep("failed", { sent: true, failure_code: "protocol_execution_failed" }).word], ["Failed"]);
  assert.equal(sweep("confirmed").amount, "5 TRX", "a sweep's amount carries no sign: it stays in custody");
});
