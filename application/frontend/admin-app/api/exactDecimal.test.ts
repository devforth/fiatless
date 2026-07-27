import assert from "node:assert/strict";
import test from "node:test";

import {
  absExactDecimal,
  addExactDecimals,
  approximateDecimalWeight,
  canonicalExactDecimal,
  isPositiveExactDecimal,
} from "../custom/exactDecimal.js";

test("canonicalizes decimal strings without Number", () => {
  assert.equal(canonicalExactDecimal("000123.450000"), "123.45");
  assert.equal(canonicalExactDecimal("-.500"), "-0.5");
  assert.equal(canonicalExactDecimal("-0.000"), "0");
  assert.equal(canonicalExactDecimal("90071992547409931234567890.123456789"), "90071992547409931234567890.123456789");
});

test("adds mixed-scale and very large values exactly", () => {
  assert.equal(addExactDecimals("0.1", "0.2"), "0.3");
  assert.equal(addExactDecimals("1000000000000000000000000000000.0001", "0.0009"), "1000000000000000000000000000000.001");
  assert.equal(addExactDecimals("5", "-7.25"), "-2.25");
});

test("validates positivity and absolute values as decimals", () => {
  assert.equal(absExactDecimal("-123.4500"), "123.45");
  assert.equal(isPositiveExactDecimal("0.000000000000000001"), true);
  assert.equal(isPositiveExactDecimal("0"), false);
  assert.equal(isPositiveExactDecimal("-1"), false);
  assert.equal(isPositiveExactDecimal("1e3"), false);
  assert.equal(isPositiveExactDecimal("NaN"), false);
});

test("numeric approximation is isolated to chart weighting", () => {
  assert.equal(approximateDecimalWeight("-2.5"), 2.5);
  assert.equal(approximateDecimalWeight("not-a-number"), 0);
  assert.equal(approximateDecimalWeight(`1${"0".repeat(400)}`), Number.MAX_VALUE);
});
