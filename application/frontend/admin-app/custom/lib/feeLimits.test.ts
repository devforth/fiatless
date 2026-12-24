import assert from "node:assert/strict";
import test from "node:test";

import {
  estimationInput,
  estimationPayload,
  feeLimitsInput,
  feeLimitsPayload,
  feeLimitsText,
  fromWei,
  toBasisPoints,
  toWei,
  type FeePolicy,
} from "./feeLimits.js";

// Ethereum's compiled default: 200,000 gas, 50 gwei, 0.005 ETH.
const ethereum: FeePolicy = {
  revision: "1",
  maximum_gas_limit: "200000",
  maximum_fee_per_gas_atomic: "50000000000",
  maximum_total_fee_atomic: "5000000000000000",
  gas_headroom_bps: 12000,
  base_fee_headroom_bps: 20000,
  slow_fee_multiplier_bps: 10000,
  normal_fee_multiplier_bps: 12000,
  fast_fee_multiplier_bps: 15000,
  created_at: "2026-11-25T00:00:00Z",
};

test("amounts go to wei and back exactly, with no Number in between", () => {
  assert.equal(toWei("50", 9), "50000000000");
  assert.equal(toWei("0.05", 9), "50000000");
  assert.equal(toWei(" 1.000000001 ", 9), "1000000001");
  assert.equal(toWei("0.005", 18), "5000000000000000");
  // Past a Number's 2^53 and still exact.
  assert.equal(toWei("123456789.123456789123456789", 18), "123456789123456789123456789");
  for (const refused of ["", "0", "0.0", "-1", "1e9", "1,5", "0.0000000001", "abc", "1.", ".5"]) {
    assert.equal(toWei(refused, 9), null, refused);
  }
  assert.equal(toWei("1" + "0".repeat(60), 18), null, "past uint256");
  assert.equal(fromWei("50000000000", 9), "50");
  assert.equal(fromWei("5000000000000000", 18), "0.005");
  assert.equal(fromWei("1", 18), "0.000000000000000001");
});

test("the network page reads the limits in gas, gwei and the network's coin", () => {
  assert.equal(feeLimitsText(ethereum, "ETH"), "200,000 gas · 50 gwei · 0.005 ETH");
  assert.equal(feeLimitsText(null, "ETH"), "Not set: this network only receives");
});

test("the form starts from the newest limits and sends them in wei", () => {
  const input = feeLimitsInput(ethereum);
  assert.deepEqual(input, { gas: "200000", gwei: "50", total: "0.005" });
  assert.deepEqual(feeLimitsPayload({ ...input, gwei: "60" }, "ETH"), {
    payload: {
      maximum_gas_limit: 200000,
      maximum_fee_per_gas_atomic: "60000000000",
      maximum_total_fee_atomic: "5000000000000000",
    },
  });
  // A network with none: the gas ceiling every payout fits, and the two fee ceilings the operator names.
  assert.deepEqual(feeLimitsInput(null), { gas: "200000", gwei: "", total: "" });
});

test("a limit the backend would refuse is named before anything is sent", () => {
  const valid = { gas: "200000", gwei: "50", total: "0.005" };
  for (const [input, error] of [
    [{ ...valid, gas: "0" }, "Max gas must be a whole number above 0."],
    [{ ...valid, gas: "1.5" }, "Max gas must be a whole number above 0."],
    [{ ...valid, gas: "9007199254740993" }, "Max gas must be a whole number above 0."],
    [{ ...valid, gwei: "" }, "Max gas price must be an amount of gwei above 0, with at most 9 decimals."],
    [{ ...valid, total: "0" }, "Max fee must be an amount of BNB above 0, with at most 18 decimals."],
  ] as const) {
    assert.deepEqual(feeLimitsPayload(input, "BNB"), { error }, JSON.stringify(input));
  }
});

// The backend's policy check: each of the five is 10000 to 100000 basis points, and slow <= normal <= fast.
test("the estimation shows as percents and goes to the backend in basis points, each in the backend's range", () => {
  assert.deepEqual(estimationInput(ethereum), { gas: "120", base: "200", slow: "100", normal: "120", fast: "150" });
  assert.deepEqual(estimationPayload({ gas: "120", base: "250.5", slow: "100", normal: "120.25", fast: "1000" }), {
    payload: {
      gas_headroom_bps: 12000,
      base_fee_headroom_bps: 25050,
      slow_fee_multiplier_bps: 10000,
      normal_fee_multiplier_bps: 12025,
      fast_fee_multiplier_bps: 100000,
    },
  });
  // A network with none, or a field left blank: the backend keeps its own.
  assert.deepEqual(estimationInput(null), { gas: "", base: "", slow: "", normal: "", fast: "" });
  assert.deepEqual(estimationPayload({ ...estimationInput(null), base: "300" }), {
    payload: { base_fee_headroom_bps: 30000 },
  });
  for (const percent of ["99.99", "1000.01", "1.5e2", "120.005", "-120", "abc"]) {
    assert.deepEqual(
      estimationPayload({ ...estimationInput(ethereum), gas: percent }),
      { error: "Each estimation percent is 100 to 1000, with at most 2 decimals." },
      percent,
    );
  }
  for (const speeds of [
    { slow: "130", normal: "120", fast: "150" },
    { slow: "100", normal: "160", fast: "150" },
  ]) {
    assert.deepEqual(
      estimationPayload({ ...estimationInput(ethereum), ...speeds }),
      { error: "Priority fees: slow at most normal, normal at most fast." },
      JSON.stringify(speeds),
    );
  }
  assert.equal(toBasisPoints(" 120.5 "), 12050);
  assert.equal(toBasisPoints("100"), 10000);
});
