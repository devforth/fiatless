import test from "node:test";
import assert from "node:assert/strict";

import { WILDCARD, grantsOf } from "./permissions.js";
import { SEED_PLACEHOLDER_LABEL } from "./resources/admin_roles.js";
import {
  CONSOLE_STARTUP_ACTOR,
  PLANTED_PLACEHOLDER,
  consoleRoleStore,
  seedConsoleRoles,
  seedRoleGrants,
  type SeedRole,
} from "./seedRoles.js";

type Row = { name: string; label: string; permissions: unknown };

async function live() {
  const { admin, CONSOLE_CATALOG_INPUT } = await import("./index.js");
  return { config: admin.config, seeds: seedRoleGrants(CONSOLE_CATALOG_INPUT) };
}

// admin_roles, admin_users and audit_events in memory, behind the calls the console makes.
function fakeConsole(
  config: unknown,
  rows: Row[],
  options: { auditFails?: boolean; audits?: Record<string, unknown>[] } = {},
) {
  const roles = new Map(rows.map((row) => [row.name, { ...row }]));
  const users = [
    { id: "owner", email: "owner@example.com", role: "security_admin" },
    { id: "ops", email: "ops@example.com", role: "operator" },
    { id: "shop", email: "shop@example.com", role: "merchant" },
  ];
  const audits: Record<string, unknown>[] = [...(options.audits ?? [])];
  const calls: string[] = [];
  const tables: Record<string, unknown> = {
    admin_users: { list: async () => users },
    admin_roles: {
      list: async () => [...roles.values()],
      get: async (filter: { value?: unknown }[]) => roles.get(String(filter?.[0]?.value)) ?? null,
      create: async (row: Row) => {
        calls.push(`create ${row.name}`);
        roles.set(row.name, { ...row });
        return { ok: true };
      },
      update: async (name: string, values: Partial<Row>) => {
        calls.push(`update ${name}`);
        roles.set(name, { ...roles.get(name)!, ...values });
        return { ok: true };
      },
    },
    audit_events: {
      create: async (row: Record<string, unknown>) => {
        calls.push(`audit ${String(row.target_id)}`);
        if (options.auditFails) return { ok: false, error: "audit store down" };
        audits.push(row);
        return { ok: true };
      },
      count: async (filters: { field: string; value: unknown }[]) =>
        audits.filter((row) => filters.every((filter) => row[filter.field] === filter.value)).length,
    },
  };
  const adminforth = {
    config,
    resource: (id: string) => {
      assert.ok(id in tables, `the fake models no resource ${id}`);
      return tables[id];
    },
  };
  return { adminforth, roles, audits, calls, store: consoleRoleStore(adminforth as never) };
}

// The roles edit hooks as the live config registers them, run the way AdminForth does, then the write.
async function saveThroughTheEditHook(fake: ReturnType<typeof fakeConsole>, config: unknown, name: string, permissions: string[]) {
  const resource = (config as { resources: { resourceId?: string; hooks?: Record<string, Record<string, unknown>> }[] })
    .resources.find((candidate) => candidate.resourceId === "admin_roles");
  const hook = resource?.hooks?.edit?.beforeSave;
  const hooks = (Array.isArray(hook) ? hook : [hook]).filter((entry) => typeof entry === "function") as
    ((ctx: unknown) => Promise<{ ok: boolean; error?: string }>)[];
  assert.ok(hooks.length > 0, "admin_roles has no edit hook");
  const updates = { permissions };
  for (const run of hooks) {
    const outcome = await run({
      oldRecord: { ...fake.roles.get(name)! },
      updates,
      adminUser: { pk: "owner", dbUser: { id: "owner", email: "owner@example.com", role: "security_admin" }, permissions: [WILDCARD] },
      adminforth: fake.adminforth,
    });
    assert.equal(outcome?.ok, true, outcome?.error);
  }
  fake.roles.set(name, { ...fake.roles.get(name)!, ...updates });
}

