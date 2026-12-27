import assert from "node:assert/strict";
import test from "node:test";

import { HISTORY_UNCERTIFIABLE, historyText, networkStatus } from "./chainStatus.js";
import { homeBalanceRows, type TreasuryRow } from "../shared/homeBalances.js";
import {
  assetFigures,
  attentionLines,
  confirmationsText,
  lastBlock,
  lastSweepText,
  networkHero,
  networkMark,
  scannerText,
  sweepingText,
  sweepWaiting,
  type AttentionInput,
} from "./networkPage.js";
import type { Rate } from "../shared/rates.js";
import type { SweepAsset, SweepState } from "../shared/sweeps.js";
import type { TreasuryAsset, TreasuryNetwork } from "../shared/treasuryCount.js";

const NOW = Date.parse("2026-11-21T12:04:00Z");
const NET = "net-btc";
const live = {
  last_successful_scan_at: "2026-11-21T12:03:51Z",
  scanner_stale: false,
  scanner_lag: "0",
  halted_at: null,
  next_position: "331813",
};
const COUNTER = { permissions: ["custom:treasury.count"] };

function asset(extra: Partial<TreasuryAsset> = {}): TreasuryAsset {
  return {
    asset_id: "btc",
    symbol: "BTC",
    decimals: 8,
    custody: {
      amount: "0.00852",
      treasury: "0.0081",
      deposits: "0.00042",
      deposits_complete: true,
      position: 100,
      block_hash: "00ab",
      read_at: "2026-11-21T12:00:00Z",
      source: "node",
    },
    counted: "0.0081",
    gap: "0",
    gap_state: "none",
    not_settled_reason: null,
    ledger: { confirmed: "0.0093", held: "0.0002", available: "0.0091" },
    // Distinct from the treasury, the ledger and custody, so the hero cannot show the wrong one unseen.
    payable: "0.0079",
    funding: { counted: true, reason: null, counted_since: "2026-11-01T10:00:00Z", last_count: null },
    ...extra,
  };
}
const network = (assets: TreasuryAsset[]): TreasuryNetwork => ({
  network_id: NET,
  name: "Bitcoin",
  namespace: "bip122",
  assets,
});

test("the status word is for the exception, worst first; short of a payout sits under a failure and over a slow scanner", () => {
  const status = (checkpoint: Record<string, unknown> | undefined, history = "completed") =>
    networkStatus(checkpoint, history, NOW);
  assert.deepEqual(networkMark(status(live), false), { word: "", tone: "ok", quiet: "Healthy" });
  assert.deepEqual(networkMark(status(live), true), { word: "Short", tone: "warn", quiet: "" });
  assert.deepEqual(networkMark(status({ ...live, halted_at: "2026-11-21T11:00:00Z" }), true), {
    word: "Halted",
    tone: "bad",
    quiet: "",
  });
  assert.deepEqual(networkMark(status(live, "failed"), true), { word: "History failed", tone: "bad", quiet: "" });
  assert.deepEqual(networkMark(status({ ...live, scanner_lag: "12" }), false), {
    word: "12 blocks behind",
    tone: "warn",
    quiet: "",
  });
  assert.deepEqual(networkMark(status({ ...live, scanner_stale: true }), true), {
    word: "Short",
    tone: "warn",
    quiet: "",
  });
  // Home's word for a scanner that stopped; one that never scanned is not running.
  assert.deepEqual(networkMark(status({ ...live, scanner_stale: true }), false), {
    word: "Stalled",
    tone: "warn",
    quiet: "",
  });
  assert.deepEqual(networkMark(status({ ...live, last_successful_scan_at: null }), false), {
    word: "Not running",
    tone: "warn",
    quiet: "",
  });
  assert.deepEqual(networkMark(status(undefined), false), { word: "Not running", tone: "warn", quiet: "" });
  // A history the network cannot prove is how it is, not a failure: a grey check that says so to a screen reader.
  assert.deepEqual(networkMark(networkStatus(live, "failed", NOW, HISTORY_UNCERTIFIABLE), false), {
    word: "",
    tone: "ok",
    quiet: "History not provable",
  });
  assert.equal(networkMark(null, true), null, "an unread status is no status");
});

