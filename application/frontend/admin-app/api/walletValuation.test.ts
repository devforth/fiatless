import assert from "node:assert/strict";
import { readFile, readdir } from "node:fs/promises";
import test from "node:test";

import { initInternalApi, type requireAction } from "./fiatless.js";
import type { Rate, RateStatus } from "../custom/rates.js";
import {
  assetHue,
  chartLabel,
  HUE_COUNT,
  valuationCaveat,
  valueWallet,
  type AssetBalance,
} from "../custom/walletValuation.js";

const NOW = Date.parse("2026-09-06T10:01:00Z");

function rate(coin_code: string, price: string | null, over: Partial<Rate> = {}): Rate {
  return {
    coin_id: `coin-${coin_code}`,
    coin_code,
    quote_currency: "USD",
    price,
    status: "fresh",
    source_count: 2,
    sources: ["kraken", "bitstamp"],
    as_of: "2026-09-06T10:00:00Z",
    expires_at: "2026-09-06T10:02:00Z",
    usable_for_quote: true,
    observations: [],
    ...over,
  };
}

function asset(
  coin_code: string | null,
  symbol: string,
  confirmed_amount: string,
  over: Partial<AssetBalance> = {},
): AssetBalance {
  return {
    chain_asset_id: `asset-${symbol}`,
    asset_key: coin_code === "btc" ? "native" : `contract-${symbol}`,
    standard: coin_code === "btc" ? "native" : "evm_erc20",
    decimals: 18,
    coin_code,
    symbol,
    asset_name: symbol,
    logo_url: null,
    confirmed_amount,
    pending_amount: "0",
    transaction_count: "1",
    last_activity_at: null,
    history_complete: true,
    history_sync_status: "completed",
    ...over,
  };
}

test("a balance whose history is incomplete is shown, flagged, and left out of the total", () => {
  const wallet = valueWallet(
    [
      asset("btc", "BTC", "0.5"),
      asset("trx", "TRX", "37909.756215", { history_complete: false, history_sync_status: "pending" }),
    ],
    [rate("btc", "100000"), rate("trx", "0.33")],
    NOW,
  );

  assert.equal(wallet.rows.length, 2, "the partial row was dropped from the panel");
  assert.equal(wallet.rows[1].usd, null, "a fragment of the ledger was valued");
  assert.equal(wallet.rows[1].reason, "history incomplete");
  assert.equal(wallet.rows[1].price, null);
  assert.equal(wallet.total, "50000");
  assert.deepEqual(wallet.segments.map((segment) => segment.asset.symbol), ["BTC"]);
  assert.deepEqual(wallet.unvalued.map((row) => row.asset.symbol), ["TRX"]);
  assert.equal(wallet.rows[0].reason, null);
  assert.equal(valuationCaveat(wallet, "completed"), "TRX not valued: history incomplete");
});

test("a partial history is unknown even when its fragment sums to nothing", () => {
  for (const status of ["pending", "running", "failed", null] as const) {
    const wallet = valueWallet(
      [asset("trx", "TRX", "0", { history_complete: false, history_sync_status: status })],
      [rate("trx", "0.33")],
      NOW,
    );
    assert.equal(wallet.rows[0].usd, null, `${status}: a zero fragment was valued as worth nothing`);
    assert.equal(wallet.rows[0].reason, "history incomplete");
    assert.equal(wallet.total, "0");
  }
});

test("a wallet's total is the exact sum of the assets it could actually value", () => {
  const wallet = valueWallet(
    [asset("btc", "BTC", "0.5"), asset("usdt", "USDT", "163.000000")],
    [rate("btc", "100000.5"), rate("usdt", "0.9999")],
    NOW,
  );

  assert.equal(wallet.rows[0].usd, "50000.25");
  assert.equal(wallet.rows[1].usd, "162.9837");
  assert.equal(wallet.total, "50163.2337");
  assert.deepEqual(wallet.unvalued, []);
  assert.deepEqual(wallet.segments.map((segment) => segment.asset.symbol), ["BTC", "USDT"]);
  assert.ok(wallet.segments[0].share > 0.99 && wallet.segments[0].share < 1);
  assert.ok(Math.abs(wallet.segments[0].share + wallet.segments[1].share - 1) < 1e-9);
});