test("a seeded role saved empty through the roles edit hook stays empty after seedConsoleRoles", async () => {
  const { config, seeds } = await live();
  const fake = fakeConsole(config, [{ name: "security_admin", label: "Security Admin", permissions: [WILDCARD] }]);

  const firstBoot = await seedConsoleRoles(fake.store, seeds);
  assert.deepEqual(firstBoot, { created: ["merchant", "observer", "operator"], filled: [], failed: [] });
  assert.ok(grantsOf(fake.roles.get("operator")).includes("custom:withdrawals.create"));

  for (const role of ["operator", "merchant"]) await saveThroughTheEditHook(fake, config, role, []);
  assert.equal(fake.audits.filter((row) => row.action === "admin_console.admin_roles.edit").length, 2, "the edit hook did not run");
  const auditsBefore = fake.audits.length;
  const callsBefore = fake.calls.length;

  const restart = await seedConsoleRoles(fake.store, seeds);
  assert.deepEqual(restart, { created: [], filled: [], failed: [] });
  for (const role of ["operator", "merchant"]) {
    assert.deepEqual(grantsOf(fake.roles.get(role)), [], `the emptied ${role} role was refilled on restart`);
  }
  assert.deepEqual(fake.calls.slice(callsBefore), [], "the restart wrote something");
  assert.equal(fake.audits.length, auditsBefore);
});

test("only the roles migration's untouched placeholder is filled: validated, audited first, label replaced", async () => {
  const { config, seeds } = await live();
  const operator = seeds.find((seed) => seed.name === "operator")!;
  const fake = fakeConsole(config, [
    { name: "security_admin", label: "Security Admin", permissions: [WILDCARD] },
    { name: "operator", label: SEED_PLACEHOLDER_LABEL, permissions: [] },
    // Filled before the label was replaced: an administrator owns it now.
    { name: "observer", label: SEED_PLACEHOLDER_LABEL, permissions: ["wallets:list"] },
    { name: "merchant", label: "Merchant, renamed", permissions: [] },
  ]);

  const boot = await seedConsoleRoles(fake.store, seeds);
  assert.deepEqual(boot, { created: [], filled: ["operator"], failed: [] });
  assert.deepEqual(fake.calls, ["audit operator", "update operator"]);
  assert.deepEqual(fake.roles.get("operator"), { name: "operator", label: operator.label, permissions: operator.permissions });
  assert.deepEqual(fake.roles.get("observer"), { name: "observer", label: SEED_PLACEHOLDER_LABEL, permissions: ["wallets:list"] });
  assert.deepEqual(fake.roles.get("merchant")?.permissions, []);

  assert.equal(fake.audits.length, 1);
  const audit = fake.audits[0];
  assert.equal(audit.action, "admin_console.admin_roles.seed");
  assert.equal(audit.actor_type, "admin_user");
  assert.equal(audit.actor_id, CONSOLE_STARTUP_ACTOR);
  assert.equal(audit.target_type, "admin_role");
  assert.deepEqual(audit.before_state, { label: SEED_PLACEHOLDER_LABEL, permissions: [] });
  assert.deepEqual(audit.after_state, { label: operator.label, permissions: operator.permissions });

  assert.deepEqual(await seedConsoleRoles(fake.store, seeds), { created: [], filled: [], failed: [] });
  assert.equal(fake.calls.length, 2, "a filled placeholder was filled again");
});

test("a placeholder an administrator saves is theirs: the next boot leaves it as saved", async () => {
  const { config, seeds } = await live();
  const fake = fakeConsole(config, [
    { name: "security_admin", label: "Security Admin", permissions: [WILDCARD] },
    { name: "merchant", label: "Merchant", permissions: ["payments:list"] },
    // Filled by a console that kept the label, then emptied; and one saved while still empty.
    { name: "operator", label: SEED_PLACEHOLDER_LABEL, permissions: ["wallets:list"] },
    { name: "observer", label: SEED_PLACEHOLDER_LABEL, permissions: [] },
  ]);

  for (const role of ["operator", "observer"]) await saveThroughTheEditHook(fake, config, role, []);

  assert.deepEqual(await seedConsoleRoles(fake.store, seeds), { created: [], filled: [], failed: [] });
  for (const role of ["operator", "observer"]) assert.deepEqual(grantsOf(fake.roles.get(role)), [], `${role} was refilled`);
});

