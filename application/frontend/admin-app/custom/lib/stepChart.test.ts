import assert from "node:assert/strict";
import test from "node:test";

import { axisTop, stepChart } from "./stepChart.js";

const days = (count: number) =>
  Array.from({ length: count }, (_, k) => new Date(Date.UTC(2026, 9, 23 + k)).toISOString().slice(0, 10));
const dollars = (value: number) => `about ${Math.round(value).toLocaleString("en-US")} dollars`;
const chart = (values: number[]) =>
  stepChart(values, days(values.length), "the treasury", dollars, "at today's mainnet prices");

test("a rising series steps up from a zero baseline and ends on its dot", () => {
  const drawn = chart([10, 10, 20])!;
  assert.equal(axisTop(20), 20);
  assert.equal(drawn.line, "M0 95.5 H500 V95.5 H1000 V8");
  assert.equal(drawn.area, `${drawn.line} V183 H0 Z`, "the wash closes on the zero baseline, not on the lowest value");
  assert.equal(drawn.dotTop, 8);
  assert.deepEqual(drawn.change, { up: true, text: "100.0%" });
});

test("a flat series is one level line, and a fall reads as down", () => {
  const flat = chart([5, 5, 5])!;
  // The axis tops out at the largest value when that is already a 1, 2 or 5 step.
  assert.equal(flat.line, "M0 8 H500 V8 H1000 V8");
  assert.deepEqual(flat.change, { up: true, text: "0.0%" });
  assert.deepEqual(chart([20, 10])!.change, { up: false, text: "50.0%" });
});

test("an empty or broken series draws nothing; one point is a level line across", () => {
  assert.equal(chart([]), null);
  assert.equal(chart([1, Number.NaN]), null);
  assert.equal(stepChart([1, 2], days(1), "x", dollars, "y"), null);
  const one = chart([7])!;
  assert.equal(one.line, "M0 60.5 H1000");
  assert.match(one.label, /end of each day, 23 October 2026,/);
});

test("a series that starts at zero has no change chip, and zero values sit on the baseline", () => {
  const drawn = chart([0, 0, 4])!;
  assert.equal(drawn.change, null);
  assert.match(drawn.line, /^M0 183 /);
  // Past ten times its start, a percentage is one of nearly nothing: no chip either, up to ten times it is shown.
  assert.equal(chart([3, 3, 31])!.change, null);
  assert.deepEqual(chart([3, 3, 30])!.change, { up: true, text: "900.0%" });
});

test("the sentence names the span, the scale, the start, the low with its day, and the end", () => {
  const drawn = chart([16460, 15310, 17850])!;
  assert.equal(
    drawn.label,
    "Step line of the treasury at the end of each day, 23 October to 25 October 2026, at today's mainnet " +
      "prices, on an axis from 0. It starts at about 16,460 dollars, is lowest at about 15,310 dollars on 24 October and ends " +
      "at about 17,850 dollars.",
  );
  assert.equal(axisTop(17850), 20000);
  assert.equal(axisTop(0.04), 0.05);
  assert.equal(axisTop(0), 1);
});