test("Details reads the scanner, its last block, the confirmations and the history in a word or two", () => {
  assert.equal(scannerText(live, NOW), "At head");
  assert.equal(scannerText({ ...live, scanner_lag: "1" }, NOW), "1 block behind");
  assert.equal(scannerText({ ...live, scanner_lag: "12345" }, NOW), "12,345 blocks behind");
  assert.equal(scannerText({ ...live, halted_at: "2026-11-21T11:00:00Z" }, NOW), "Halted");
  assert.equal(scannerText({ ...live, scanner_stale: true }, NOW), "Stalled");
  assert.equal(scannerText({ ...live, last_successful_scan_at: null }, NOW), "Never scanned");
  assert.equal(scannerText(undefined, NOW), "Not running");
  assert.equal(lastBlock(live), "331,812");
  assert.equal(lastBlock({ next_position: "9007199254740994" }), "9,007,199,254,740,993");
  for (const next of ["0", null, undefined, "x"]) assert.equal(lastBlock({ next_position: next }), "—", String(next));
  assert.equal(lastBlock(undefined), "—");
  assert.equal(confirmationsText({ required_confirmation_count: 6 }), "6");
  assert.equal(confirmationsText({ required_confirmation_count: null }), "—");
  assert.equal(confirmationsText(null), "—");
  assert.equal(historyText("completed"), "Complete");
  assert.equal(historyText("pending_backfill"), "Pending backfill");
  assert.equal(historyText("failed", "history_enrollment_failed"), "Failed");
  assert.equal(historyText("failed", HISTORY_UNCERTIFIABLE), "Not provable");
  assert.equal(historyText(undefined), "—");
});

const rate = (coin: string, price: string): Rate => ({
  coin_code: coin,
  price,
  status: "fresh",
  as_of: "2026-11-21T12:00:00Z",
  expires_at: "2026-11-21T12:10:00Z",
  usable_for_quote: true,
});

test("one asset's network counts in its own units; several count in dollars at today's prices, an unpriced one behind the mark", () => {
  const single = networkHero(network([asset()]), [], true);
  assert.deepEqual(single, { total: "0.00852 BTC", deposits: "0.00042 BTC", helper: "", note: "", single: true });
  // Staked money is not in custody: the tile's one helper line says it.
  assert.equal(
    networkHero(network([asset({ symbol: "TRX", custody: { ...asset().custody!, staked: "12" } })]), [], false).helper,
    "12 TRX staked",
  );
  // Unread custody is a dash, never 0.
  assert.deepEqual(networkHero(network([asset({ custody: null })]), [], true), {
    total: "—",
    deposits: "—",
    helper: "",
    note: "",
    single: true,
  });

  const eth = asset({
    asset_id: "eth",
    symbol: "ETH",
    custody: { ...asset().custody!, amount: "2", deposits: "0.5" },
    payable: "1",
  });
  const usdt = asset({
    asset_id: "usdt",
    symbol: "USDT",
    custody: { ...asset().custody!, amount: "500", deposits: "20" },
    payable: "480",
  });
  const dai = asset({
    asset_id: "dai",
    symbol: "DAI",
    custody: { ...asset().custody!, amount: "7", deposits: "0" },
    payable: "7",
  });
  const named: TreasuryRow[] = ["eth", "usdt", "dai"].map((id) => ({
    blockchain_id: NET,
    chain_name: "Ethereum",
    network: "SEPOLIA",
    chain_asset_id: id,
    coin_code: id,
  }));
  const rows = homeBalanceRows([network([eth, usdt, dai])], named, null, [rate("eth", "3000"), rate("usdt", "1")], NOW);
  assert.deepEqual(networkHero(network([eth, usdt, dai]), rows, true), {
    total: "≈ $6,500",
    deposits: "≈ $1,520",
    helper: "",
    single: false,
    note: "DAI has no price, so its value is left out of the total. The rest is at mainnet prices.",
  });
  assert.equal(
    networkHero(
      network([eth, usdt]),
      rows.filter((row) => row.key !== "dai"),
      true,
    ).note,
    "",
  );
  // A movement confirmed after the reading: the figure past it, said to be verifying beside what is staked.
  const moved = asset({ symbol: "TRX", custody: { ...asset().custody!, verifying: "0.01852", staked: "12" } });
  assert.deepEqual(
    [networkHero(network([moved]), [], true).total, networkHero(network([moved]), [], true).helper],
    ["0.01852 TRX", "Verifying · 12 TRX staked"],
  );
  assert.deepEqual(networkHero(null, [], true), { total: "—", deposits: "—", helper: "", note: "", single: false });
});