test("a missing seeded role is created through the same validation and audit", async () => {
  const { config, seeds } = await live();
  const fake = fakeConsole(config, [{ name: "security_admin", label: "Security Admin", permissions: [WILDCARD] }]);

  await seedConsoleRoles(fake.store, seeds.filter((seed) => seed.name === "merchant"));
  assert.deepEqual(fake.calls, ["audit merchant", "create merchant"]);
  assert.equal(fake.audits[0].action, "admin_console.admin_roles.seed");
  assert.equal(fake.audits[0].before_state, null);
});

test("a seed the roles editor would refuse, or one whose audit fails, is not written", async () => {
  const { config } = await live();
  const placeholder = () => [
    { name: "security_admin", label: "Security Admin", permissions: [WILDCARD] },
    { name: "operator", label: SEED_PLACEHOLDER_LABEL, permissions: [] },
  ];
  const refused: [SeedRole, RegExp][] = [
    [{ name: "operator", label: "Operator", permissions: ["no_such:list"] }, /No such permission: no_such:list/],
    [{ name: "operator", label: "Operator", permissions: [WILDCARD] }, /Full access cannot be saved/],
  ];
  for (const [seed, reason] of refused) {
    const fake = fakeConsole(config, placeholder());
    const boot = await seedConsoleRoles(fake.store, [seed]);
    assert.equal(boot.failed.length, 1);
    assert.match(boot.failed[0].error, reason);
    assert.deepEqual(fake.calls, [], `${seed.permissions} reached the store`);
  }

  const { seeds } = await live();
  const fake = fakeConsole(config, placeholder(), { auditFails: true });
  const boot = await seedConsoleRoles(fake.store, seeds.filter((seed) => seed.name === "operator"));
  assert.equal(boot.failed.length, 1);
  assert.match(boot.failed[0].error, /^This change could not be recorded/);
  assert.deepEqual(fake.calls, ["audit operator"]);
  assert.deepEqual(fake.roles.get("operator")?.permissions, []);
});

test("a placeholder the Roles editor created is never filled: its holders were let in against an empty ceiling", async () => {
  const { config, seeds } = await live();
  const created = (target_id: string) =>
    ({ action: "admin_console.admin_roles.create", target_type: "admin_role", target_id, actor_id: "access@example.com" });
  const fake = fakeConsole(config, [
    { name: "security_admin", label: "Security Admin", permissions: [WILDCARD] },
    { name: "merchant", label: SEED_PLACEHOLDER_LABEL, permissions: [] },
    // Migration 19's own: only a create row naming the role itself marks it planted.
    { name: "operator", label: SEED_PLACEHOLDER_LABEL, permissions: [] },
  ], { audits: [created("merchant"), created("observer"), { ...created("operator"), action: "admin_console.admin_roles.edit" }] });

  const boot = await seedConsoleRoles(fake.store, seeds);
  assert.deepEqual(boot, {
    created: ["observer"],
    filled: ["operator"],
    failed: [{ name: "merchant", error: PLANTED_PLACEHOLDER }],
  });
  assert.deepEqual(fake.roles.get("merchant"), { name: "merchant", label: SEED_PLACEHOLDER_LABEL, permissions: [] });
  assert.ok(!fake.calls.some((call) => call.endsWith(" merchant")), `the planted role was written: ${fake.calls}`);
  assert.ok(grantsOf(fake.roles.get("operator")).includes("custom:withdrawals.create"));
});
