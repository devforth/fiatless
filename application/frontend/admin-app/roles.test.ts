import test from "node:test";
import assert from "node:assert/strict";
import { readdir } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { ADMIN_ACTIONS, ADMIN_ROLES, can, isAdminRole, roleOf, allowedFor } from "./roles.js";
import type { AdminAction, AdminRole } from "./roles.js";
import { requireAction } from "./api/fiatless.js";

/**
 * The matrix, written out again by hand.
 *
 * Deliberately not derived from roles.ts — a test that recomputes the table it
 * is checking passes for any table. This is the second, independent statement
 * of the policy; if the two disagree a human decides which one is wrong.
 */
const EXPECTED: Record<AdminRole, Record<AdminAction, boolean>> = {
  observer: {
    "console.read": true,
    "blockchains.configure": false,
    "rate_sources.configure": false,
    "withdrawals.create": false,
    "sweeps.run": false,
    "admin_users.read": false,
    "admin_users.create": false,
    "admin_users.edit": false,
    "admin_users.delete": false,
  },
  operator: {
    "console.read": true,
    "blockchains.configure": true,
    "rate_sources.configure": true,
    "withdrawals.create": true,
    "sweeps.run": true,
    "admin_users.read": false,
    "admin_users.create": false,
    "admin_users.edit": false,
    "admin_users.delete": false,
  },
  security_admin: {
    "console.read": true,
    "blockchains.configure": false,
    "rate_sources.configure": false,
    "withdrawals.create": false,
    "sweeps.run": false,
    "admin_users.read": true,
    "admin_users.create": true,
    "admin_users.edit": true,
    "admin_users.delete": true,
  },
};

test("every role/action cell is exactly what the matrix says", () => {
  let cells = 0;
  for (const role of ADMIN_ROLES) {
    for (const action of ADMIN_ACTIONS) {
      assert.equal(
        can(role, action),
        EXPECTED[role][action],
        `${role} × ${action}`,
      );
      cells += 1;
    }
  }
  assert.equal(cells, ADMIN_ROLES.length * ADMIN_ACTIONS.length);
  assert.equal(cells, 27, "a role or action was added without a matrix decision");
});

test("the expectation table covers every declared role and action and nothing else", () => {
  assert.deepEqual(Object.keys(EXPECTED).sort(), [...ADMIN_ROLES].sort());
  for (const role of ADMIN_ROLES) {
    assert.deepEqual(Object.keys(EXPECTED[role]).sort(), [...ADMIN_ACTIONS].sort());
  }
});

test("no role is redundant and duties stay separated", () => {
  const granted = (role: AdminRole) =>
    new Set(ADMIN_ACTIONS.filter((action) => can(role, action)));
  const observer = granted("observer");
  const operator = granted("operator");
  const security = granted("security_admin");

  const subset = (a: Set<AdminAction>, b: Set<AdminAction>) => [...a].every((x) => b.has(x));

  // Observer is strictly the smallest: read and nothing else.
  assert.ok(subset(observer, operator) && observer.size < operator.size);
  assert.ok(subset(observer, security) && observer.size < security.size);

  // Operator and security_admin are incomparable in BOTH directions. This is
  // the separation of duty: whoever configures a network cannot grant access,
  // and whoever grants access cannot configure a network. A change that makes
  // either a superset of the other collapses three roles into two, and fails
  // here rather than silently.
  assert.ok(!subset(operator, security), "security_admin absorbed operator's duties");
  assert.ok(!subset(security, operator), "operator absorbed security_admin's duties");

  // Every action is reachable by somebody; a permission nobody holds is dead code.
  for (const action of ADMIN_ACTIONS) {
    assert.ok(ADMIN_ROLES.some((role) => can(role, action)), `${action} is granted to nobody`);
  }
});

test("an unrecognised role grants nothing", () => {
  // "superadmin" is the role this console shipped with. A row left behind by an
  // older deployment must be inert, not omnipotent.
  for (const role of ["superadmin", "user", "", "SECURITY_ADMIN", null, undefined, 7, {}]) {
    assert.equal(isAdminRole(role), false, String(role));
    for (const action of ADMIN_ACTIONS) {
      assert.equal(can(role, action), false, `${String(role)} × ${action}`);
    }
  }
  assert.equal(roleOf(undefined), null);
  assert.equal(roleOf({ dbUser: { role: "superadmin" } }), null);
  assert.equal(roleOf({ dbUser: { role: "operator" } }), "operator");
});

