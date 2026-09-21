import assert from "node:assert/strict";
import test from "node:test";
import { chainAge, chainFilterId, chainHeadFresh, chainPosition, chainRecordId, chainScannerState, previousChainPosition } from "./chainStatus.js";

test("network deep links require a single nonempty JSON string and preserve absent versus invalid filters", () => {
  const id = "ad16e7b1-48e9-4439-97df-6a0d0d71cfeb";
  assert.equal(chainFilterId(JSON.stringify(id)), id);
  assert.equal(chainFilterId(undefined), undefined);
  for (const value of [id, "", '""', '" "', "null", "42", "true", "{}", '["network-id"]', null, [JSON.stringify(id)]]) {
    assert.equal(chainFilterId(value), null, `invalid filter ${JSON.stringify(value)}`);
  }
});

test("scanner and node observations age independently; halts always take priority", () => {
  const now = Date.parse("2026-09-17T12:00:00Z");
  const row = { last_successful_scan_at: "2026-09-17T11:59:20Z", node_heads_observed_at: "2026-09-17T11:59:20Z", scanner_stale: false };
  assert.equal(chainScannerState(row, now), "Scanning");
  assert.equal(chainHeadFresh(row, now), true);
  assert.equal(chainHeadFresh(row, now + 21_000), false);
  assert.equal(chainScannerState(row, now + 260_000), "Stalled");
  assert.equal(chainScannerState({ ...row, halted_at: "2026-09-17T11:59:55Z" }, now), "Halted");
  assert.equal(chainScannerState({ ...row, scanner_stale: true }, now), "Stalled");
  assert.equal(chainScannerState({}, now), "Waiting");
  assert.equal(chainHeadFresh({}, now), false);
  assert.equal(chainHeadFresh({ node_heads_observed_at: "2026-09-18T12:00:00Z" }, now), false);
  assert.equal(chainAge(row.last_successful_scan_at, now), "40 s ago");
  assert.equal(chainAge(null, now), "not recorded");
});

test("identities and block positions preserve resource keys and exact integers", () => {
  assert.equal(chainRecordId({ pk: "network-id", label: "Ethereum" }), "network-id");
  assert.equal(chainRecordId("network-id"), "network-id");
  assert.equal(chainRecordId(null), "");
  assert.equal(chainPosition("9007199254740993"), "9,007,199,254,740,993");
  assert.equal(previousChainPosition("9007199254740993"), "9,007,199,254,740,992");
  assert.equal(chainPosition(9007199254740993), "—");
  assert.equal(chainPosition(null), "—");
  assert.equal(previousChainPosition("0"), "—");
});
