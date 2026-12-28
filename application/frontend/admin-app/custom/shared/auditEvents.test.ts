import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import test from "node:test";
import {
  ACTION_GROUPS,
  EXPORT_LIMIT,
  actionLabel,
  actionTone,
  auditCsv,
  auditFilters,
  auditSentence,
  changeRows,
  payloadAccess,
  subjectOf,
  whoOf,
  type AuditFilters,
} from "./auditEvents.js";

const blank: AuditFilters = { find: "", who: "", what: "", when: "any", from: "", to: "" };
const at = (filters: Partial<AuditFilters>, now = new Date("2026-11-21T12:04:00")) =>
  auditFilters({ ...blank, ...filters }, now);

test("audit filters search the full log, escape literal search and include the full final day", () => {
  const filters = at({
    find: "50%_",
    who: "automation",
    what: "payouts",
    when: "custom",
    from: "2026-09-14",
    to: "2026-09-16",
  });
  assert.equal(filters[0].subFilters?.[0].value, "%50\\%\\_%");
  assert.equal(filters[1].operator, "or");
  assert.ok(filters[2].subFilters?.some((filter) => filter.value === "admin_console.withdrawals.%"));
  assert.equal(filters[3].value, new Date("2026-09-14T00:00:00").toISOString());
  assert.equal(filters[4].value, new Date("2026-09-17T00:00:00").toISOString());
  assert.equal(filters[4].operator, "lt");
  assert.deepEqual(at({}), []);
});

test("the time presets start at today's midnight, or 7 and 30 days back, and only Custom reads the days", () => {
  const now = new Date("2026-11-21T12:04:00");
  assert.deepEqual(at({ when: "today" }, now), [
    { field: "occurred_at", operator: "gte", value: new Date("2026-11-21T00:00:00").toISOString() },
  ]);
  assert.deepEqual(at({ when: "7" }, now), [
    { field: "occurred_at", operator: "gte", value: new Date(now.getTime() - 7 * 864e5).toISOString() },
  ]);
  assert.deepEqual(at({ when: "30" }, now), [
    { field: "occurred_at", operator: "gte", value: new Date(now.getTime() - 30 * 864e5).toISOString() },
  ]);
  // Days left behind by Custom do not filter another preset.
  assert.deepEqual(at({ when: "any", from: "2026-09-14", to: "2026-09-16" }), []);
  assert.deepEqual(at({ when: "custom", from: "nonsense" }), []);
});

// The connector's semantics for the filters auditFilters builds, over one row.
function matches(
  filter: { field?: string; operator: string; value?: unknown; subFilters?: unknown[] },
  row: Record<string, string>,
): boolean {
  const children = (filter.subFilters ?? []) as Parameters<typeof matches>[0][];
  if (filter.operator === "and") return children.every((child) => matches(child, row));
  if (filter.operator === "or") return children.some((child) => matches(child, row));
  const values = filter.value as string[];
  if (filter.operator === "in") return values.includes(row[filter.field!]);
  if (filter.operator === "nin") return !values.includes(row[filter.field!]);
  throw new Error(`unmodelled operator ${filter.operator}`);
}

test("the console's own automatic rows are filed under Automation, and one row from every writer lands in exactly one group", async () => {
  const { CODE_LIMIT_ACTOR } = await import("../../src/twoFactor.js");
  const { CONSOLE_STARTUP_ACTOR } = await import("../../src/seedRoles.js");
  const { LOGIN_LIMIT_ACTOR } = await import("../../src/loginLimit.js");
  const { MCP_EXPIRY_ACTOR } = await import("../../src/mcp.js");
  const rows = [
    { actor_type: "admin_user", actor_id: "owner@example.com", person: true },
    { actor_type: "admin_user", actor_id: CODE_LIMIT_ACTOR, person: false },
    { actor_type: "admin_user", actor_id: LOGIN_LIMIT_ACTOR, person: false },
    { actor_type: "admin_user", actor_id: CONSOLE_STARTUP_ACTOR, person: false },
    { actor_type: "admin_user", actor_id: MCP_EXPIRY_ACTOR, person: false },
    { actor_type: "operator", actor_id: "cli-operator", person: true },
    { actor_type: "worker", actor_id: "confirmation-worker", person: false },
    { actor_type: "system", actor_id: "fiatless", person: false },
  ];
  const [people] = at({ who: "people" });
  const [automation] = at({ who: "automation" });
  for (const { person, ...row } of rows) {
    assert.equal(matches(people, row), person, `People and ${row.actor_id}`);
    assert.equal(matches(automation, row), !person, `Automation and ${row.actor_id}`);
  }
  assert.equal(
    auditSentence({ actor_type: "admin_user", actor_id: CODE_LIMIT_ACTOR, action: "admin_console.admin_users.edit" }),
    "Automation changed a user.",
  );
});

