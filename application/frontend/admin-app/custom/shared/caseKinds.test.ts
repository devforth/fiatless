import assert from "node:assert/strict";
import test from "node:test";

import { CASE_KINDS, CASE_TABS, CLOSED_GAP_STATUSES, actionableKinds, caseTabOf } from "./caseKinds.js";
import { offersConsumedNonceExit } from "./consumedNonce.js";
import depositGaps from "../../src/resources/deposit_gaps.js";

const viewer = (permissions: string[]) => ({ permissions });

test("a viewer can act only on the kinds whose door it holds; a runbook-only kind is never actionable", () => {
  const ids = (permissions: string[]) => actionableKinds(viewer(permissions)).map((kind) => kind.id);
  assert.deepEqual(ids(["*"]), ["payout_nonce", "treasury_incident", "deposit_gap", "arrival"]);
  assert.deepEqual(ids(["custom:unrequested_arrivals.decide"]), ["arrival"]);
  assert.deepEqual(ids(["custom:treasury_incidents.acknowledge"]), ["treasury_incident"]);
  assert.deepEqual(ids(["custom:deposit_gaps.credit", "custom:withdrawals.fail_consumed_nonce"]), [
    "payout_nonce",
    "deposit_gap",
  ]);
  // List keys alone are reading, not acting: the observer's grants open no kind.
  assert.deepEqual(
    ids([
      "outbound_reconciliation_cases:list",
      "outbound_canonical_reorg_cases:list",
      "deposit_gaps:list",
      "chain_transactions:list",
    ]),
    [],
  );
  assert.deepEqual(ids([]), []);
  for (const kind of CASE_KINDS) {
    if (kind.door === null) assert.ok(!ids(["*"]).includes(kind.id), kind.id);
  }
});

test("each kind waits in its own tab, and only the open statuses wait", () => {
  const tabs = new Set(CASE_TABS.map((tab) => tab.id));
  for (const kind of CASE_KINDS) {
    assert.ok(tabs.has(kind.tab), kind.id);
    for (const closed of [...CLOSED_GAP_STATUSES, "resolved", "cancelled"])
      assert.ok(!kind.waiting.includes(closed), `${kind.id} waits in ${closed}`);
  }
  // A sweep's case is a withdrawal's, in Outgoing with its tag: there is no Sweeps tab.
  assert.deepEqual(
    CASE_TABS.map((tab) => tab.label),
    ["Outgoing", "Treasury", "Deposit gaps", "Arrivals"],
  );
});

test("the payout kinds split on the nonce exit exactly as the exit door offers it", () => {
  const nonce = CASE_KINDS.find((kind) => kind.id === "payout_nonce")!;
  for (const row of [
    { status: "operator_attention", reason_code: "nonce_consumed_elsewhere" },
    { status: "operator_attention", attention_reason_code: "nonce_consumed_elsewhere" },
    { status: "operator_attention", last_safe_error_code: "reconciliation_nonce_advanced" },
  ]) {
    assert.ok(nonce.waiting.includes(row.status) && offersConsumedNonceExit(row), JSON.stringify(row));
  }
  assert.equal(offersConsumedNonceExit({ status: "operator_attention", reason_code: "something_else" }), false);
});

test("a superseded gap reads as closed, and the gap list names every status it can hold", () => {
  assert.deepEqual([...CLOSED_GAP_STATUSES], ["credited", "resolved", "superseded"]);
  const status = depositGaps.columns?.find((column) => column.name === "status") as {
    enum?: { value: string; label: string }[];
  };
  assert.deepEqual(
    status.enum?.map((entry) => entry.value),
    ["open", ...CLOSED_GAP_STATUSES],
  );
  assert.equal(status.enum?.find((entry) => entry.value === "superseded")?.label, "Closed");
});

test("a tab named in a link opens it; anything else opens Outgoing", () => {
  assert.equal(caseTabOf("treasury"), "treasury");
  assert.equal(caseTabOf("gaps"), "gaps");
  assert.equal(caseTabOf("outgoing"), "outgoing");
  // An old link to the Payouts or the Sweeps tab opens Outgoing, where their cases now are.
  for (const value of [undefined, null, "", "Treasury", "payouts", "outgoing ", 1, "sweeps"])
    assert.equal(caseTabOf(value), "outgoing", String(value));
});
