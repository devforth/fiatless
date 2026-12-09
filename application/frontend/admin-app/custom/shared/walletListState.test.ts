import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { parse } from "yaml";
import {
  ADDRESS_TYPES,
  CUSTOMER_STATUS,
  acceptsText,
  customerDetails,
  customerStatus,
  failureLink,
  failureReason,
} from "./walletListState.js";
import { RUNBOOK_BASE } from "./runbooks.js";

test("a customer address is ready only once its history is complete", () => {
  const cases: [string | null, string][] = [
    ["completed", "ready"],
    ["pending", "syncing"],
    ["running", "syncing"],
    [null, "syncing"],
    ["failed", "failed"],
  ];
  for (const [history_sync_status, expected] of cases) {
    assert.equal(customerStatus({ history_sync_status }), expected, String(history_sync_status));
  }
});

test("a failed address names its history failure", () => {
  assert.equal(
    failureReason({ history_sync_status: "failed", history_sync_failure_message: "Archive node required" }),
    "Archive node required",
  );
  assert.equal(failureReason({ history_sync_status: "completed" }), "");
});

// HISTORY-FAILED WORDING: each code an address is not swept for reads as one plain text, with the runbook beside it.
test("a wallet Fiatless will not sweep says why in plain words and links what to do", () => {
  for (const code of [
    "history_address_used_before",
    "history_evm_node_state_nonce_nonzero",
    "history_evm_node_state_code_present",
    "history_evm_node_state_balance_mismatch",
  ]) {
    const row = { history_sync_status: "failed", history_sync_failure_code: code, history_sync_failure_message: "raw" };
    assert.match(failureReason(row), /not swept automatically\.$/, code);
    assert.equal(failureLink(row), `${RUNBOOK_BASE}/history#usedbeforefiatless`, code);
    assert.equal(
      Object.fromEntries(customerDetails({ ...row, id: "d-1" }))["History failure"],
      failureReason(row),
      code,
    );
  }
  assert.match(
    failureReason({ history_sync_status: "failed", history_sync_failure_code: "history_address_used_before" }),
    /^Used before Fiatless: /,
  );
  const other = {
    history_sync_status: "failed",
    history_sync_failure_code: "history_x",
    history_sync_failure_message: "Node down",
  };
  assert.equal(failureReason(other), "Node down");
  assert.equal(failureLink(other), "");
});

test("customer details leave out empty facts and pair each code with its message", () => {
  const details = Object.fromEntries(
    customerDetails({
      id: "d-1",
      actual_address_type: null,
      history_sync_status: "failed",
      history_sync_failure_code: "history_archive_required",
      history_sync_failure_message: "Archive node required",
    }),
  );
  assert.deepEqual(Object.keys(details), ["History sync", "History failure", "ID"]);
  assert.equal(details["History failure"], "history_archive_required: Archive node required");
  assert.equal(details["History sync"], "Failed");
  assert.equal(Object.fromEntries(customerDetails({ actual_address_type: "bech32" }))["Address type"], "P2WPKH");
  // A ready address reads in the artboard's order, its history as one word.
  const ready = customerDetails({
    id: "d-2",
    created_at: "2026-11-11T08:00:00Z",
    updated_at: "2026-11-11T08:02:00Z",
    actual_address_type: "evm_hex",
    history_sync_status: "completed",
    history_sync_completed_at: "2026-11-11T08:05:00Z",
  });
  assert.deepEqual(
    ready.map(([label]) => label),
    ["Created", "Updated", "Address type", "History sync", "ID"],
  );
  assert.deepEqual(
    ready.slice(2).map(([, value]) => value),
    ["EIP-55", "Completed", "d-2"],
  );
  assert.deepEqual(
    ready.slice(0, 2).map(([, value]) => value),
    ["11 Nov 2026, 08:00 UTC", "11 Nov 2026, 08:02 UTC"],
  );
});

test("each customer status is drawn as S draws it: a grey check when ready, a colour only for an exception", () => {
  assert.deepEqual(
    Object.entries(CUSTOMER_STATUS).map(([id, mark]) => [id, mark.label, mark.tone, mark.icon]),
    [
      ["ready", "Ready", "ok", "check"],
      ["syncing", "Syncing", "ok", "clock"],
      ["failed", "Failed", "bad", "failed"],
    ],
  );
});

test("every address type the API names has a label, and no label names another", () => {
  const spec = parse(readFileSync(new URL("../../../../backend/api/fiatless-v1.yaml", import.meta.url), "utf8"));
  const types: string[] = spec.components.schemas.AddressType.enum;
  assert.ok(types.length >= 5, "the spec lists the address types");
  assert.deepEqual(Object.keys(ADDRESS_TYPES).sort(), [...types].sort());
  for (const type of types)
    assert.notEqual(Object.fromEntries(customerDetails({ actual_address_type: type }))["Address type"], type);
});

test("an address accepts every asset of its network, or the listed ones", () => {
  assert.equal(acceptsText(true, ["TRX", "USDT"], "TRON Nile"), "All assets on TRON Nile");
  assert.equal(acceptsText(true, []), "All assets");
  assert.equal(acceptsText(false, ["TRX", "USDT"]), "TRX, USDT");
  assert.equal(acceptsText(false, null), "—");
});
