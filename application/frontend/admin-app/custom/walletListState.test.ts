import test from "node:test";
import assert from "node:assert/strict";
import { CUSTOMER_STATUS, customerDetails, customerStatus, failureReason } from "./walletListState.js";

test("a customer address is ready only once allocated and its history is complete", () => {
  const cases: [string, string, string][] = [
    ["active", "completed", "ready"],
    ["active", "pending", "syncing"],
    ["active", "running", "syncing"],
    ["queued", "pending", "not_ready"],
    ["allocating", "pending", "not_ready"],
    ["failed", "pending", "failed"],
    ["active", "failed", "failed"],
    ["queued", "failed", "failed"],
  ];
  for (const [status, history_sync_status, expected] of cases) {
    assert.equal(customerStatus({ status, history_sync_status }), expected, `${status}/${history_sync_status}`);
  }
});

test("a failed address names the failure of the stage that failed", () => {
  assert.equal(failureReason({ status: "failed", history_sync_status: "pending", failure_message: "No signer" }), "No signer");
  assert.equal(failureReason({ status: "active", history_sync_status: "failed", history_sync_failure_message: "Archive node required" }), "Archive node required");
  assert.equal(failureReason({ status: "active", history_sync_status: "completed" }), "");
});

test("customer details leave out empty facts and pair each code with its message", () => {
  const details = Object.fromEntries(customerDetails({
    id: "d-1", status: "failed", actual_address_type: null, history_sync_status: "pending",
    attempt_count: 3, failure_code: "address_type_unavailable", failure_message: "Not available", last_error: null,
  }));
  assert.deepEqual(Object.keys(details), ["History sync", "Allocation", "Attempts", "Allocation failure", "ID"]);
  assert.equal(details["Allocation failure"], "address_type_unavailable: Not available");
  assert.equal(details.Allocation, "Failed");
  assert.equal(Object.fromEntries(customerDetails({ actual_address_type: "p2wpkh" }))["Address type"], "P2WPKH");
  // A ready address reads in the artboard's order, its history as one word.
  const ready = customerDetails({ id: "d-2", created_at: "2026-11-11T08:00:00Z", updated_at: "2026-11-11T08:02:00Z", actual_address_type: "eip55",
    history_sync_status: "completed", history_sync_completed_at: "2026-11-11T08:05:00Z", status: "active", attempt_count: 1 });
  assert.deepEqual(ready.map(([label]) => label), ["Created", "Updated", "Address type", "History sync", "Allocation", "Attempts", "ID"]);
  assert.deepEqual(ready.slice(2).map(([, value]) => value), ["EIP-55", "Completed", "Active", "1", "d-2"]);
  assert.deepEqual(ready.slice(0, 2).map(([, value]) => value), ["11 Nov 2026, 08:00 UTC", "11 Nov 2026, 08:02 UTC"]);
});

test("each customer status is drawn as S draws it: a grey check when ready, a colour only for an exception", () => {
  assert.deepEqual(Object.entries(CUSTOMER_STATUS).map(([id, mark]) => [id, mark.label, mark.tone, mark.icon]), [
    ["ready", "Ready", "ok", "check"], ["syncing", "Syncing", "ok", "clock"], ["not_ready", "Not ready", "warn", "warning"], ["failed", "Failed", "bad", "failed"],
  ]);
});