test("allowedFor resolves per session role", async () => {
  const gate = allowedFor("blockchains.configure");
  assert.equal(await gate({ adminUser: { dbUser: { role: "operator" } } }), true);
  assert.equal(await gate({ adminUser: { dbUser: { role: "security_admin" } } }), false);
  assert.equal(await gate({ adminUser: { dbUser: { role: "observer" } } }), false);
  assert.equal(await gate({ adminUser: {} }), false);
});

test("requireAction refuses the route before the handler runs", async () => {
  const calls: string[] = [];
  const handler = async () => {
    calls.push("ran");
  };
  const route = requireAction("blockchains.configure", handler);

  const responses: Array<{ status?: number; body?: unknown }> = [];
  const res = () => {
    const captured: { status?: number; body?: unknown } = {};
    responses.push(captured);
    return {
      status(code: number) {
        captured.status = code;
        return this;
      },
      json(body: unknown) {
        captured.body = body;
        return this;
      },
    } as never;
  };

  await route({ adminUser: { dbUser: { role: "observer" } } } as never, res());
  assert.deepEqual(calls, [], "an observer reached a configuration route");
  assert.equal(responses[0].status, 403);

  await route({ adminUser: { dbUser: { role: "security_admin" } } } as never, res());
  assert.deepEqual(calls, [], "a security admin reached a configuration route");
  assert.equal(responses[1].status, 403);

  // A session with no role at all — an unauthenticated or malformed request
  // that got past the outer authorize — is refused too, not defaulted.
  await route({} as never, res());
  assert.deepEqual(calls, []);
  assert.equal(responses[2].status, 403);

  await route({ adminUser: { dbUser: { role: "operator" } } } as never, res());
  assert.deepEqual(calls, ["ran"]);
});

/**
 * The exhaustiveness clause: no console mutation may exist outside the matrix.
 *
 * Every resource file is loaded from disk rather than from a list, so a
 * resource added later is checked the day it lands. Every mutation is either
 * flatly off or bound to a matrix cell declared below and resolved through
 * it for all three roles: the identity table's six actions, and the coin
 * create page, whose hook hands the write to the backend.
 */
test("no resource offers a mutation the matrix has not decided", async () => {
  // The registered configuration, not the files: this is what the running
  // console actually enforces, and it includes any resource added later.
  const { admin } = await import("./index.js");
  const resources = (admin as unknown as { config: { resources: any[] } }).config.resources;

  const here = path.dirname(fileURLToPath(import.meta.url));
  const files = (await readdir(path.join(here, "resources")))
    .filter((name) => name.endsWith(".ts") && !name.endsWith(".test.ts"))
    .sort();
  assert.equal(
    resources.length,
    files.length,
    "a resource file exists that index.ts does not register, or the other way round",
  );

  const identityActions: Record<string, AdminAction> = {
    list: "admin_users.read",
    show: "admin_users.read",
    filter: "admin_users.read",
    create: "admin_users.create",
    edit: "admin_users.edit",
    delete: "admin_users.delete",
  };

  // The only mutation a read-model resource offers: the console's database
  // role cannot write coins, so the page's hook creates through the backend,
  // and the button follows the configuration duty.
  const gatedActions: Record<string, Record<string, AdminAction>> = {
    admin_users: identityActions,
    coins: { create: "blockchains.configure" },
  };

  for (const resource of resources) {
    const allowed = resource?.options?.allowedActions ?? {};
    const gated = gatedActions[resource.resourceId] ?? {};

    for (const [action, matrixAction] of Object.entries(gated)) {
      const gate = allowed[action];
      assert.equal(typeof gate, "function", `${resource.resourceId}.${action} is not role-gated`);
      for (const role of ADMIN_ROLES) {
        assert.equal(
          await gate({ adminUser: { dbUser: { role } } }),
          can(role, matrixAction),
          `${resource.resourceId}.${action} for ${role}`,
        );
      }
    }

    for (const action of ["create", "edit", "delete"]) {
      if (action in gated) continue;
      assert.equal(
        allowed[action],
        false,
        `${resource.resourceId}.${action} is not disabled — add it to roles.ts or turn it off`,
      );
    }
  }
});