test("an asset's row shows what is on chain, the ledger only where it differs, and its notes as one", () => {
  const notes = [
    { text: "TRX top-ups count by themselves.", warn: false },
    { text: "TRX payouts are refused.", warn: true },
  ];
  const same = assetFigures(
    asset({
      symbol: "TRX",
      custody: { ...asset().custody!, amount: "100" },
      ledger: { confirmed: "100.0", held: "0", available: "100" },
    }),
    notes,
  );
  assert.deepEqual(same, {
    onChain: "100 TRX",
    ledger: "",
    note: "TRX top-ups count by themselves. TRX payouts are refused.",
    warn: true,
  });
  const apart = assetFigures(
    asset({
      symbol: "TRX",
      custody: { ...asset().custody!, amount: "100" },
      ledger: { confirmed: "84.6", held: "0", available: "84.6" },
    }),
    [],
  );
  assert.deepEqual([apart.onChain, apart.ledger, apart.note, apart.warn], ["100 TRX", "84.6 TRX", "", false]);
  // A movement confirmed after the reading: the figure past it, the ledger against that, and the word first.
  const moved = assetFigures(
    asset({
      symbol: "TRX",
      custody: { ...asset().custody!, amount: "84.6", verifying: "100" },
      ledger: { confirmed: "100", held: "0", available: "100" },
    }),
    notes,
  );
  assert.deepEqual(moved, {
    onChain: "100 TRX",
    ledger: "",
    note: "Verifying. TRX top-ups count by themselves. TRX payouts are refused.",
    warn: true,
  });
  // Unread custody: a dash, and no difference to claim.
  assert.deepEqual(assetFigures(asset({ custody: null }), []).ledger, "");
});

const base = (extra: Partial<AttentionInput> = {}): AttentionInput => ({
  adminUser: COUNTER,
  checkpoint: live,
  history: { status: "completed" },
  shortfalls: [],
  queued: [],
  canTopUp: true,
  coinOf: (id) => (id === "btc" ? "coin-btc" : undefined),
  custody: network([asset()]),
  sweep: null,
  openCases: 0,
  keyMismatches: [],
  symbolOf: (id) => (id === "usdt" ? "USDT" : ""),
  unreadable: [],
  hrefs: {
    payout: (id) => `/p/${id}`,
    payouts: "/payouts",
    cases: (tab) => `/cases?tab=${tab}`,
    transaction: (hash) => `https://explorer/${hash}`,
  },
  ...extra,
});
const short = {
  network_id: NET,
  asset_id: "btc",
  symbol: "BTC",
  queued: "0.0085",
  queued_count: 1,
  payable: "0.0081",
  shortfall: "0.0004",
};

test("a payout the treasury cannot fund is one line with Top up, or a note to ask an admin; one payout links to itself", () => {
  const [line] = attentionLines(base({ shortfalls: [short], queued: [{ id: "refund-2291", chain_asset_id: "btc" }] }));
  assert.deepEqual(line, {
    key: "short:btc",
    what: "Payout waiting",
    short: "0.0004 BTC short",
    detail: "",
    href: "/p/refund-2291",
    tone: "warn",
    topUp: `/receive?coin=coin-btc&network=${NET}`,
  });
  const asked = attentionLines(base({ shortfalls: [{ ...short, queued_count: 3 }], canTopUp: false }))[0];
  assert.equal(asked.what, "3 payouts waiting");
  assert.equal(asked.href, "/payouts");
  assert.equal(asked.topUp, null, "without the key no Top up, and the page asks an admin");
});

test("a transaction the scanner cannot read links to its explorer page, and may be skipped unless it is proven ours", () => {
  const stranger = { position: "72441760", block: "b1", transaction: "t1", ours: false };
  const unsure = { ...stranger, transaction: "t3", ours: null };
  const lines = attentionLines(
    base({
      unreadable: [stranger, { ...stranger, transaction: "t2", ours: true }, unsure],
    }),
  );
  assert.deepEqual(lines.slice(0, 3), [
    {
      key: "unreadable:b1:t1",
      what: "Cannot read a transaction in block 72,441,760",
      short: "",
      detail: "",
      href: "https://explorer/t1",
      tone: "bad",
      skip: stranger,
    },
    {
      key: "unreadable:b1:t2",
      what: "Cannot read a transaction in block 72,441,760",
      short: "",
      detail: "One of your own addresses made this transaction, so it cannot be skipped",
      href: "https://explorer/t2",
      tone: "bad",
      skip: undefined,
    },
    {
      key: "unreadable:b1:t3",
      what: "Cannot read a transaction in block 72,441,760",
      short: "",
      detail: "The node does not show for sure who sent it, so look before you skip",
      href: "https://explorer/t3",
      tone: "bad",
      skip: unsure,
    },
  ]);
});