test("an asset with no usable rate reads Unknown, says why, and leaves the total alone", () => {
  const cases: Array<[Rate[] | null, string]> = [
    [null, "unreachable"],
    [[], "unrated"],
    [[rate("eth", "2500")], "unrated"],
    // degraded only without a price here: with one it is valued provisionally (tested below).
    [[rate("btc", null, { status: "degraded" })], "degraded"],
    [[rate("btc", "100000", { status: "disputed" })], "disputed"],
    [[rate("btc", "100000", { status: "stale" })], "stale"],
    [[rate("btc", "100000", { status: "unavailable" })], "unavailable"],
    [[rate("btc", "100000", { usable_for_quote: false })], "not eligible"],
    [[rate("btc", "100000", { expires_at: "2026-09-06T10:00:30Z" })], "stale"],
    [[rate("btc", null)], "unpriced"],
  ];

  for (const [rates, reason] of cases) {
    const wallet = valueWallet([asset("btc", "BTC", "0.5")], rates, NOW);
    assert.equal(wallet.rows.length, 1, `${reason}: the asset was dropped from the panel`);
    assert.equal(wallet.rows[0].usd, null, `${reason}: was valued anyway`);
    assert.equal(wallet.rows[0].reason, reason);
    assert.equal(wallet.rows[0].price, null);
    assert.equal(wallet.total, "0");
    assert.deepEqual(wallet.segments, [], `${reason}: drew a bar segment for a value it does not have`);
    assert.equal(wallet.unvalued.length, 1);
  }
});

test("an unvalued asset is excluded from the total without hiding the assets that were valued", () => {
  const wallet = valueWallet(
    [asset("btc", "BTC", "0.5"), asset("shib", "SHIB", "1000000")],
    [rate("btc", "100000.5")],
    NOW,
  );

  assert.equal(wallet.total, "50000.25");
  assert.equal(wallet.rows.length, 2);
  assert.deepEqual(wallet.unvalued.map((row) => row.asset.symbol), ["SHIB"]);
  assert.deepEqual(wallet.segments.map((segment) => segment.asset.symbol), ["BTC"]);
  assert.equal(wallet.segments[0].share, 1);
});

test("holding none of an asset is worth zero without needing a rate for it", () => {
  const wallet = valueWallet(
    [asset("btc", "BTC", "0.5"), asset("shib", "SHIB", "0.000")],
    [rate("btc", "100000.5")],
    NOW,
  );

  assert.equal(wallet.rows[1].usd, "0");
  assert.equal(wallet.rows[1].reason, null);
  assert.deepEqual(wallet.unvalued, [], "a swept wallet cried wolf about an asset worth nothing");
  assert.equal(wallet.total, "50000.25");
  assert.deepEqual(wallet.segments.map((segment) => segment.asset.symbol), ["BTC"]);
});

test("a negative balance counts against the total but draws no segment", () => {
  const wallet = valueWallet(
    [asset("btc", "BTC", "1"), asset("eth", "ETH", "-1")],
    [rate("btc", "100"), rate("eth", "40")],
    NOW,
  );

  assert.equal(wallet.rows[1].usd, "-40");
  assert.equal(wallet.total, "60");
  assert.deepEqual(wallet.segments.map((segment) => segment.asset.symbol), ["BTC"]);
  assert.equal(wallet.segments[0].share, 1, "the one drawn segment claimed 166% of the bar");
  assert.deepEqual(wallet.unvalued, []);
});

test("a balance that is not a decimal is reported, never guessed at", () => {
  const wallet = valueWallet([asset("btc", "BTC", "1e3")], [rate("btc", "100000.5")], NOW);
  assert.equal(wallet.rows[0].usd, null);
  assert.equal(wallet.rows[0].reason, "unreadable");
  assert.equal(wallet.total, "0");
});

