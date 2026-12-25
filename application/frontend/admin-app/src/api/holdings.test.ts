import test from "node:test";
import assert from "node:assert/strict";

import {
  CLOSES_SQL,
  HOLDINGS_SQL,
  HOLDING_MOVES_SQL,
  TREASURY_COUNTS_SQL,
  holdingDays,
  holdingSeries,
  initHoldingsApi,
} from "./holdings.js";
import { harness, quietly, session, type Fakes, type Row } from "./testHarness.js";

const NOW = Date.parse("2026-11-22T23:59:00Z");
const DAYS = holdingDays(NOW, 30);
const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const ASSET = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";
const OTHER = "7e1e3d8c-5f22-4a3f-8b2d-3a2e0a499c6b";

const reading = (over: Row = {}): Row => ({
  blockchain_id: NETWORK,
  chain_asset_id: ASSET,
  amount: "100.000000",
  read_at: "2026-11-22T10:00:00Z",
  covered: true,
  ...over,
});
const move = (day: string | null, amount: string, asset = ASSET): Row => ({
  blockchain_id: NETWORK,
  chain_asset_id: asset,
  day,
  amount,
});

test("thirty UTC dates end today, whatever the host's zone", () => {
  assert.equal(DAYS.length, 30);
  assert.equal(DAYS[29], "2026-11-22");
  assert.equal(DAYS[0], "2026-10-24");
  assert.deepEqual(holdingDays(Date.parse("2026-11-23T00:00:00Z"), 30).slice(-2), ["2026-11-22", "2026-11-23"]);
  assert.deepEqual(holdingDays(NOW, 7), DAYS.slice(-7));
});

test("a whole history rebuilds back from the reading and ends at it", () => {
  const series = holdingSeries(
    reading(),
    [
      move("2026-11-19", "20"),
      move("2026-11-21", "-5"),
      move("2026-11-22", "2.000000000000000001"),
      // Dated after today, in a block the reading holds: today's, so the last point stays the reading.
      move("2026-11-25", "7"),
      // Another asset's moves are not this one's.
      move("2026-11-21", "1000", OTHER),
    ],
    DAYS,
  )!;
  assert.equal(series.length, 30);
  assert.equal(series[29], "100", "the series does not end at the custody reading");
  assert.equal(series[28], "90.999999999999999999");
  assert.equal(series[27], "95.999999999999999999");
  assert.equal(series[26], "95.999999999999999999");
  assert.equal(series[25], "75.999999999999999999");
  assert.ok(
    series.slice(0, 25).every((point) => point === "75.999999999999999999"),
    series.join(" "),
  );
});

test("a window the scanner did not cover, or a movement with no time or block, proves nothing", () => {
  for (const covered of [false, null, undefined, "true"]) {
    assert.equal(holdingSeries(reading({ covered }), [], DAYS), null, String(covered));
  }
  assert.equal(holdingSeries(reading(), [move(null, "1")], DAYS), null);
  // Another asset's unplaceable movement says nothing of this one.
  assert.deepEqual(holdingSeries(reading(), [move(null, "1", OTHER)], DAYS), Array(30).fill("100"));
});

const holdings = (query?: Fakes["query"]) => harness(initHoldingsApi, { query });
const ROUTE = "GET /holdings";
const READ = "custom:balances.read";
const asking = (permissions: string[], query: Row = {}) => ({ adminUser: session(permissions), query });

test("the holdings route answers each treasury asset, provable or not, under the balances key", async () => {
  const refused = holdings();
  const denied = await refused.call(ROUTE, asking(["custom:treasury.receive", "wallets:show"]));
  assert.equal(denied.status, 403);
  assert.deepEqual(refused.queries, []);

  const close = { coin: "coin-1", day: DAYS[29], price: "2" };
  const count = { network_id: NETWORK, asset_id: ASSET, day: DAYS[29], transactions: 3 };
  const h = holdings((sql) =>
    sql === HOLDINGS_SQL
      ? [reading({ coin_id: "coin-1" }), reading({ chain_asset_id: OTHER, covered: false, coin_id: null })]
      : sql === CLOSES_SQL
        ? [close]
        : sql === TREASURY_COUNTS_SQL
          ? [count]
          : sql === HOLDING_MOVES_SQL
            ? [move(DAYS[29], "1")]
            : undefined,
  );
  const reply = await h.call(ROUTE, asking([READ]));
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(reply.body.days, holdingDays(Date.now(), 30));
  assert.deepEqual(reply.body.closes, [close]);
  // Each day's movements as the Transactions list counts them, over the window's days.
  assert.deepEqual(reply.body.counts, [count]);
  assert.deepEqual(h.queries.find((entry) => entry.sql === TREASURY_COUNTS_SQL)!.params, [
    reply.body.days[0],
    reply.body.days[29],
  ]);
  // The held coins' closes only, over the window's days and the last one before it.
  const asked = h.queries.find((entry) => entry.sql === CLOSES_SQL)!;
  assert.deepEqual(asked.params, [["coin-1"], reply.body.days[0], reply.body.days[29]]);
  const [whole, partial] = reply.body.holdings;
  assert.deepEqual(Object.keys(whole).sort(), ["amounts", "asset_id", "coin", "network_id", "provable", "read_at"]);
  assert.equal(whole.provable, true);
  assert.equal(whole.amounts.at(-1), "100");
  assert.deepEqual([partial.asset_id, partial.provable, partial.amounts], [OTHER, false, null]);
  // From the second day: the first day's own movements are before its end, and coverage is asked of the same instant.
  const moves = h.queries.find((entry) => entry.sql === HOLDING_MOVES_SQL)!;
  assert.deepEqual(moves.params, [`${reply.body.days[1]}T00:00:00Z`]);
  assert.deepEqual(h.queries.find((entry) => entry.sql === HOLDINGS_SQL)!.params, moves.params);

  // A week or a quarter on asking; any other range is refused before a read.
  assert.deepEqual((await h.call(ROUTE, asking([READ], { days: "7" }))).body.days, holdingDays(Date.now(), 7));
  for (const days of ["14", "0", "x", "90.5"]) {
    const odd = holdings();
    assert.equal((await odd.call(ROUTE, asking([READ], { days }))).status, 400, days);
    assert.deepEqual(odd.queries, [], days);
  }

  const broken = holdings(() => {
    throw new Error("permission denied for table treasury_custody");
  });
  const failed = await quietly(() => broken.call(ROUTE, asking([READ])));
  assert.equal(failed.status, 503);
  assert.doesNotMatch(JSON.stringify(failed.body), /permission|treasury_custody/);
});