test("what needs a person comes worst first, each with at most one action", () => {
  const lines = attentionLines(
    base({
      checkpoint: { ...live, halted_at: "2026-11-21T11:00:00Z" },
      history: {
        status: "failed",
        failure_code: "history_enrollment_failed",
        failure_message: "Archive node required",
      },
      shortfalls: [short],
      custody: network([
        asset({ gap_state: "negative", gap: "-0.01" }),
        asset({ asset_id: "usdt", symbol: "USDT", gap_state: "countable", gap: "12.5" }),
        asset({
          asset_id: "trx",
          symbol: "TRX",
          gap_state: "none",
          funding: { counted: false, reason: "needs_count", counted_since: null, last_count: null },
        }),
        asset({
          asset_id: "eth",
          symbol: "ETH",
          gap_state: "not_settled",
          not_settled_reason: "payout_landed_after_failure",
          transfer_refusal: { code: "node_refuses_the_transfer", since: "2026-11-20T10:00:00Z" },
        }),
        asset({ asset_id: "sol", symbol: "SOL", gap_state: "not_settled", not_settled_reason: "evaluating" }),
      ]),
      openCases: 2,
      keyMismatches: [{ chain_asset_id: "usdt" }, { chain_asset_id: "usdt" }, { chain_asset_id: "trx-unknown" }],
    }),
  );
  assert.deepEqual(
    lines.map((line) => [line.key, line.what, line.short, line.detail, line.tone, line.href]),
    [
      ["halted", "Scanner halted", "", "Block 331,813", "bad", ""],
      ["history", "Treasury history failed", "", "Archive node required", "bad", ""],
      ["short:btc", "Payout waiting", "0.0004 BTC short", "", "warn", "/payouts"],
      ["gap:btc", "Ledger counts more", "0.01 BTC", "", "bad", ""],
      ["gap:usdt", "Not counted", "12.5 USDT", "", "warn", ""],
      ["start:trx", "Counting not started", "", "TRX", "warn", ""],
      ["gap:eth", "A payout marked failed landed on chain", "", "ETH", "warn", ""],
      ["refused:eth", "ETH payouts refused", "", "", "warn", ""],
      // An asset a customer key no longer derives is set aside, in one plain line per asset.
      ["key:usdt", "USDT not swept", "", "2 customer keys derive other addresses", "bad", ""],
      ["key:trx-unknown", "An asset not swept", "", "A customer key derives another address", "bad", ""],
      // A payout's case and a sweep's alike, in Payouts.
      ["cases", "2 open cases", "", "", "warn", "/cases?tab=outgoing"],
    ],
  );
  assert.deepEqual(
    attentionLines(base({ openCases: 1 })).map((line) => line.what),
    ["Open case"],
  );
  // A negative gap is an alarm with no button; a positive one and a first count carry the Count door.
  assert.equal(lines.find((line) => line.key === "gap:btc")!.count, undefined);
  assert.equal(lines.find((line) => line.key === "gap:usdt")!.count!.offer, "count");
  assert.equal(lines.find((line) => line.key === "start:trx")!.count!.offer, "start");
});

test("the Count is offered only to its key's holder, and a history the network cannot prove is no alarm", () => {
  const lines = attentionLines(
    base({
      adminUser: { permissions: ["custom:balances.read"] },
      history: { status: "failed", failure_code: HISTORY_UNCERTIFIABLE },
      custody: network([asset({ gap_state: "countable", gap: "0.5" })]),
    }),
  );
  assert.deepEqual(
    lines.map((line) => line.key),
    ["gap:btc"],
  );
  assert.equal(lines[0].count!.offer, null, "no key, no Count: the line stays, its button does not");
  assert.deepEqual(attentionLines(base()), [], "a healthy, counted network needs nobody");
});

const sweepAsset = (id: string, symbol: string, minimum: string | null): SweepAsset => ({
  id,
  asset_key: id,
  standard: "native",
  symbol,
  name: symbol,
  state: "active",
  sweep_enabled: minimum !== null,
  minimum_sweep_amount: minimum,
  retain_amount: "0",
  source: minimum ? "default" : null,
  declined: false,
  updated_at: "2026-11-21T00:00:00Z",
});
const sweep = (assets: SweepAsset[]): SweepState => ({
  network_id: NET,
  lane_enabled: true,
  lane_reason: null,
  auto_sweep: true,
  payouts_need_auto_sweep: false,
  interval_minutes: null,
  opens_now: true,
  last_sweep_at: "2026-11-17T12:04:00Z",
  assets,
});