test("an asset's colour follows its coin, never its rank or its neighbours", () => {
  const rates = [rate("btc", "100000.5"), rate("eth", "2500"), rate("usdt", "1")];
  const alone = valueWallet([asset("btc", "BTC", "0.5")], rates, NOW);
  // BTC is now the SMALLEST holding and no longer first in the list.
  const crowded = valueWallet(
    [asset("usdt", "USDT", "9000000"), asset("eth", "ETH", "40"), asset("btc", "BTC", "0.5")],
    rates,
    NOW,
  );

  const hueOf = (wallet: ReturnType<typeof valueWallet>, symbol: string) =>
    wallet.rows.find((row) => row.asset.symbol === symbol)!.hue;
  assert.equal(hueOf(alone, "BTC"), hueOf(crowded, "BTC"));
  assert.notEqual(hueOf(crowded, "BTC"), hueOf(crowded, "ETH"));
  assert.notEqual(hueOf(crowded, "BTC"), hueOf(crowded, "USDT"));
  assert.notEqual(hueOf(crowded, "ETH"), hueOf(crowded, "USDT"));
  assert.deepEqual(crowded.segments.map((segment) => segment.asset.symbol), ["USDT", "ETH", "BTC"]);
});

test("every coin gets a slot in range, including ones the registry never shipped", () => {
  const registry = ["trx", "eth", "bnb", "btc", "sol", "xrp", "usdt", "usdc"];
  assert.equal(new Set(registry.map(assetHue)).size, HUE_COUNT);
  for (const code of [...registry, "shib", "matic", "", "a-coin-added-later"]) {
    const slot = assetHue(code);
    assert.ok(Number.isInteger(slot) && slot >= 0 && slot < HUE_COUNT, `${code} -> ${slot}`);
    assert.equal(assetHue(code), slot, `${code} is not stable`);
  }
  assert.equal(assetHue(null), assetHue(""));
});

// Dropping coin_code from the SELECT fails silently (every asset reads "unrated"), so it is pinned here.
test("the balances endpoint projects the coin code the valuation joins on", async () => {
  type Handler = ReturnType<typeof requireAction>;
  let handler: Handler | undefined;
  const authorized = new Set<Handler>();
  let sql = "";
  const row = { coin_code: "btc", symbol: "BTC", confirmed_amount: "0.5" };

  initInternalApi(
    {
      get(path: string, candidate: Handler) {
        if (path === "/admin/api/wallets/:walletId/balances") {
          assert.ok(authorized.has(candidate), "balances bypassed AdminForth authorization");
          handler = candidate;
        }
      },
      post() {},
    } as never,
    {
      express: { authorize(candidate: Handler) { authorized.add(candidate); return candidate; } },
      resource: () => ({
        dataConnector: {
          client: {
            async query(text: string) {
              sql = text;
              return { rows: [row] };
            },
          },
        },
      }),
    } as never,
  );
  assert.ok(handler, "the balances route was not registered");

  let status = 200;
  let result: unknown;
  const response = {
    setHeader() {},
    status(value: number) { status = value; return response; },
    json(value: unknown) { result = value; },
  };
  await handler!(
    {
      adminUser: { dbUser: { role: "observer" }, permissions: ["wallets:show"] },
      params: { walletId: "3f2a1c74-1d0e-4d3b-9a55-0c9b0f1c2d34" },
    } as never,
    response as never,
  );

  assert.equal(status, 200);
  assert.deepEqual(result, { balances: [row] });
  assert.match(
    sql,
    /^\s*coin_code\s*,\s*$/m,
    "the balances projection no longer selects coin_code; every asset would report as unrated",
  );
  // history_complete must be projected too, or every balance reads as partial.
  assert.match(
    sql,
    /^\s*history_complete\s*$/m,
    "the balances projection no longer selects history_complete",
  );
  assert.match(
    sql,
    /^\s*history_sync_status\s*,\s*$/m,
    "the balances projection no longer selects history_sync_status",
  );
});

