import assert from "node:assert/strict";
import test from "node:test";

import { axisBounds, niceStep, stepChart } from "./stepChart.js";

const days = (count: number) =>
  Array.from({ length: count }, (_, k) => new Date(Date.UTC(2026, 9, 23 + k)).toISOString().slice(0, 10));
const dollars = (value: number) => `about ${Math.round(value).toLocaleString("en-US")} dollars`;
const chart = (values: number[]) =>
  stepChart(values, days(values.length), "the treasury", dollars, "at each day's closing price");

test("a rising series steps up a column a day on a zoomed axis, and ends on its dot", () => {
  const drawn = chart([10, 10, 20])!;
  // Round steps around 10 and 20: 5 apart, so the axis runs 10 to 20 and the line fills it.
  assert.deepEqual(drawn.axis, { lo: 10, hi: 20 });
  assert.equal(drawn.line, "M0 176 H333.33 V176 H666.67 V8 H1000");
  assert.deepEqual(drawn.ys, [176, 176, 8]);
  assert.equal(drawn.dotTop, 8);
  assert.deepEqual(drawn.change, { up: true, text: "100.0%" });
});

test("a flat series sits inside an axis one step wide, and a fall reads as down", () => {
  const flat = chart([5, 5, 5])!;
  assert.deepEqual(flat.axis, { lo: 5, hi: 5.25 });
  assert.equal(flat.line, "M0 176 H333.33 V176 H666.67 V176 H1000");
  assert.deepEqual(flat.change, { up: true, text: "0.0%" });
  assert.deepEqual(chart([20, 10])!.change, { up: false, text: "50.0%" });
});

test("an empty or broken series draws nothing; one point is a level line across", () => {
  assert.equal(chart([]), null);
  assert.equal(chart([1, Number.NaN]), null);
  assert.equal(stepChart([1, 2], days(1), "x", dollars, "y"), null);
  const one = chart([7])!;
  assert.equal(one.line, "M0 176 H1000");
  assert.match(one.label, /end of each day, 23 October 2026,/);
});

test("a series that starts at zero has no change chip; past ten times its start neither", () => {
  assert.equal(chart([0, 0, 4])!.change, null);
  assert.equal(chart([3, 3, 31])!.change, null);
  assert.deepEqual(chart([3, 3, 30])!.change, { up: true, text: "900.0%" });
});

test("the sentence names the span, the scale, the axis's ends, the start, the low with its day, and the end", () => {
  const drawn = chart([16460, 15310, 17850])!;
  assert.deepEqual(drawn.axis, { lo: 14000, hi: 18000 });
  assert.equal(
    drawn.label,
    "Step line of the treasury at the end of each day, 23 October to 25 October 2026, at each day's closing price, " +
      "on an axis from about 14,000 dollars to about 18,000 dollars. It starts at about 16,460 dollars, is lowest at " +
      "about 15,310 dollars on 24 October and ends at about 17,850 dollars.",
  );
  assert.equal(niceStep(1270), 2000);
  assert.equal(niceStep(0.04), 0.05);
  assert.equal(niceStep(0), 0);
  assert.deepEqual(axisBounds([0, 0]), { lo: 0, hi: 1 });
});