// Bitcoin's payouts spend only what its sweeps bring in, and Auto sweep may have been off before they were turned on.
test("payouts with Auto sweep off are one plain warning; with it on, or with no payouts to fund, there is none", () => {
  const warned = (auto_sweep: boolean, payouts_need_auto_sweep: boolean) =>
    attentionLines(base({ sweep: { ...sweep([]), auto_sweep, payouts_need_auto_sweep } })).map((line) => [
      line.what,
      line.detail,
      line.tone,
    ]);
  assert.deepEqual(warned(false, true), [
    ["Auto sweep is off", "Payouts spend the treasury, so deposits must reach it", "warn"],
  ]);
  assert.deepEqual(warned(true, true), []);
  assert.deepEqual(warned(false, false), []);
});

test("waiting to be swept is what customer addresses hold of an asset whose total reaches its minimum", () => {
  // The artboard's 0.00042 BTC is under its 0.001 minimum: nothing waits.
  assert.equal(sweepWaiting(sweep([sweepAsset("btc", "BTC", "0.001")]), network([asset()]), []), "");
  assert.equal(sweepWaiting(sweep([sweepAsset("btc", "BTC", "0.0004")]), network([asset()]), []), "0.00042 BTC");
  assert.equal(
    sweepWaiting(sweep([sweepAsset("btc", "BTC", "0.00042")]), network([asset()]), []),
    "0.00042 BTC",
    "at the minimum it sweeps",
  );
  assert.equal(
    sweepWaiting(sweep([sweepAsset("btc", "BTC", null)]), network([asset()]), []),
    "",
    "no minimum, no sweep",
  );
  assert.equal(sweepWaiting(null, network([asset()]), []), "");
  assert.equal(
    sweepWaiting(sweep([sweepAsset("btc", "BTC", "0.0001")]), null, []),
    "",
    "unread custody claims nothing",
  );

  const eth = asset({ asset_id: "eth", symbol: "ETH", custody: { ...asset().custody!, deposits: "0.5" } });
  const usdt = asset({ asset_id: "usdt", symbol: "USDT", custody: { ...asset().custody!, deposits: "20" } });
  const named: TreasuryRow[] = ["eth", "usdt"].map((id) => ({
    blockchain_id: NET,
    chain_name: "Ethereum",
    network: "SEPOLIA",
    chain_asset_id: id,
    coin_code: id,
  }));
  const rows = homeBalanceRows([network([eth, usdt])], named, null, [rate("eth", "3000"), rate("usdt", "1")], NOW);
  const both = sweep([sweepAsset("eth", "ETH", "0.01"), sweepAsset("usdt", "USDT", "20")]);
  assert.equal(sweepWaiting(both, network([eth, usdt]), rows), "≈ $1,520");
  assert.equal(
    sweepWaiting(
      both,
      network([eth, usdt]),
      rows.filter((row) => row.key !== "usdt"),
    ),
    "2 assets",
  );
});

test("sweeping never says on without a minimum, nor where no lane runs or auto sweep is off", () => {
  const on = sweep([sweepAsset("btc", "BTC", "0.001"), sweepAsset("usdt", "USDT", null)]);
  assert.equal(sweepingText(on), "On");
  assert.equal(sweepingText(sweep([sweepAsset("btc", "BTC", null)])), "No minimum");
  assert.equal(sweepingText(sweep([])), "No minimum");
  assert.equal(sweepingText({ ...on, auto_sweep: false }), "Off");
  assert.equal(sweepingText({ ...on, lane_enabled: false }), "Not running");
  assert.equal(sweepingText(null), "—");
  for (const state of [
    sweep([sweepAsset("btc", "BTC", null)]),
    { ...on, auto_sweep: false },
    { ...on, lane_enabled: false },
  ]) {
    assert.notEqual(sweepingText(state), "On");
  }
});

test("the last sweep reads its age, or that there was none", () => {
  assert.equal(lastSweepText("2026-11-17T12:04:00Z", NOW), "Last sweep 4 d ago");
  assert.equal(lastSweepText("2026-11-21T12:03:30Z", NOW), "Last sweep just now");
  assert.equal(lastSweepText(null, NOW), "Never swept");
});
