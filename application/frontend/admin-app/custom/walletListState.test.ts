import test from "node:test";
import assert from "node:assert/strict";
import { depositAcceptance, walletAddressType } from "./walletListState.js";

test("deposit acceptance requires both allocation and completed history", () => {
  assert.equal(depositAcceptance({ status: "active", history_sync_status: "completed" }).label, "Yes");
  for (const status of ["queued", "allocating"]) {
    assert.equal(depositAcceptance({ status, history_sync_status: "completed" }).label, "Not yet");
  }
  for (const history_sync_status of ["pending", "running", null]) {
    assert.equal(depositAcceptance({ status: "active", history_sync_status }).label, "Not yet");
  }
  assert.deepEqual(depositAcceptance({ status: "active", history_sync_status: "failed", history_sync_failure_message: "Archive node required" }), {
    label: "No — history failed", tone: "negative", detail: "Archive node required",
  });
  assert.equal(depositAcceptance({ status: "failed", history_sync_status: "pending" }).label, "No — allocation failed");
});

test("address types use recorded evidence and do not call every SegWit address P2WPKH", () => {
  assert.equal(walletAddressType("tb1qexample", null, "Bitcoin"), "SegWit");
  assert.equal(walletAddressType("tb1qexample", "p2wpkh", "Bitcoin"), "P2WPKH");
  assert.equal(walletAddressType("tb1pexample", null, "Bitcoin"), "Taproot");
  assert.equal(walletAddressType(null, null, "Bitcoin"), "—");
});