// SQL ILIKE: % is any run, _ any one character.
const like = (pattern: string, value: string) =>
  new RegExp(`^${pattern.replace(/\./g, "\\.").replace(/%/g, ".*").replace(/_/g, ".")}$`).test(value);

// Every action the console's own writers record, read from their source rather than listed: a door, a hook or a job
// added without a label or a filter group fails below. The key registries and door keys name permissions, not actions.
function consoleActions(): string[] {
  const src = new URL("../../src/", import.meta.url);
  const notActions = ["endpoint.test", "entity.parse.failed", "entity.too.large", "index.html"];
  const actions = new Set<string>();
  for (const name of readdirSync(src, { recursive: true, encoding: "utf8" })) {
    if (!name.endsWith(".ts") || /\.(test|e2e)\.ts$/.test(name) || /^(permissions|seedRoles)\.ts$/.test(name)) continue;
    const text = readFileSync(new URL(name, src), "utf8").replace(/doorKey\("[^"]*"\)/g, "");
    for (const [, quote, action] of text.matchAll(
      /(["'])((?:admin_console\.)?[a-z][a-z0-9_]*(?:\.[a-z][a-z0-9_]*)+)\1/g,
    )) {
      if (notActions.includes(action)) continue;
      // SQL names a whole action; a TypeScript string is the suffix consoleAudit.ts prefixes.
      actions.add(quote === "'" || action.startsWith("admin_console.") ? action : `admin_console.${action}`);
    }
  }
  return [...actions];
}

// The backend's writers, by hand.
const BACKEND_ACTIONS = [
  "withdrawal.canonical_reorg_detected",
  "withdrawal.canonical_reorg_resolved",
  "withdrawal.canonical_reorg_superseded",
  "withdrawal.canonical_reorg_settlement_restored",
  "withdrawal.failed_by_operator",
  "withdrawal.failed_on_consumed_nonce",
  "withdrawal.failed_on_coins_spent_elsewhere",
  "withdrawal.failed_after_reorg",
  "withdrawal.confirmed_on_the_transaction_that_paid_it",
  "withdrawal.nonce_gap_fill_requested",
  "withdrawal.recovery_matched",
  "withdrawal.sent_to_approval",
  "withdrawal.repeated_payout_released",
  "withdrawal.settlement_ruled",
  "withdrawal.attempts_exhausted",
  "withdrawal.approved",
  "withdrawal.rejected",
  "payout_approval.configured",
  "outbound_reconciliation_case.confirmed",
  "outbound_reconciliation_case.adopted_landed_transaction",
  "payout_sends.held",
  "payout_sends.released",
  "chain_asset.admit",
  "chain_asset.enable",
  "chain_asset.capability",
  "chain_asset.sweep_policy",
  "chain_asset.sweep_policy_removed",
  "chain_asset.enable_withdraw",
  "blockchain.stage",
  "blockchain.sweep_switch",
  "blockchain.sweep_interval",
  "sweep.canonical_reorg_timed_out",
  "coin.create",
  "coin.rate_sources",
  "chain_sync_checkpoint.clear_halt",
  "chain_sync_checkpoint.reanchor",
  "chain_sync_checkpoint.skip_unreadable",
  "chain_sync_checkpoint.pass_untraceable",
  "chain_signer_binding.bind",
  "chain_signer_binding.start_over",
  "deposit_index.recovery_floor",
  "deposit_index.raise",
  "ledger.chain_effects.reversed",
  "ledger.chain_effects.reapplied",
  "ledger.adjustment",
  "history.resume",
  "confirmation_policy.configure",
  "rate_source.configure",
  "rate_source.recover",
  "treasury.count",
  "treasury.recovery_outflow_recorded",
  "recovery.opened",
  "recovery.accepted",
  "recovery.superseded",
  "deposit_gap.credit",
  "deposit_gap.credit_reversed",
  "deposit_gap.superseded",
  "held_payment.release",
  "held_payment.send",
  "held_payment.approve",
  "fee_policy.configure",
  "api.recompose_restart",
  "webhook_endpoint.register",
  "webhook_endpoint.update",
  "webhook_endpoint.rotate_secret",
  "webhook_endpoint.disable",
  "webhook_endpoint.test",
  "webhook_delivery.replay",
  "webhook_private_addresses.configure",
];

test("every action a writer records has a label and falls in exactly one filter group", () => {
  const written = consoleActions();
  // One of each way a writer names its action: a door's audit, a hook's helper, a map, a tuple, a constant and SQL.
  for (const shape of [
    "admin_console.withdrawals.create",
    "admin_console.assets.admit",
    "admin_console.admin_users.revoke_session",
    "admin_console.webhook_endpoint.rotate_secret",
    "admin_console.assistant.ask",
    "admin_console.mcp_connections.expired",
  ]) {
    assert.ok(written.includes(shape), `the console's writers were not read: ${shape} is missing`);
  }
  for (const action of [...written, ...BACKEND_ACTIONS]) {
    assert.notEqual(actionLabel(action), "Recorded an event", `${action} has no label`);
    // Every label starts with its verb, so the sentence after its actor reads ("An operator read data ...").
    assert.doesNotMatch(actionLabel(action), /^(The|A|An) /, action);
    // The assistant's questions and reads can touch any record, so no one group holds them.
    if (action.startsWith("admin_console.assistant.")) continue;
    const groups = Object.entries(ACTION_GROUPS).filter(([, group]) =>
      group.patterns.some((pattern) => like(pattern, action)),
    );
    assert.equal(groups.length, 1, `${action} is in ${groups.map(([id]) => id).join(", ") || "no group"}`);
  }
  // C27: a gap credited, reversed by its owner or superseded by the chain is one kind of event.
  for (const action of ["deposit_gap.credit", "deposit_gap.credit_reversed", "deposit_gap.superseded"]) {
    assert.ok(
      ACTION_GROUPS.deposits.patterns.some((pattern) => like(pattern, action)),
      action,
    );
  }
});

test("an event reads as a short past-tense action, never its raw code", () => {
  assert.equal(actionLabel("admin_console.withdrawals.create"), "Requested a payout");
  assert.equal(actionLabel("admin_console.admin_users.edit"), "Changed a user");
  assert.equal(actionLabel("admin_console.admin_users.create"), "Invited a user");
  assert.equal(actionLabel("admin_console.admin_users.revoke_session"), "Ended a session");
  assert.equal(actionLabel("admin_console.admin_users.twofa_locked"), "Locked sign-in");
  assert.equal(actionLabel("admin_console.admin_users.login_throttled"), "Held back sign-ins");
  assert.equal(actionLabel("admin_console.admin_users.twofa_reset"), "Reset 2FA");
  assert.equal(actionLabel("admin_console.admin_users.sign_in"), "Signed in");
  assert.equal(actionLabel("admin_console.admin_users.bootstrap_created"), "Created the first account");
  assert.equal(actionLabel("withdrawal.canonical_reorg_detected"), "Opened a reorg case");
  assert.equal(actionLabel("deposit_gap.superseded"), "Superseded a gap credit");
  assert.equal(actionLabel("outbound_reconciliation_case.confirmed"), "Resolved a payout case");
  assert.equal(actionLabel("admin_console.sweeps.interval"), "Set the auto sweep interval");
  assert.equal(actionLabel("blockchain.sweep_interval"), "Set the auto sweep interval");
  assert.equal(actionLabel("future.action"), "Recorded an event");
  assert.equal(actionTone("admin_console.admin_users.twofa_locked"), "warn");
  assert.equal(actionTone("admin_console.admin_users.login_throttled"), "warn");
  assert.equal(actionTone("withdrawal.canonical_reorg_detected"), "bad");
  assert.equal(actionTone("withdrawal.canonical_reorg_resolved"), "good");
  assert.equal(actionTone("admin_console.withdrawals.create"), "");
});

test("audit sentences follow the labels and never print the raw action code", () => {
  assert.equal(
    auditSentence({ actor_type: "admin_user", action: "admin_console.withdrawals.create" }),
    "An operator requested a payout.",
  );
  assert.equal(
    auditSentence({ actor_type: "worker", action: "chain_sync_checkpoint.clear_halt" }),
    "A worker cleared a scanner halt.",
  );
  assert.equal(
    auditSentence({ actor_type: "admin_user", action: "treasury.count" }),
    "An operator counted treasury money.",
  );
  assert.equal(
    auditSentence({ actor_type: "admin_user", action: "admin_console.admin_roles.seed" }),
    "The console seeded a role’s starting permissions.",
  );
  assert.equal(
    auditSentence({ actor_type: "admin_user", action: "admin_console.admin_users.twofa_locked" }),
    "The console locked an account’s sign-in after too many refused codes.",
  );
  assert.equal(
    auditSentence({ actor_type: "admin_user", action: "admin_console.admin_users.login_throttled" }),
    "The console held back sign-ins after too many wrong passwords.",
  );
  assert.equal(
    auditSentence({
      actor_type: "admin_user",
      actor_id: "olena@example.com",
      action: "admin_console.admin_users.sign_in",
    }),
    "An operator signed in.",
  );
  assert.equal(
    auditSentence({
      actor_type: "admin_user",
      actor_id: "console-startup",
      action: "admin_console.admin_users.bootstrap_created",
    }),
    "Automation created the first account.",
  );
  assert.equal(auditSentence({ actor_type: "worker", action: "future.action" }), "A worker recorded an event.");
  assert.equal(auditSentence({ actor_type: "system" }), "Automation recorded an event.");
});

test("who acted: a person by their email, the console's own writers as Console, the rest as Worker or System", async () => {
  const { CODE_LIMIT_ACTOR } = await import("../../src/twoFactor.js");
  assert.deepEqual(whoOf({ actor_type: "admin_user", actor_id: "olena@example.com" }), {
    name: "olena@example.com",
    person: true,
  });
  assert.deepEqual(whoOf({ actor_type: "admin_user", actor_id: CODE_LIMIT_ACTOR }), { name: "Console", person: false });
  assert.deepEqual(whoOf({ actor_type: "worker", actor_id: "confirmation-worker" }), { name: "Worker", person: false });
  assert.deepEqual(whoOf({ actor_type: "system", actor_id: "fiatless" }), { name: "System", person: false });
});

test("a subject is its kind and the name the viewer may read, else a short id", () => {
  const names = new Map([
    ["withdrawal:p-1", "refund-2291"],
    ["admin_role:operator", "Operator"],
  ]);
  assert.equal(subjectOf({ target_type: "withdrawal", target_id: "p-1" }, names), "Payout refund-2291");
  assert.equal(subjectOf({ target_type: "admin_role", target_id: "operator" }, names), "Role Operator");
  assert.equal(
    subjectOf({ target_type: "admin_user", target_id: "c20999dd-40ce-4142-8d69-671db6152475" }, names),
    "User c20999dd",
  );
  assert.equal(subjectOf({ target_type: "payout_sends", target_id: "every network" }, names), "Payouts every network");
  // The console's own row and the install's name one held payment by one word.
  for (const target_type of ["payment_hold", "held_payment"])
    assert.equal(subjectOf({ target_type, target_id: "h-1" }, names), "Held payment h-1");
  assert.equal(subjectOf({}, names), "—");
});

test("Changes lists each field that differs, before and after, with secrets never shown", () => {
  assert.deepEqual(changeRows({ email: "a@x.io", role: "observer" }, { role: "operator", password: "[redacted]" }), [
    { field: "Password", before: "—", after: "[redacted]" },
    { field: "Role", before: "observer", after: "operator" },
  ]);
  assert.deepEqual(changeRows(null, { sweep_enabled: true, minimum: { amount: "50" } }), [
    { field: "Minimum", before: "—", after: '{"amount":"50"}' },
    { field: "Sweep enabled", before: "—", after: "true" },
  ]);
  // A role's permissions: seeded as a count, then changed key by key.
  assert.deepEqual(changeRows(null, { label: "Operator", permissions: ["a:list", "b:list"] }), [
    { field: "Label", before: "—", after: "Operator" },
    { field: "Permissions", before: "None", after: "2" },
  ]);
  assert.deepEqual(changeRows({ permissions: ["a:list", "b:list"] }, { permissions: ["b:list", "c:list"] }), [
    { field: "a:list", before: "On", after: "Off" },
    { field: "c:list", before: "Off", after: "On" },
  ]);
  // A deletion records only what was there.
  assert.deepEqual(changeRows({ email: "a@x.io" }, null), [{ field: "Email", before: "a@x.io", after: "—" }]);
  assert.deepEqual(changeRows({ a: 1 }, { a: 1 }), []);
  assert.deepEqual(changeRows("not json", 7), []);
});

test("an event's recorded payload shows only with its field keys and the show key; else the dialog says Withheld", () => {
  const keys = (...extra: string[]) => ({ permissions: ["audit_events:list", "audit_events:show", ...extra] });
  assert.deepEqual(payloadAccess({ permissions: ["*"] }), { changes: true, metadata: true });
  assert.deepEqual(payloadAccess(keys()), { changes: false, metadata: false });
  assert.deepEqual(payloadAccess(keys("field:audit_events.before_state")), { changes: false, metadata: false });
  assert.deepEqual(payloadAccess(keys("field:audit_events.before_state", "field:audit_events.after_state")), {
    changes: true,
    metadata: false,
  });
  assert.deepEqual(payloadAccess(keys("field:audit_events.metadata")), { changes: false, metadata: true });
  // Without the show key nothing of the record is read, whatever field keys are held.
  assert.deepEqual(
    payloadAccess({
      permissions: [
        "audit_events:list",
        "field:audit_events.before_state",
        "field:audit_events.after_state",
        "field:audit_events.metadata",
      ],
    }),
    { changes: false, metadata: false },
  );
});

test("the export is CSV a spreadsheet cannot run: formulas are neutralised, quotes and line breaks kept", () => {
  const csv = auditCsv([
    {
      occurred_at: "2026-11-21T12:00:00Z",
      actor_type: "admin_user",
      actor_id: '=HYPERLINK("http://x")',
      action: "+cmd",
      target_type: "-1",
      target_id: "@SUM(A1)",
      id: "e-1",
    },
    {
      occurred_at: "2026-11-21T11:00:00Z",
      actor_type: "worker",
      actor_id: "a,b",
      action: "line\nbreak",
      target_type: "\tTAB",
      target_id: "\rCR",
      id: "e-2",
    },
  ]);
  const lines = csv.split("\r\n");
  assert.equal(lines[0], "occurred_at,actor_type,actor_id,action,target_type,target_id,id");
  assert.equal(lines[1], `2026-11-21T12:00:00Z,admin_user,"'=HYPERLINK(""http://x"")",'+cmd,'-1,'@SUM(A1),e-1`);
  assert.equal(lines[2], `2026-11-21T11:00:00Z,worker,"a,b","line\nbreak",'\tTAB,"'\rCR",e-2`);
  assert.equal(lines.length, 4);
  assert.equal(auditCsv([]), "occurred_at,actor_type,actor_id,action,target_type,target_id,id\r\n");
  assert.equal(EXPORT_LIMIT, 10_000);
});
