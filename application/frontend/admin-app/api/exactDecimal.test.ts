import assert from "node:assert/strict";
import test from "node:test";

import {
  absExactDecimal,
  addExactDecimals,
  approximateDecimalWeight,
  canonicalExactDecimal,
  formatAssetAmount,
  isNonZeroExactDecimal,
  isPositiveExactDecimal,
  multiplyExactDecimals,
  USD_DECIMALS,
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

test("multiplies a balance by a rate exactly, at full scale", () => {
  // The float answer to this one is 0.020000000000000004.
  assert.equal(multiplyExactDecimals("0.1", "0.2"), "0.02");
  // A wallet's balance at a reference price. numeric arrives with its zeros.
  assert.equal(multiplyExactDecimals("163.000000", "0.9999"), "162.9837");
  assert.equal(multiplyExactDecimals("0.5", "100000.5"), "50000.25");
  // An 18-decimal token at an 8-decimal price: scales ADD, and every digit of
  // the product survives. A rounded multiply would answer 2521.87654321.
  assert.equal(
    multiplyExactDecimals("1.000000000000000001", "2521.87654321"),
    "2521.87654321000000252187654321",
  );
  assert.equal(multiplyExactDecimals("-2.5", "4"), "-10");
  assert.equal(multiplyExactDecimals("0", "123.45"), "0");
  // Beyond Number.MAX_SAFE_INTEGER in both operands.
  assert.equal(
    multiplyExactDecimals("9007199254740993", "9007199254740993"),
    "81129638414606699710187514626049",
  );
  for (const bad of ["1e3", "NaN", "", "12,34", null]) {
    assert.throws(() => multiplyExactDecimals(bad, "2"), /invalid decimal value/);
    assert.throws(() => multiplyExactDecimals("2", bad), /invalid decimal value/);
  }
});

test("a USD figure stops at cents and still never rounds up", () => {
  assert.deepEqual(formatAssetAmount("3048.999", USD_DECIMALS), {
    text: "3,048.99",
    exact: "3048.999",
    truncated: true,
  });
  // A value too small to spell in cents is not zero, and must not read as zero.
  assert.equal(formatAssetAmount("0.004", USD_DECIMALS).text, "<0.01");
  assert.equal(formatAssetAmount("0.000000000000056185047", USD_DECIMALS).text, "<0.01");
  assert.equal(formatAssetAmount("50163.2337", USD_DECIMALS).text, "50,163.23");
  assert.equal(formatAssetAmount("0", USD_DECIMALS).text, "0");
  // The default width is a token headline's and is unchanged by the parameter.
  assert.equal(formatAssetAmount("3048.999").text, "3,048.999");
  assert.equal(formatAssetAmount("0.004").text, "0.004");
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

test("a balance headline groups, trims and keeps the exact value beside it", () => {
  // The treasury row on the owner's stack.
  assert.deepEqual(formatAssetAmount("37909.756215"), {
    text: "37,909.756215",
    exact: "37909.756215",
    truncated: false,
  });
  // The deposit wallet's: numeric arrives with its trailing zeros.
  assert.deepEqual(formatAssetAmount("163.000000"), {
    text: "163",
    exact: "163",
    truncated: false,
  });
  assert.equal(formatAssetAmount("0").text, "0");
  assert.equal(formatAssetAmount("1234567.5").text, "1,234,567.5");
  assert.equal(formatAssetAmount("-2500.25").text, "-2,500.25");
  assert.equal(formatAssetAmount("not-a-number").text, "-");
});

test("an 18-decimal amount is cut, never rounded up, and says it was cut", () => {
  const wei = formatAssetAmount("1.999999999999999999");
  assert.equal(wei.text, "1.99999999", "rounding a balance up would overstate it");
  assert.equal(wei.exact, "1.999999999999999999");
  assert.equal(wei.truncated, true);

  // Exactly at the display width nothing is lost.
  const eight = formatAssetAmount("0.12345678");
  assert.equal(eight.text, "0.12345678");
  assert.equal(eight.truncated, false);
});

test("a non-zero balance never renders as zero", () => {
  const dust = formatAssetAmount("0.000000000000000001");
  assert.equal(dust.text, "<0.00000001");
  assert.equal(dust.exact, "0.000000000000000001");
  assert.equal(dust.truncated, true);
  assert.equal(formatAssetAmount("-0.000000000000000001").text, "-<0.00000001");
  // A real zero still says zero.
  assert.equal(formatAssetAmount("0.000000000000000000").text, "0");
});

test("pending is shown only when there is something pending", () => {
  assert.equal(isNonZeroExactDecimal("0"), false);
  assert.equal(isNonZeroExactDecimal("0.000000"), false);
  assert.equal(isNonZeroExactDecimal("-0.0"), false);
  assert.equal(isNonZeroExactDecimal("0.000000000000000001"), true);
  assert.equal(isNonZeroExactDecimal("-12.5"), true);
  assert.equal(isNonZeroExactDecimal("nonsense"), false);
});
