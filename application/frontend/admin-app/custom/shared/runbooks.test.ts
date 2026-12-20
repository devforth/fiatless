import test from "node:test";
import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";

import { outflowOf } from "../../src/api/depositGaps.js";
import {
  DEFAULT_DOCS_URL,
  RUNBOOK_BASE,
  RUNBOOK_PAGES,
  RUNBOOK_SECTIONS,
  runbookLink,
  type RunbookCase,
} from "./runbooks.js";

test("every case links a one-word section of an alert page on the docs site, by its anchor", () => {
  assert.equal(RUNBOOK_BASE, `${DEFAULT_DOCS_URL}/operate/alerts`);
  for (const [kind, heading] of Object.entries(RUNBOOK_SECTIONS)) {
    // A heading of one word is its own anchor in lower case; a space or a dot would change it.
    assert.match(heading, /^[A-Z][A-Za-z]+$/, kind);
    assert.match(RUNBOOK_PAGES[heading], /^[a-z]+$/, heading);
    assert.equal(
      runbookLink(kind as RunbookCase),
      `${RUNBOOK_BASE}/${RUNBOOK_PAGES[heading]}#${heading.toLowerCase()}`,
    );
  }
  assert.equal(runbookLink("ledger_above_chain"), `${RUNBOOK_BASE}/deposits#ledgerabovechain`);
  assert.equal(
    runbookLink("outbound_reorg", "https://docs.example"),
    "https://docs.example/operate/alerts/payouts#outboundreorgcasesopen",
  );
});

test("each cause the outflow read names has a section, the double count with the alarm's own", () => {
  const kinds = [{ credit_id: "c" }, { tx_hash: "h" }, {}].map((row) => outflowOf(row).kind);
  assert.deepEqual(kinds, ["counted_twice", "spent_outside", "ledger_counts_more"]);
  for (const kind of kinds) assert.equal(RUNBOOK_SECTIONS[kind], "LedgerAboveChain", kind);
});

test("the sections the plan names, and the reorg one, are all linked", () => {
  const linked = new Set(Object.values(RUNBOOK_SECTIONS));
  for (const heading of [
    "LedgerAboveChain",
    "TreasuryIncidentsUnacknowledged",
    "DepositGapsOpen",
    "UnrequestedArrivalsOpen",
    "OutboundReconciliationNeedsAnOperator",
    "OutboundReorgCasesOpen",
    "FailedPayoutLanded",
  ]) {
    assert.ok(linked.has(heading as never), heading);
  }
  // A sweep's case is a withdrawal's and links the payout sections; the old engine's sections are no case's.
  for (const heading of ["SweepReconciliationNeedsAnOperator", "SweepReorgCasesOpen"])
    assert.ok(!linked.has(heading as never), heading);
});

// CONSOLE_DOCS_URL moves every docs link only while one constant spells the default site.
test("the console spells the default docs site once, here", () => {
  const spelled: string[] = [];
  for (const root of ["../../custom", "../../src"]) {
    const dir = new URL(`${root}/`, import.meta.url);
    for (const name of readdirSync(dir, { recursive: true, encoding: "utf8" })) {
      // A build's own copies (.adminforth) are not sources.
      if (!/\.(ts|vue)$/.test(name) || /\.(test|e2e)\.ts$/.test(name) || /(^|\/)\./.test(name)) continue;
      if (readFileSync(new URL(name, dir), "utf8").includes("fiatless.devforth.io")) spelled.push(`${root}/${name}`);
    }
  }
  assert.deepEqual(spelled, ["../../custom/shared/runbooks.ts"]);
});
