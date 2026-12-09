import assert from "node:assert/strict";
import test from "node:test";

import { confirmationMark, formatConfirmationProgress, listStatus } from "./confirmationProgress.js";

test("renders the persisted Tron 5/19 snapshot without recalculation", () => {
  const progress = formatConfirmationProgress({
    current_confirmation_count: "5",
    required_confirmation_count: "19",
    remaining_confirmation_count: "14",
    progress_percent: "26",
    scanner_stale: false,
  });

  assert.deepEqual(progress, {
    headline: "5 / 19",
    remaining: "14 remaining",
    percent: "26%",
    stale: false,
  });
});

test("keeps large persisted integers as exact strings", () => {
  const progress = formatConfirmationProgress({
    state: "confirming",
    current_confirmation_count: "900719925474099312345",
    required_confirmation_count: "900719925474099312399",
    remaining_confirmation_count: "54",
    progress_percent: "99",
    scanner_stale: "true",
  });

  assert.equal(progress.headline, "900719925474099312345 / 900719925474099312399");
  assert.equal(progress.remaining, "54 remaining");
  assert.equal(progress.percent, "99%");
  assert.equal(progress.stale, true);
});

test("does not recalculate persisted remaining or percent values", () => {
  const progress = formatConfirmationProgress({
    current_confirmation_count: "5",
    required_confirmation_count: "19",
    remaining_confirmation_count: "7",
    progress_percent: "41",
  });

  assert.equal(progress.remaining, "7 remaining");
  assert.equal(progress.percent, "41%");
});

// The S lists, the payment drawer and the transaction page read one mark (owner, CONFIRMATION COUNTS).
const count = (state: string, current: unknown, required: unknown, extra: Record<string, unknown> = {}) =>
  confirmationMark({ state, current_confirmation_count: current, required_confirmation_count: required, ...extra });

test("a confirming row of a counting network says Confirming 2/6, and its details 2 of 6", () => {
  const mark = count("confirming", "2", "6");
  assert.equal(listStatus(mark), "Confirming 2/6");
  assert.deepEqual(
    [mark.word, mark.tone, mark.icon, mark.progress, mark.confirmations],
    ["Confirming", "ok", "clock", "2 of 6", "2 of 6"],
  );
  assert.deepEqual(
    mark.steps.map((step) => step.state),
    ["done", "now", "todo"],
  );
});

test("a confirmed row carries no numbers in a list, and reads the required count as met in its details", () => {
  const mark = count("confirmed", "178148", "6");
  assert.equal(listStatus(mark), "Confirmed");
  assert.deepEqual([mark.tone, mark.icon, mark.progress, mark.confirmations], ["good", "check", "", "6 of 6"]);
  assert.deepEqual(
    mark.steps.map((step) => step.state),
    ["done", "done", "done"],
  );
});

test("a pending row is Pending in a list, with its 0 of 25 beside the drawer's status only", () => {
  const mark = count("detected", 0, 25);
  assert.equal(listStatus(mark), "Pending");
  assert.deepEqual([mark.progress, mark.confirmations], ["0 of 25", "0 of 25"]);
  assert.deepEqual(
    mark.steps.map((step) => step.state),
    ["now", "todo", "todo"],
  );
});

test("a missing rule prints no number: never 2/-, -/6 or of", () => {
  for (const [current, required] of [
    [null, "6"],
    ["2", null],
    [undefined, undefined],
    ["", ""],
    ["2", "0"],
  ]) {
    const mark = count("confirming", current, required);
    assert.equal(listStatus(mark), "Confirming", `${current}/${required}`);
    assert.equal(mark.progress, "");
    assert.equal(mark.confirmations, "");
  }
  assert.equal(confirmationMark({ state: "confirmed" }).confirmations, "");
});

test("a reverted row is the failure mark with no numbers and no steps", () => {
  const mark = count("reverted", 0, 6);
  assert.deepEqual(
    [listStatus(mark), mark.tone, mark.icon, mark.progress, mark.confirmations, mark.steps.length],
    ["Reverted", "bad", "failed", "", "", 0],
  );
});

test("a stale scanner freezes the count, so an in-flight row says Stalled instead", () => {
  const mark = count("confirming", "2", "6", { scanner_stale: true });
  assert.deepEqual([listStatus(mark), mark.tone, mark.icon, mark.progress], ["Stalled", "warn", "warning", ""]);
  assert.equal(mark.confirmations, "2 of 6");
  // A settled row is final whatever the scanner does.
  assert.equal(listStatus(count("confirmed", "9", "6", { scanner_stale: "true" })), "Confirmed");
});

test("a row the confirmation worker has not counted yet is Pending, though scanner_stale still holds its default", () => {
  const fresh = { scanner_stale: true, processed_position: null };
  const mark = count("detected", "0", "25", fresh);
  assert.deepEqual([listStatus(mark), mark.tone, mark.icon, mark.progress], ["Pending", "ok", "clock", "0 of 25"]);
  assert.equal(formatConfirmationProgress({ state: "detected", ...fresh }).stale, false);
  // Counted against a stale scanner, even with no confirmation yet, it is Stalled.
  const counted = count("detected", "0", "25", { scanner_stale: true, processed_position: "57" });
  assert.deepEqual([listStatus(counted), counted.progress], ["Stalled", ""]);
  assert.equal(
    formatConfirmationProgress({ state: "detected", scanner_stale: true, processed_position: "57" }).stale,
    true,
  );
});

test("an unknown state keeps its own spelling and never reads as settled", () => {
  const mark = count("quarantined", "2", "6");
  assert.deepEqual([listStatus(mark), mark.tone], ["quarantined", "ok"]);
  assert.equal(listStatus(confirmationMark({})), "—");
});
