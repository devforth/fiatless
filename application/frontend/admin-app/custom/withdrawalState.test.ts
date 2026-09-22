import assert from "node:assert/strict";
import test from "node:test";

import { attemptsView, withdrawalView } from "./withdrawalState.js";

test("exhausted attempts report the lane's absence proof without denying broadcasts", () => {
  const view = withdrawalView({ status: "failed", failure_code: "attempts_exhausted" });
  assert.equal(view.label, "Failed");
  assert.equal(view.tone, "negative");
  assert.equal(view.chainProof, "No chain payment recorded");
  assert.match(view.why, /released the payout's holds/);
  assert.match(view.why, /will not retry automatically/);
  assert.doesNotMatch(view.why, /[Rr]e-arm|nothing was sent|still in the treasury/);
  assert.ok(!view.why.includes("attempts_exhausted"), "the raw code must not be the explanation");
});

test("an unknown send outcome is never reported as 'never broadcast'", () => {
  // The node never answered, so the bytes may be on chain; "not sent" would invite a second payout.
  const view = withdrawalView({ status: "failed", failure_code: "send_outcome_unknown" });
  assert.match(view.chainProof, /May be on chain/);
  assert.match(view.why, /Check chain inclusion before submitting another payout/);
});

test("a hash is evidence to inspect, not proof of chain inclusion", () => {
  const view = withdrawalView({
    status: "failed",
    failure_code: "attempts_exhausted",
    tx_hash: "0xabc",
  });
  assert.equal(view.chainProof, "Hash recorded — verify on chain");
  assert.match(view.why, /Check its chain outcome/);
  assert.doesNotMatch(view.why, /nothing was sent|released the payout/);
  assert.equal(withdrawalView({ status: "confirmed", tx_hash: "0xabc" }).chainProof, "Confirmed on chain");
});

test("a failure code this console does not know is printed verbatim", () => {
  const view = withdrawalView({ status: "failed", failure_code: "some_new_code" });
  assert.match(view.why, /'some_new_code'/);
  assert.match(view.why, /does not have a description/);
  assert.equal(view.chainProof, "No chain outcome recorded");
});

test("a paid withdrawal reads as paid, and is the only positive tone", () => {
  assert.equal(withdrawalView({ status: "confirmed" }).label, "Paid");
  assert.equal(withdrawalView({ status: "confirmed" }).tone, "positive");
  for (const status of ["queued", "signing", "broadcast", "confirming", "failed"]) {
    assert.notEqual(withdrawalView({ status }).tone, "positive", status);
  }
});

test("an unrecognised status keeps its own spelling", () => {
  const view = withdrawalView({ status: "quarantined" });
  assert.equal(view.label, "quarantined");
  assert.notEqual(view.tone, "positive");
});

test("attempts read as a fraction and flag the exhausted case", () => {
  assert.deepEqual(attemptsView({ attempt_count: 3, max_attempts: 10 }), {
    text: "3 / 10",
    exhausted: false,
  });
  assert.deepEqual(attemptsView({ attempt_count: 10, max_attempts: 10 }), {
    text: "10 / 10",
    exhausted: true,
  });
  // A missing ceiling is not zero: "3 / 0" would claim no attempt was ever allowed.
  assert.deepEqual(attemptsView({ attempt_count: 3 }), { text: "—", exhausted: false });
  assert.deepEqual(attemptsView({}), { text: "—", exhausted: false });
});

test("every described failure has a short form, and it fits a list cell", () => {
  // The list renders shortWhy: a code with only a sentence would leave its list cell blank.
  const codes = [
    "attempts_exhausted", "insufficient_balance", "signing_failed",
    "rejected_before_send", "node_rejected", "protocol_execution_failed",
    "send_outcome_unknown", "expired", "unsigned_claim_lease_expired",
    "reconciliation_lease_expired",
  ];
  for (const code of codes) {
    const view = withdrawalView({ status: "failed", failure_code: code });
    assert.ok(view.shortWhy.length > 0, `${code} has no short form`);
    assert.ok(view.why.length > 0, `${code} has no sentence`);
    // About one line of a list column at 12px.
    assert.ok(view.shortWhy.length <= 48, `${code}: "${view.shortWhy}" is ${view.shortWhy.length}`);
  }
});

test("a row with nothing wrong says nothing", () => {
  const view = withdrawalView({ status: "confirmed", tx_hash: "0xabc" });
  assert.equal(view.why, "");
  assert.equal(view.shortWhy, "");
});
