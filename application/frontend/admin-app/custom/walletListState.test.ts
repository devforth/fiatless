import test from "node:test";
import assert from "node:assert/strict";
import { customerDetails, customerStatus, failureReason } from "./walletListState.js";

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
  assert.deepEqual(Object.keys(details), ["History sync", "Allocation", "Allocation attempts", "Allocation failure", "ID"]);
  assert.equal(details["Allocation failure"], "address_type_unavailable: Not available");
  assert.equal(details.Allocation, "Failed");
  assert.equal(Object.fromEntries(customerDetails({ actual_address_type: "p2wpkh" }))["Address type"], "P2WPKH");
});
