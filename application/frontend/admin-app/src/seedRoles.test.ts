import test from "node:test";
import assert from "node:assert/strict";

import { WILDCARD, grantsOf } from "./permissions.js";
import {
  CONSOLE_STARTUP_ACTOR,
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
function fakeConsole(config: unknown, rows: Row[], options: { auditFails?: boolean } = {}) {
  const roles = new Map(rows.map((row) => [row.name, { ...row }]));
  const users = [
    { id: "owner", email: "owner@example.com", role: "security_admin" },
    { id: "ops", email: "ops@example.com", role: "operator" },
    { id: "shop", email: "shop@example.com", role: "merchant" },
  ];
  const audits: Record<string, unknown>[] = [];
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
    },
    audit_events: {
      create: async (row: Record<string, unknown>) => {
        calls.push(`audit ${String(row.target_id)}`);
        if (options.auditFails) return { ok: false, error: "audit store down" };
        audits.push(row);
        return { ok: true };
      },
    },
  };
  const adminforth = {
    config,
    resource: (id: string) => {
      assert.ok(id in tables, `the fake models no resource ${id}`);
      return tables[id];
    },
    // The person confirms each write's fresh code (twoFactor.test.ts asks for it).
    getPluginByClassName: () => ({ verify: async () => ({ ok: true }) }),
  };
  return { adminforth, roles, audits, calls, store: consoleRoleStore(adminforth as never) };
}

// The roles edit hooks as the live config registers them, run the way AdminForth does, then the write.
async function saveThroughTheEditHook(
  fake: ReturnType<typeof fakeConsole>,
  config: unknown,
  name: string,
  permissions: string[],
) {
  const resource = (
    config as { resources: { resourceId?: string; hooks?: Record<string, Record<string, unknown>> }[] }
  ).resources.find((candidate) => candidate.resourceId === "admin_roles");
  const hook = resource?.hooks?.edit?.beforeSave;
  const hooks = (Array.isArray(hook) ? hook : [hook]).filter((entry) => typeof entry === "function") as ((
    ctx: unknown,
  ) => Promise<{ ok: boolean; error?: string }>)[];
  assert.ok(hooks.length > 0, "admin_roles has no edit hook");
  const updates = { permissions };
  for (const run of hooks) {
    const outcome = await run({
      oldRecord: { ...fake.roles.get(name)! },
      updates,
      adminUser: {
        pk: "owner",
        dbUser: { id: "owner", email: "owner@example.com", role: "security_admin" },
        permissions: [WILDCARD],
      },
      adminforth: fake.adminforth,
    });
    assert.equal(outcome?.ok, true, outcome?.error ?? "no error text");
  }
  fake.roles.set(name, { ...fake.roles.get(name)!, ...updates });
}

test("a seeded role saved empty through the roles edit hook stays empty after seedConsoleRoles", async () => {
  const { config, seeds } = await live();
  const fake = fakeConsole(config, [{ name: "security_admin", label: "Security Admin", permissions: [WILDCARD] }]);

  const firstBoot = await seedConsoleRoles(fake.store, seeds);
  assert.deepEqual(firstBoot, { created: ["merchant", "observer", "operator", "approver"], failed: [] });
  assert.ok(grantsOf(fake.roles.get("operator")).includes("custom:withdrawals.create"));

  for (const role of ["operator", "merchant"]) await saveThroughTheEditHook(fake, config, role, []);
  assert.equal(
    fake.audits.filter((row) => row.action === "admin_console.admin_roles.edit").length,
    2,
    "the edit hook did not run",
  );
  const auditsBefore = fake.audits.length;
  const callsBefore = fake.calls.length;

  const restart = await seedConsoleRoles(fake.store, seeds);
  assert.deepEqual(restart, { created: [], failed: [] });
  for (const role of ["operator", "merchant"]) {
    assert.deepEqual(grantsOf(fake.roles.get(role)), [], `the emptied ${role} role was refilled on restart`);
  }
  assert.deepEqual(fake.calls.slice(callsBefore), [], "the restart wrote something");
  assert.equal(fake.audits.length, auditsBefore);
});

test("a start never writes a seeded role that exists, whatever its label and grants", async () => {
  const { config, seeds } = await live();
  const fake = fakeConsole(config, [
    { name: "security_admin", label: "Security Admin", permissions: [WILDCARD] },
    // As version 19 left an upgraded database's roles: empty, under the label the console once filled.
    {
      name: "operator",
      label: "Seeded at version 19 from an existing account; the console fills the permissions on boot",
      permissions: [],
    },
    { name: "observer", label: "Observer", permissions: ["wallets:list"] },
  ]);

  const boot = await seedConsoleRoles(fake.store, seeds);
  assert.deepEqual(boot, { created: ["merchant", "approver"], failed: [] });
  assert.deepEqual(fake.calls, ["audit merchant", "create merchant", "audit approver", "create approver"]);
  assert.deepEqual(grantsOf(fake.roles.get("operator")), []);
  assert.deepEqual(grantsOf(fake.roles.get("observer")), ["wallets:list"]);
  assert.equal(fake.audits.length, 2);
  for (const audit of fake.audits) {
    assert.equal(audit.action, "admin_console.admin_roles.seed");
    assert.equal(audit.actor_id, CONSOLE_STARTUP_ACTOR);
    assert.equal(audit.before_state, null);
  }
});

test("a missing seeded role is created through the same validation and audit", async () => {
  const { config, seeds } = await live();
  const fake = fakeConsole(config, [{ name: "security_admin", label: "Security Admin", permissions: [WILDCARD] }]);

  await seedConsoleRoles(
    fake.store,
    seeds.filter((seed) => seed.name === "merchant"),
  );
  assert.deepEqual(fake.calls, ["audit merchant", "create merchant"]);
  assert.equal(fake.audits[0].action, "admin_console.admin_roles.seed");
  assert.equal(fake.audits[0].before_state, null);
});

test("a seed the roles editor would refuse, or one whose audit fails, is not written", async () => {
  const { config } = await live();
  const only = () => [{ name: "security_admin", label: "Security Admin", permissions: [WILDCARD] }];
  const refused: [SeedRole, RegExp][] = [
    [{ name: "operator", label: "Operator", permissions: ["no_such:list"] }, /No such permission: no_such:list/],
    [{ name: "operator", label: "Operator", permissions: [WILDCARD] }, /Full access cannot be saved/],
  ];
  for (const [seed, reason] of refused) {
    const fake = fakeConsole(config, only());
    const boot = await seedConsoleRoles(fake.store, [seed]);
    assert.equal(boot.failed.length, 1);
    assert.match(boot.failed[0].error, reason);
    assert.deepEqual(fake.calls, [], `${seed.permissions} reached the store`);
  }

  const { seeds } = await live();
  const fake = fakeConsole(config, only(), { auditFails: true });
  const boot = await seedConsoleRoles(
    fake.store,
    seeds.filter((seed) => seed.name === "operator"),
  );
  assert.equal(boot.failed.length, 1);
  assert.match(boot.failed[0].error, /^This change could not be recorded/);
  assert.deepEqual(fake.calls, ["audit operator"]);
  assert.equal(fake.roles.get("operator"), undefined);
});
