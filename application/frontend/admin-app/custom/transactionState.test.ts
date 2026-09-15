import assert from "node:assert/strict";
import test from "node:test";

import {
  TRANSACTION_STATES,
  transactionStateBadge,
  transactionStateSummary,
} from "./transactionState.js";

test("every state the database allows has its own badge", () => {
  // The list mirrors the CHECK on chain_transactions.state. A state added
  // upstream without a badge here would fall through to the neutral one, which
  // is survivable -- but on the four that exist today the console should never
  // be guessing.
  for (const state of TRANSACTION_STATES) {
    const badge = transactionStateBadge(state);
    assert.notEqual(badge.label, state, `${state} should be relabelled for reading`);
    assert.ok(badge.title.length > 0, `${state} should say what it means`);
    assert.ok(badge.pill.includes("dark:"), `${state} should be legible in dark mode`);
    assert.ok(badge.dot.length > 0);
  }
  assert.equal(transactionStateBadge("confirmed").label, "Confirmed");
  assert.equal(transactionStateBadge("reverted").label, "Reverted");
});

test("the four states are visually distinct from each other", () => {
  // Confirmed and reverted reading the same colour is the failure that matters:
  // one is money and the other is money that went away.
  const pills = TRANSACTION_STATES.map((state) => transactionStateBadge(state).pill);
  assert.equal(new Set(pills).size, TRANSACTION_STATES.length);
  const dots = TRANSACTION_STATES.map((state) => transactionStateBadge(state).dot);
  assert.equal(new Set(dots).size, TRANSACTION_STATES.length);
  // Only confirmed is green, and reverted is the only red.
  assert.ok(transactionStateBadge("confirmed").pill.includes("green"));
  assert.ok(transactionStateBadge("reverted").pill.includes("red"));
  assert.ok(!transactionStateBadge("reverted").pill.includes("green"));
  assert.ok(!transactionStateBadge("confirming").pill.includes("green"));
  assert.ok(!transactionStateBadge("detected").pill.includes("green"));
});

test("an unrecognised state keeps its own spelling rather than disappearing", () => {
  // A state this console does not know about must be visible as itself. Both
  // alternatives are worse: rendering nothing hides it, and mapping it onto a
  // known label asserts something about money that nobody checked.
  const badge = transactionStateBadge("quarantined_by_something_new");
  assert.equal(badge.label, "quarantined_by_something_new");
  assert.ok(!badge.pill.includes("green"));
  assert.ok(badge.title.length > 0);
});

test("a missing state renders the console's placeholder, not blank", () => {
  for (const absent of [undefined, null, "", 0, {}, []]) {
    const badge = transactionStateBadge(absent);
    assert.equal(badge.label, "—", `${JSON.stringify(absent)} should render the placeholder`);
    assert.ok(!badge.pill.includes("green"));
  }
});

test("an in-flight state carries the progress that qualifies it", () => {
  // This is the column that replaced Confirmations on the list.
  assert.equal(
    transactionStateSummary({
      state: "confirming",
      confirmation_mode: "count",
      current_confirmation_count: 10,
      required_confirmation_count: 25,
    }).detail,
    "10 / 25",
  );
  assert.equal(
    transactionStateSummary({
      state: "detected",
      confirmation_mode: "count",
      current_confirmation_count: 0,
      required_confirmation_count: 19,
    }).detail,
    "0 / 19",
  );
  // Four of the six families report phases, not counts. Reading "Phase
  // unavailable" there would look like a fault rather than a different chain.
  assert.equal(
    transactionStateSummary({
      state: "confirming",
      confirmation_mode: "finalized_tag",
      current_phase: "included",
      target_phase: "finalized",
    }).detail,
    "Included → Finalized",
  );
  // The label is untouched by the detail.
  assert.equal(transactionStateSummary({ state: "confirming" }).label, "Confirming");
});

test("a settled state shows no progress", () => {
  // "25 / 25" under Confirmed, or "0 / 25" under Reverted, is decoration on a
  // fact that stopped moving.
  for (const state of ["confirmed", "reverted"]) {
    assert.equal(
      transactionStateSummary({
        state,
        confirmation_mode: "count",
        current_confirmation_count: 25,
        required_confirmation_count: 25,
      }).detail,
      null,
      `${state} should carry no progress`,
    );
  }
});

test("progress that says nothing is omitted rather than printed", () => {
  // A row whose confirmation snapshot is missing would otherwise render
  // "Confirming (- / -)", which reads as a count of nothing.
  assert.equal(transactionStateSummary({ state: "confirming", confirmation_mode: "count" }).detail, null);
  assert.equal(transactionStateSummary({ state: "confirming", confirmation_mode: "safe_tag" }).detail, null);
  assert.equal(transactionStateSummary({}).detail, null);
  assert.equal(transactionStateSummary({}).label, "—");
});
