import test from "node:test";
import assert from "node:assert/strict";

import { outflowOf } from "../api/depositGaps.js";
import { RUNBOOK_BASE, RUNBOOK_SECTIONS, runbookLink, type RunbookCase } from "./runbooks.js";

test("every case links a one-word heading of the one runbook, by GitHub's anchor", () => {
  assert.match(RUNBOOK_BASE, /^https:\/\/[^#?]+\/docs\/runbooks\/lane-backlog-alerts\.md$/);
  for (const [kind, heading] of Object.entries(RUNBOOK_SECTIONS)) {
    // A heading of one word keeps GitHub's anchor its lower case; a space or a dot would change it.
    assert.match(heading, /^[A-Z][A-Za-z]+$/, kind);
    assert.equal(runbookLink(kind as RunbookCase), `${RUNBOOK_BASE}#${heading.toLowerCase()}`);
  }
  assert.equal(runbookLink("ledger_above_chain"), `${RUNBOOK_BASE}#ledgerabovechain`);
});

test("each cause the outflow read names has a section, the double count with the alarm's own", () => {
  const kinds = [{ credit_id: "c" }, { tx_hash: "h" }, {}].map((row) => outflowOf(row).kind);
  assert.deepEqual(kinds, ["counted_twice", "spent_outside", "ledger_counts_more"]);
  for (const kind of kinds) assert.equal(RUNBOOK_SECTIONS[kind], "LedgerAboveChain", kind);
});

test("the sections the plan names, and the reorg one, are all linked", () => {
  const linked = new Set(Object.values(RUNBOOK_SECTIONS));
  for (const heading of [
    "LedgerAboveChain", "TreasuryIncidentsUnacknowledged", "DepositGapsOpen", "UnrequestedArrivalsOpen",
    "OutboundReconciliationNeedsAnOperator", "OutboundReorgCasesOpen", "FailedPayoutLanded",
  ]) {
    assert.ok(linked.has(heading as never), heading);
  }
  // A sweep's case is a withdrawal's and links the payout sections; the old engine's sections are no case's.
  for (const heading of ["SweepReconciliationNeedsAnOperator", "SweepReorgCasesOpen"]) assert.ok(!linked.has(heading as never), heading);
});