test("only a corroborated or an uncontradicted rate produces a figure", () => {
  const statuses: RateStatus[] = ["fresh", "degraded", "disputed", "stale", "unavailable"];
  const valued = statuses.filter((status) => {
    const wallet = valueWallet([asset("btc", "BTC", "1")], [rate("btc", "100", { status })], NOW);
    return wallet.rows[0].usd !== null;
  });
  assert.deepEqual(valued, ["fresh", "degraded"]);

  const provisional = statuses.filter((status) => {
    const wallet = valueWallet([asset("btc", "BTC", "1")], [rate("btc", "100", { status })], NOW);
    return wallet.rows[0].provisional;
  });
  assert.deepEqual(provisional, ["degraded"], "a figure was flagged, or not flagged, wrongly");
});

test("a single-source figure is valued, flagged, and admitted by the total", () => {
  const wallet = valueWallet(
    [asset("btc", "BTC", "2"), asset("trx", "TRX", "100")],
    [rate("btc", "100000"), rate("trx", "0.335343", { status: "degraded", source_count: 1 })],
    NOW,
  );

  assert.equal(wallet.rows[1].usd, "33.5343");
  assert.equal(wallet.rows[1].price, "0.335343");
  assert.equal(wallet.rows[1].provisional, true);
  assert.equal(wallet.rows[1].reason, "degraded");
  assert.equal(wallet.total, "200033.5343");
  assert.deepEqual(wallet.segments.map((segment) => segment.asset.symbol), ["BTC", "TRX"]);
  assert.deepEqual(wallet.unvalued, []);
  assert.deepEqual(wallet.provisional.map((row) => row.asset.symbol), ["TRX"]);

  assert.equal(wallet.rows[0].provisional, false);
  assert.equal(wallet.rows[0].reason, null);
  assert.equal(valuationCaveat(wallet, "completed"), "TRX: provisional rate");
});

test("a list caveat is silent for a fully valued wallet and names what an empty one lacks", () => {
  const valued = valueWallet([asset("btc", "BTC", "1")], [rate("btc", "100")], NOW);
  assert.equal(valuationCaveat(valued, "completed"), "");
  assert.equal(valuationCaveat(valueWallet([], null, NOW), "completed"), "");
  for (const status of ["pending", "running", "failed", null]) {
    assert.equal(valuationCaveat(valueWallet([], null, NOW), status), "History not synced");
  }
  const mixed = valueWallet([asset("btc", "BTC", "1"), asset("shib", "SHIB", "5")], null, NOW);
  assert.equal(valuationCaveat(mixed, "completed"), "BTC not valued: unreachable; SHIB not valued: unreachable");
});

// The chart library writes its labels as HTML; a symbol is chain or operator text.
test("a chart label is text: a symbol that is markup reaches the legend escaped, and plain ones unchanged", async () => {
  const refresh = '<meta http-equiv=refresh content="0;url=https://phish.example/admin/login">';
  assert.equal(chartLabel(refresh), "&#60;meta http-equiv=refresh content=&#34;0;url=https://phish.example/admin/login&#34;&#62;");
  assert.equal(chartLabel("<img src=x onerror='alert(1)'>&"), "&#60;img src=x onerror=&#39;alert(1)&#39;&#62;&#38;");
  for (const symbol of ["USDT", "BTC", "USD\u20AE0", "Wrapped Ether"]) assert.equal(chartLabel(symbol), symbol);
  assert.equal(chartLabel(null), "");
  const page = await readFile(new URL("../custom/WalletBalances.vue", import.meta.url), "utf8");
  assert.match(page, /label: chartLabel\(segment\.asset\.symbol\)/, "the pie gets a raw symbol");
  const charts: string[] = [];
  for (const file of await readdir(new URL("../custom/", import.meta.url))) {
    if (!file.endsWith(".vue")) continue;
    const body = await readFile(new URL(`../custom/${file}`, import.meta.url), "utf8");
    for (const match of body.matchAll(/<(Pie|Bar|Area|Mixed|TreeMap)Chart\b/g)) charts.push(`${file} ${match[1]}`);
  }
  assert.deepEqual(charts, ["WalletBalances.vue Pie"], "another chart was added; escape its labels too");
});
