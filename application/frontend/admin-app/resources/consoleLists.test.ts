import assert from "node:assert/strict";
import test from "node:test";

import type { AdminForthResourceInput } from "adminforth";

// tokens.ts is absent on purpose: it imports ../index.js, which needs a database.
// wallet_transactions.ts exports a factory; the mode only reaches a hook closure, so any value will do.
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

// AdminForth's boolean cell paints true as a green "Yes", but for scanner_stale true is the failure.
test("a stale scanner is never rendered by AdminForth's boolean cell", async () => {
  for (const name of ["chain_sync_checkpoints", "chain_transactions"]) {
    const column = columnOf(await load(name), "scanner_stale");
    assert.notEqual(column.type, "boolean", `${name}.scanner_stale is back on the boolean cell`);
    assert.equal(labelFor(column, false), "Scanning", `${name}: healthy must read calm`);
    assert.equal(labelFor(column, true), "Stale", `${name}: the failure must say so`);
  }
});

// The vendor's red "No" pill fails contrast and cannot be themed, so the state is spelled as a word.
test("a switched-off chain says so in a word that clears contrast", async () => {
  const column = columnOf(await load("chains"), "is_active");
  assert.notEqual(column.type, "boolean");
  assert.equal(labelFor(column, true), "Active");
  assert.equal(labelFor(column, false), "Off");
});

// AdminForth hands recordLabel the hydrated { label, pk } of a foreignResource column, not the uuid.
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
  assert.ok(recordLabel({ blockchain_id: { pk: "b9" }, policy_version: "3" }).includes("b9"));
});

// Without defaultSort AdminForth pages an unordered SELECT, and nothing fails when it is missing.
test("every list resource orders its own rows", async () => {
  const missing: string[] = [];
  for (const name of LIST_RESOURCES) {
    const options = (await load(name)).options as { defaultSort?: { columnName?: string } } | undefined;
    const columnName = options?.defaultSort?.columnName;
    if (!columnName) {
      missing.push(name);
      continue;
    }
    columnOf(await load(name), columnName);
  }
  assert.deepEqual(missing, [], `resources with no defaultSort: ${missing.join(", ")}`);
});
