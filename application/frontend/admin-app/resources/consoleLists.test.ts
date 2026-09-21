import assert from "node:assert/strict";
import test from "node:test";

import type { AdminForthResourceInput } from "adminforth";

// Guards for three defects that were live in this console and are all of the
// kind that reads as fine in a diff.
//
// tokens.ts is deliberately absent: it imports ../index.js, which constructs
// the app and needs a database. Everything else here is a plain config module.
//
// wallet_transactions.ts exports a factory taking the deployment's network
// mode; the mode only reaches a request hook's closure, so any value gives the
// same config.
const load = async (name: string): Promise<AdminForthResourceInput> => {
  const exported = (await import(`./${name}.js`)).default;
  return (typeof exported === "function" ? exported("testnet") : exported) as AdminForthResourceInput;
};

const LIST_RESOURCES = [
  "chains",
  "blockchains",
  "coins",
  "chain_transactions",
  "wallet_transactions",
  "confirmation_policy_heads",
  "wallets",
  "withdrawals",
  "deposit_wallets",
  "chain_sync_checkpoints",
  "outbound_reconciliation_cases",
  "outbound_canonical_reorg_cases",
  "audit_events",
  "adminuser",
  "admin_roles",
];

const columnOf = (resource: AdminForthResourceInput, name: string) => {
  const column = resource.columns?.find((c) => c.name === name);
  assert.ok(column, `${resource.resourceId} has no column ${name}`);
  return column as { type?: string; enum?: Array<{ value: unknown; label: string }> };
};

const labelFor = (column: { enum?: Array<{ value: unknown; label: string }> }, value: unknown) =>
  column.enum?.find((entry) => entry.value === value)?.label;

/**
 * AdminForth's boolean cell is not neutral: ValueRenderer.vue paints `true` a
 * green "Yes" and `false` a red "No". On `scanner_stale` that is inverted --
 * `true` is the failure -- so four healthy chains wore four red pills and the
 * loudest thing in the console said "alarm" when nothing was wrong. Declaring
 * the column BOOLEAN again is all it takes to bring that back, and the diff
 * would look like a type correction.
 */
test("a stale scanner is never rendered by AdminForth's boolean cell", async () => {
  for (const name of ["chain_sync_checkpoints", "chain_transactions"]) {
    const column = columnOf(await load(name), "scanner_stale");
    assert.notEqual(column.type, "boolean", `${name}.scanner_stale is back on the boolean cell`);
    assert.equal(labelFor(column, false), "Scanning", `${name}: healthy must read calm`);
    assert.equal(labelFor(column, true), "Stale", `${name}: the failure must say so`);
  }
});

/**
 * Same cell, same measurement: the red "No" that says a chain is switched off
 * measured 3.73:1 against its own pill background, while the green "Yes"
 * beside it cleared 5.92:1. The failing half was the state that signals a
 * problem, and the pill's colours are vendored, so the word is the encoding.
 */
test("a switched-off chain says so in a word that clears contrast", async () => {
  const column = columnOf(await load("chains"), "is_active");
  assert.notEqual(column.type, "boolean");
  assert.equal(labelFor(column, true), "Active");
  assert.equal(labelFor(column, false), "Off");
});

/**
 * blockchain_id declares a foreignResource, so AdminForth hands recordLabel
 * the hydrated `{ label, pk }` and not the uuid (restApi.js rewrites the
 * column before `item._label = resource.recordLabel(item)`). Template-stringing
 * it printed "Show [object Object] / v1" on every policy record.
 */
test("a policy breadcrumb names its chain, whichever shape the id arrives in", async () => {
  const recordLabel = (await load("confirmation_policy_heads")).recordLabel as (
    record: Record<string, unknown>,
  ) => string;

  const hydrated = recordLabel({
    blockchain_id: { label: "Bitcoin (SIGNET)", pk: "b1" },
    policy_version: "1",
  });
  assert.ok(!hydrated.includes("[object"), `breadcrumb still stringifies an object: ${hydrated}`);
  assert.ok(hydrated.includes("Bitcoin (SIGNET)"), hydrated);
  assert.ok(hydrated.includes("v1"), hydrated);

  // The paths that do not post-process hand over the raw uuid.
  assert.ok(recordLabel({ blockchain_id: "b1", policy_version: "2" }).includes("b1"));
  // And a foreign row that could not be hydrated still names something.
  assert.ok(recordLabel({ blockchain_id: { pk: "b9" }, policy_version: "3" }).includes("b9"));
});

/**
 * Without a default sort AdminForth pages an unordered SELECT: the payout
 * queue arrived in no order at all, the audit log oldest-first, and the four
 * chain-sync rows reshuffled between two visits in one session. It is one line
 * per resource and nothing fails when it is missing.
 */
test("every list resource orders its own rows", async () => {
  const missing: string[] = [];
  for (const name of LIST_RESOURCES) {
    const options = (await load(name)).options as { defaultSort?: { columnName?: string } } | undefined;
    const columnName = options?.defaultSort?.columnName;
    if (!columnName) {
      missing.push(name);
      continue;
    }
    // A name typo is a startup error in AdminForth's own validator; catching it
    // here costs one lookup and does not need the app booted.
    columnOf(await load(name), columnName);
  }
  assert.deepEqual(missing, [], `resources with no defaultSort: ${missing.join(", ")}`);
});
