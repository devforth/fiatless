import assert from "node:assert/strict";
import test from "node:test";
import { ACTION_GROUPS, auditDay, auditFilters, auditSentence } from "./auditEvents.js";

test("audit filters search the full log, escape literal search and include the full final day", () => {
  const filters = auditFilters({ find: "50%_", who: "automation", what: "payouts", from: "2026-09-14", to: "2026-09-16" });
  assert.equal(filters[0].subFilters?.[0].value, "%50\\%\\_%");
  assert.equal(filters[1].operator, "or");
  assert.ok(filters[2].subFilters?.some(filter => filter.value === "admin_console.withdrawals.%"));
  assert.equal(filters[4].value, new Date("2026-09-17T00:00:00").toISOString());
  assert.equal(filters[4].operator, "lt");
});

// The connector's semantics for the filters auditFilters builds, over one row.
function matches(filter: { field?: string; operator: string; value?: unknown; subFilters?: unknown[] }, row: Record<string, string>): boolean {
  const children = (filter.subFilters ?? []) as Parameters<typeof matches>[0][];
  if (filter.operator === "and") return children.every((child) => matches(child, row));
  if (filter.operator === "or") return children.some((child) => matches(child, row));
  const values = filter.value as string[];
  if (filter.operator === "in") return values.includes(row[filter.field!]);
  if (filter.operator === "nin") return !values.includes(row[filter.field!]);
  throw new Error(`unmodelled operator ${filter.operator}`);
}

test("the console's own automatic rows are filed under Automation, and one row from every writer lands in exactly one group", async () => {
  const { CODE_LIMIT_ACTOR } = await import("../twoFactor.js");
  const { CONSOLE_STARTUP_ACTOR } = await import("../seedRoles.js");
  const rows = [
    { actor_type: "admin_user", actor_id: "owner@example.com", person: true },
    { actor_type: "admin_user", actor_id: CODE_LIMIT_ACTOR, person: false },
    { actor_type: "admin_user", actor_id: CONSOLE_STARTUP_ACTOR, person: false },
    { actor_type: "operator", actor_id: "cli-operator", person: true },
    { actor_type: "worker", actor_id: "confirmation-worker", person: false },
    { actor_type: "system", actor_id: "fiatless", person: false },
  ];
  const [people] = auditFilters({ find: "", who: "people", what: "", from: "", to: "" });
  const [automation] = auditFilters({ find: "", who: "automation", what: "", from: "", to: "" });
  for (const { person, ...row } of rows) {
    assert.equal(matches(people, row), person, `People and ${row.actor_id}`);
    assert.equal(matches(automation, row), !person, `Automation and ${row.actor_id}`);
  }
  assert.equal(auditSentence({ actor_type: "admin_user", actor_id: CODE_LIMIT_ACTOR, action: "admin_console.admin_users.edit" }),
    "Automation requested an account change.");
});

// SQL ILIKE: % is any run, _ any one character.
const like = (pattern: string, value: string) =>
  new RegExp(`^${pattern.replace(/\./g, "\\.").replace(/%/g, ".*").replace(/_/g, ".")}$`).test(value);

test("every action a writer records falls in a filter group", () => {
  const written = [
    "withdrawal.canonical_reorg_detected", "outbound_reconciliation_case.confirmed", "admin_console.withdrawals.create",
    "chain_asset.sweep_policy", "sweep.canonical_reorg_timed_out", "admin_console.coins.create",
    "chain_sync_checkpoint.clear_halt", "ledger.chain_effects.reversed", "history.resume",
    "admin_console.confirmation_policy.configure", "admin_console.blockchains.configure",
    "admin_console.rate_sources.configure", "admin_console.admin_users.delete", "admin_console.admin_roles.edit",
    "admin_console.treasury_incidents.acknowledge", "admin_console.treasury.count", "treasury.count",
    "admin_console.treasury.receive",
    "admin_console.withdrawals.fail_consumed_nonce", "withdrawal.failed_on_consumed_nonce",
    "admin_console.withdrawals.fail", "withdrawal.failed_by_operator",
    "admin_console.admin_roles.seed", "admin_console.admin_users.twofa_locked",
  ];
  for (const action of written) {
    const groups = Object.entries(ACTION_GROUPS).filter(([, group]) => group.patterns.some(pattern => like(pattern, action)));
    assert.equal(groups.length, 1, `${action} is in ${groups.map(([id]) => id).join(", ") || "no group"}`);
  }
});

test("audit sentences never print the raw action code", () => {
  assert.equal(auditSentence({ actor_type: "admin_user", action: "admin_console.withdrawals.create" }), "An operator requested a payout.");
  assert.equal(auditSentence({ actor_type: "worker", action: "chain_sync_checkpoint.clear_halt" }), "A worker cleared a scanner halt.");
  assert.equal(auditSentence({ actor_type: "admin_user", action: "outbound_reconciliation_case.confirmed" }), "An operator resolved a reconciliation case.");
  assert.equal(auditSentence({ actor_type: "admin_user", action: "admin_console.treasury_incidents.acknowledge" }), "An operator acknowledged a treasury incident.");
  assert.equal(auditSentence({ actor_type: "admin_user", action: "admin_console.treasury.count" }), "An operator requested a treasury count.");
  assert.equal(auditSentence({ actor_type: "admin_user", action: "treasury.count" }), "An operator counted treasury money.");
  assert.equal(auditSentence({ actor_type: "admin_user", action: "admin_console.treasury.receive" }), "An operator viewed a treasury's address to top it up.");
  assert.equal(auditSentence({ actor_type: "admin_user", action: "admin_console.withdrawals.fail_consumed_nonce" }), "An operator asked to fail a payout whose nonce was taken.");
  assert.equal(auditSentence({ actor_type: "admin_user", action: "withdrawal.failed_on_consumed_nonce" }), "An operator failed a payout whose nonce was taken.");
  assert.equal(auditSentence({ actor_type: "admin_user", action: "admin_console.withdrawals.fail" }), "An operator asked to fail a payout that could never be paid.");
  assert.equal(auditSentence({ actor_type: "admin_user", action: "withdrawal.failed_by_operator" }), "An operator failed a payout that could never be paid.");
  assert.equal(auditSentence({ actor_type: "admin_user", action: "admin_console.admin_roles.seed" }), "The console seeded a role’s starting permissions.");
  assert.equal(auditSentence({ actor_type: "admin_user", action: "admin_console.admin_users.twofa_locked" }), "The console locked an account’s sign-in after too many refused codes.");
  assert.equal(auditSentence({ actor_type: "worker", action: "future.action" }), "A worker recorded an event.");
  assert.equal(auditSentence({ actor_type: "system" }), "Automation recorded an event.");
});

test("audit days name today and yesterday", () => {
  assert.equal(auditDay("2026-09-16T12:00:00", new Date("2026-09-17T12:00:00")), "Yesterday — 16 Sept 2026");
  assert.equal(auditDay(null), "Date unavailable");
});
