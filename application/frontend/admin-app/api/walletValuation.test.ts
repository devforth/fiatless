import assert from "node:assert/strict";
import test from "node:test";

import { initInternalApi, type requireAction } from "./fiatless.js";
import type { Rate, RateStatus } from "../custom/rates.js";
import {
  assetHue,
  HUE_COUNT,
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
  // The owner's treasury: a 37,909 TRX fragment of a ledger whose whole is
  // 5,625. Pricing the fragment would put a confident dollar figure on a
  // number that is wrong by 32,000 TRX, so the row reads Unknown, says why, and
  // the BTC beside it is still valued and still the whole total.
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
  // Counted among the unvalued, so the total can say how many it left out, and
  // named on its own, so the panel can say why.
  assert.deepEqual(wallet.unvalued.map((row) => row.asset.symbol), ["TRX"]);
  assert.deepEqual(wallet.partial.map((row) => row.asset.symbol), ["TRX"]);
  // A complete history is never flagged as partial, or the flag means nothing.
  assert.equal(wallet.rows[0].reason, null);
  assert.deepEqual(valueWallet([asset("btc", "BTC", "0.5")], [rate("btc", "1")], NOW).partial, []);
});

test("a partial history is unknown even when its fragment sums to nothing", () => {
  // Zero is normally valued without a rate, because holding none of an asset
  // is worth nothing. A fragment that happens to net to zero is not that: the
  // treasury could hold 5,625 TRX behind it.
  for (const status of ["pending", "running", "failed", null] as const) {
    const wallet = valueWallet(
      [asset("trx", "TRX", "0", { history_complete: false, history_sync_status: status })],
      [rate("trx", "0.33")],
      NOW,
    );
    assert.equal(wallet.rows[0].usd, null, `${status}: a zero fragment was valued as worth nothing`);
    assert.equal(wallet.rows[0].reason, "history incomplete");
    assert.deepEqual(wallet.partial.map((row) => row.asset.symbol), ["TRX"]);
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
  // Largest first, and both assets are on the bar.
  assert.deepEqual(wallet.segments.map((segment) => segment.asset.symbol), ["BTC", "USDT"]);
  assert.ok(wallet.segments[0].share > 0.99 && wallet.segments[0].share < 1);
  assert.ok(Math.abs(wallet.segments[0].share + wallet.segments[1].share - 1) < 1e-9);
});

test("an asset with no usable rate reads Unknown, says why, and leaves the total alone", () => {
  // Every way a rate can fail to be an eligible reference, plus the two ways
  // there can be no rate at all. Each has to be distinguishable on the screen:
  // "the rate service is down" and "this coin has no market" are different
  // things for an operator to do something about.
  const cases: Array<[Rate[] | null, string]> = [
    [null, "unreachable"],
    [[], "unrated"],
    [[rate("eth", "2500")], "unrated"],
    // `degraded` is deliberately absent: it carries a believable price and is
    // valued provisionally. Its own test is below.
    [[rate("btc", null, { status: "degraded" })], "degraded"],
    [[rate("btc", "100000", { status: "disputed" })], "disputed"],
    [[rate("btc", "100000", { status: "stale" })], "stale"],
    [[rate("btc", "100000", { status: "unavailable" })], "unavailable"],
    // Fresh, unexpired, and the backend still will not quote on it.
    [[rate("btc", "100000", { usable_for_quote: false })], "not eligible"],
    // An open page must stop presenting an expired snapshot as a valuation.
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
  // The one segment fills the bar: the unvalued asset takes no width, because
  // there is no width it could honestly take.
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
  // Zero has no share, so it draws no segment.
  assert.deepEqual(wallet.segments.map((segment) => segment.asset.symbol), ["BTC"]);
});

test("a negative balance counts against the total but draws no segment", () => {
  // A wallet whose fees outran its credits. A stacked bar has no way to draw a
  // negative part, so the shares are denominated by what is drawn: the segment
  // must not claim a percentage of a total it is larger than.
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
  // The bar reorders by size; the colours do not follow it.
  assert.deepEqual(crowded.segments.map((segment) => segment.asset.symbol), ["USDT", "ETH", "BTC"]);
});

test("every coin gets a slot in range, including ones the registry never shipped", () => {
  const registry = ["trx", "eth", "bnb", "btc", "sol", "xrp", "usdt", "usdc"];
  // The shipped coins occupy distinct slots, so a wallet holding all of them
  // draws eight different colours.
  assert.equal(new Set(registry.map(assetHue)).size, HUE_COUNT);
  for (const code of [...registry, "shib", "matic", "", "a-coin-added-later"]) {
    const slot = assetHue(code);
    assert.ok(Number.isInteger(slot) && slot >= 0 && slot < HUE_COUNT, `${code} -> ${slot}`);
    assert.equal(assetHue(code), slot, `${code} is not stable`);
  }
  assert.equal(assetHue(null), assetHue(""));
});

/**
 * The other half of the join key. Migration 15 put coin_code in the view; this
 * is the projection that carries it to the browser. Dropping it from the SELECT
 * breaks nothing loudly — every asset simply reports "unrated" and the wallet
 * shows no USD value at all — so the column is pinned here rather than left to
 * be noticed on the screen.
 */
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
      // The balances route is gated on `wallets:show`; `permissions` is what the
      // gate reads, and `dbUser.role` is only what an audit row would record.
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
  // Migration 17's flag. Dropped from the SELECT, every row arrives with
  // history_complete undefined, which the valuation reads as incomplete: the
  // whole console would say "partial" and value nothing, loudly enough to be
  // noticed, but the state behind it would be gone.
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
  // `fresh` is eligible. `degraded` means one venue traded recently enough to
  // be believed and no second venue corroborated it — uncorroborated, not
  // contradicted — so it is valued, flagged. The rest produce nothing:
  // `disputed` is recent sources actively disagreeing, which is the case with
  // the LEAST claim on a number, and the other two have nothing recent at all.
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
  // The owner's live case: TRX priced by four venues that agree within a
  // quarter of a percent, only one of which traded inside the freshness
  // window. Reading Unknown beside a price four exchanges agree on tells an
  // operator less than reading the price and who vouches for it.
  const wallet = valueWallet(
    [asset("btc", "BTC", "2"), asset("trx", "TRX", "100")],
    [rate("btc", "100000"), rate("trx", "0.335343", { status: "degraded", source_count: 1 })],
    NOW,
  );

  assert.equal(wallet.rows[1].usd, "33.5343");
  assert.equal(wallet.rows[1].price, "0.335343");
  assert.equal(wallet.rows[1].provisional, true);
  // The caveat is the status itself, so the row can say which kind of doubt.
  assert.equal(wallet.rows[1].reason, "degraded");
  // It is in the total, it draws a slice, and it is not counted as missing.
  assert.equal(wallet.total, "200033.5343");
  assert.deepEqual(wallet.segments.map((segment) => segment.asset.symbol), ["BTC", "TRX"]);
  assert.deepEqual(wallet.unvalued, []);
  // And the panel can say so: an unflagged total would be the whole problem.
  assert.deepEqual(wallet.provisional.map((row) => row.asset.symbol), ["TRX"]);

  // An eligible rate is never flagged, so the caveat means something.
  assert.equal(wallet.rows[0].provisional, false);
  assert.equal(wallet.rows[0].reason, null);
});
