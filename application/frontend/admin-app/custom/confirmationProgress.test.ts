import assert from "node:assert/strict";
import test from "node:test";

import { formatConfirmationProgress } from "./confirmationProgress.js";

test("renders the persisted Tron 5/19 snapshot without recalculation", () => {
  const progress = formatConfirmationProgress({
    confirmation_mode: "count",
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
    confirmation_mode: "count",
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
    confirmation_mode: "count",
    current_confirmation_count: "5",
    required_confirmation_count: "19",
    remaining_confirmation_count: "7",
    progress_percent: "41",
  });

  assert.equal(progress.remaining, "7 remaining");
  assert.equal(progress.percent, "41%");
});

test("renders phase finality while persisted numeric fields are null", () => {
  const progress = formatConfirmationProgress({
    confirmation_mode: "validated",
    current_confirmation_count: null,
    required_confirmation_count: null,
    remaining_confirmation_count: null,
    progress_percent: null,
    current_phase: "pending_validation",
    target_phase: "validated",
    scanner_stale: false,
  });

  assert.deepEqual(progress, {
    headline: "Pending validation → Validated",
    remaining: null,
    percent: null,
    stale: false,
  });
});
