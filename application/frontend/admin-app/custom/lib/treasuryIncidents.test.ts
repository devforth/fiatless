import assert from "node:assert/strict";
import test from "node:test";

import { incidentLine } from "./treasuryIncidents.js";

test("a treasury spend from outside is Spent outside Fiatless, the name a deposit address's outside spend shares", () => {
  assert.deepEqual(incidentLine({ kind: "outside_outflow", amount: "-0.05", symbol: "ETH" }), {
    what: "Spent outside Fiatless",
    amount: "0.05 ETH",
  });
  assert.deepEqual(incidentLine({ kind: "outside_outflow", amount: "40", symbol: "TRX" }), {
    what: "Treasury moved outside Fiatless",
    amount: "+40 TRX",
  });
  assert.deepEqual(incidentLine({ kind: "outside_outflow", amount: "-0.123456789", symbol: null }), {
    what: "Spent outside Fiatless",
    amount: "0.12345678…",
  });
});

test("every other kind keeps its own sentence", () => {
  assert.deepEqual(incidentLine({ kind: "reserved_input_spent", amount: "-0.001", symbol: "BTC" }), {
    what: "A payout's reserved coin was spent outside Fiatless",
    amount: "-0.001 BTC",
  });
  for (const kind of [
    "fee_hold_overrun",
    "transfer_shortfall",
    "failed_payout_landed",
    "confirmed_payout_failed",
    "rent_hold_overrun",
  ]) {
    const line = incidentLine({ kind, amount: "-1", symbol: "SOL" });
    assert.equal(line.what, `Treasury incident: ${kind.replace(/_/g, " ")}`);
    assert.notEqual(line.what, "Spent outside Fiatless", kind);
  }
});
