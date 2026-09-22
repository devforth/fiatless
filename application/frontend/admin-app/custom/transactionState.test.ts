import assert from "node:assert/strict";
import test from "node:test";

import { TONES } from "./consoleTone.js";
import {
  TRANSACTION_STATES,
  transactionStateBadge,
  transactionStateSummary,
} from "./transactionState.js";

test("every state the database allows has its own badge", () => {
  for (const state of TRANSACTION_STATES) {
    const badge = transactionStateBadge(state);
    assert.notEqual(badge.label, state, `${state} should be relabelled for reading`);
    assert.ok(badge.title.length > 0, `${state} should say what it means`);
    assert.ok(badge.pill === TONES[badge.tone].pill, `${state} should use a console tone`);
    assert.ok(badge.dot.length > 0);
  }
  assert.equal(transactionStateBadge("detected").label, "Pending");
  assert.equal(transactionStateBadge("confirmed").label, "Confirmed");
  assert.equal(transactionStateBadge("reverted").label, "Reverted");
});

test("the four states are visually distinct from each other", () => {
  const pills = TRANSACTION_STATES.map((state) => transactionStateBadge(state).pill);
  assert.equal(new Set(pills).size, TRANSACTION_STATES.length);
  const dots = TRANSACTION_STATES.map((state) => transactionStateBadge(state).dot);
  assert.equal(new Set(dots).size, TRANSACTION_STATES.length);
  assert.equal(transactionStateBadge("confirmed").tone, "positive");
  assert.equal(transactionStateBadge("reverted").tone, "negative");
  assert.equal(transactionStateBadge("confirming").tone, "warning");
  assert.equal(transactionStateBadge("detected").tone, "neutral");
});

test("an unrecognised state keeps its own spelling rather than disappearing", () => {
  const badge = transactionStateBadge("quarantined_by_something_new");
  assert.equal(badge.label, "quarantined_by_something_new");
  assert.notEqual(badge.tone, "positive");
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
  assert.equal(
    transactionStateSummary({
      state: "confirming",
      confirmation_mode: "count",
      current_confirmation_count: 10,
      required_confirmation_count: 25,
    }).detail,
    "10 of 25",
  );
  assert.equal(
    transactionStateSummary({
      state: "detected",
      confirmation_mode: "count",
      current_confirmation_count: 0,
      required_confirmation_count: 19,
    }).detail,
    "0 of 19",
  );
  assert.equal(
    transactionStateSummary({
      state: "confirming",
      confirmation_mode: "finalized_tag",
      current_phase: "included",
      target_phase: "finalized",
    }).detail,
    "Included → Finalized",
  );
  assert.equal(transactionStateSummary({ state: "confirming" }).label, "Confirming");
});

test("a settled state shows no progress", () => {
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
  assert.equal(transactionStateSummary({ state: "confirming", confirmation_mode: "count" }).detail, null);
  assert.equal(transactionStateSummary({ state: "confirming", confirmation_mode: "safe_tag" }).detail, null);
  assert.equal(transactionStateSummary({}).detail, null);
  assert.equal(transactionStateSummary({}).label, "—");
});
