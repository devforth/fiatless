import assert from "node:assert/strict";
import test from "node:test";

import { flowChart, flowDays, flowPoints, type FlowPoint, type FlowRow } from "./flowBars.js";

const btc = (exact: string) => `${exact} BTC`;
const point = (
  inAmount: string,
  out: string,
  payments = 0,
  payouts = 0,
  inUnpriced = 0,
  outUnpriced = 0,
): FlowPoint => ({ in: inAmount, out, payments, payouts, inUnpriced, outUnpriced });
const row = (
  day: string,
  asset: string,
  inAmount: string,
  out: string,
  payments = 1,
  payouts = 0,
  usd: Partial<FlowRow> = {},
): FlowRow => ({
  day,
  chain_asset_id: asset,
  symbol: asset.toUpperCase(),
  in_amount: inAmount,
  payments,
  in_usd: "0",
  payments_unpriced: 0,
  out_amount: out,
  payouts,
  out_usd: "0",
  payouts_unpriced: 0,
  ...usd,
});

test("payments rise from one line and payouts hang from it, both on one scale", () => {
  const drawn = flowChart([point("3", "0", 1), point("0", "1", 0, 1)], ["2026-11-20", "2026-11-21"], btc)!;
  // In 3 and out 1 share the 136 px between 24 and 160: 34 px a unit, the line 3 units down.
  assert.equal(drawn.base, 126);
  assert.equal(drawn.inBars, "M240 126 h20 v-102 h-20 Z");
  assert.equal(drawn.outBars, "M740 126 h20 v34 h-20 Z");
});

test("today is unfinished: its bars are drawn apart, outlined; the scale's ends are the largest day in and out", () => {
  const drawn = flowChart(
    [point("3", "0", 1), point("1", "1", 1, 1)],
    ["2026-11-20", "2026-11-21"],
    btc,
    "2026-11-21",
  )!;
  assert.equal(drawn.inBars, "M240 126 h20 v-102 h-20 Z");
  assert.equal(drawn.outBars, "");
  assert.equal(drawn.open, "M740 126 h20 v-34 h-20 Z M740 126 h20 v34 h-20 Z");
  assert.deepEqual([drawn.top, drawn.bottom], [3, 1]);
  // Another day's chart draws no day apart.
  assert.equal(flowChart([point("3", "0", 1)], ["2026-11-20"], btc, "2026-11-21")!.open, "");
});

test("a day with nothing has no bar, and thirty days keep a 20 px bar in their slot", () => {
  const days = flowDays("2026-10-23", "2026-11-21");
  assert.equal(days.length, 30);
  assert.deepEqual([days[0], days[29]], ["2026-10-23", "2026-11-21"]);
  const points = days.map((_, at) => (at === 4 ? point("2", "0", 1) : point("0", "0")));
  const drawn = flowChart(points, days, btc)!;
  assert.equal(drawn.inBars.split("Z").filter(Boolean).length, 1);
  assert.equal(drawn.outBars, "");
  // Day 5 of 30: its slot starts at 133.33, the bar 6.67 in.
  assert.equal(drawn.inBars, "M140 160 h20 v-136 h-20 Z");
});

test("the sentence names the span, each side's total, how many moved and its largest day", () => {
  const drawn = flowChart(
    [point("0.001", "0.0061", 1, 1), point("0.003", "0", 2), point("0", "0.002", 0, 3)],
    ["2026-11-03", "2026-11-04", "2026-11-05"],
    btc,
  )!;
  assert.equal(
    drawn.label,
    "Bars for each day, 3 November to 5 November 2026: confirmed payments above the line, payouts below it. " +
      "In: 0.004 BTC in 3 payments, the largest 0.003 BTC on 4 November. Out: 0.0081 BTC in 4 payouts, the largest 0.0061 BTC on 3 November.",
  );
  const quiet = flowChart([point("0", "0.5", 0, 1)], ["2026-11-21"], btc)!;
  assert.equal(
    quiet.label,
    "Bars for each day, 21 November 2026: confirmed payments above the line, payouts below it. " +
      "In: nothing. Out: 0.5 BTC in 1 payout, the largest 0.5 BTC on 21 November.",
  );
});

test("nothing moved, or a broken series, draws nothing", () => {
  assert.equal(flowChart([point("0", "0"), point("0", "0")], ["2026-11-20", "2026-11-21"], btc), null);
  assert.equal(flowChart([], [], btc), null);
  assert.equal(flowChart([point("1", "0")], ["2026-11-20", "2026-11-21"], btc), null);
});

test("in dollars a day sums each one's own rate and counts those without one apart; one asset keeps its units", () => {
  const days = ["2026-11-20", "2026-11-21"];
  const rows = [
    row("2026-11-21", "eth", "0.5", "0.1", 2, 1, { in_usd: "1500.05", out_usd: "300.01" }),
    row("2026-11-21", "usdt", "120", "0", 3, 0, { in_usd: "100", payments_unpriced: 1 }),
    row("2026-11-21", "dai", "7", "0", 1, 0, { payments_unpriced: 1 }),
  ];
  assert.deepEqual(flowPoints(rows, days, null), [point("0", "0"), point("1600.05", "300.01", 6, 1, 2, 0)]);
  // One asset in its own units: exact, and nothing needs a price.
  assert.deepEqual(flowPoints(rows, days, "usdt")[1], point("120", "0", 3, 0));
  assert.deepEqual(
    flowPoints([row("2026-11-20", "btc", "0.00000001", "0")], days, "btc")[0],
    point("0.00000001", "0", 1),
  );
});

test("the sentence says how many moved without a price", () => {
  const usd = (exact: string) => `$${exact}`;
  const some = flowChart([point("100", "0", 3, 0, 1), point("0", "0", 2, 0, 2)], ["2026-11-20", "2026-11-21"], usd)!;
  assert.match(some.label, /In: \$100 in 5 payments, 3 of them without a price, the largest \$100 on 20 November\./);
  const none = flowChart([point("0", "0", 2, 0, 2), point("0", "1", 0, 1)], ["2026-11-20", "2026-11-21"], usd)!;
  assert.match(none.label, /In: 2 payments, 2 of them without a price\./);
});
