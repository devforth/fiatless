import test from "node:test";
import assert from "node:assert/strict";
import { readFile, readdir } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";

import {
  DOORS,
  DOOR_GATED_PAGES,
  RESOURCE_ACTIONS,
  SENSITIVE_FIELDS,
  SERVER_ONLY_FIELDS,
  WILDCARD,
  can,
  catalogInputFromConfig,
  catalogKeys,
  catalogOf,
  doorKey,
  fieldKey,
  gateableActions,
  grantsOf,
  pageKey,
  permissionsForRole,
  permissionsOf,
  READ_BOUNDS,
  readBoundsGuard,
  resourceKey,
  sensitiveColumn,
  sessionCan,
  type ResourceShape,
  withMenuVisibility,
  withPermissionGates,
} from "./permissions.js";
import { seedRoleGrants, unknownDoorsIn } from "./seedRoles.js";
import {
  ROLE_ADMINISTRATION_KEY,
  ROLE_ADMINISTRATION_KEYS,
  accountsViewOf,
  amplification,
  refuseIfLastAdministrator,
  roleAdministratorsAfter,
} from "./lockout.js";
import { validateGrants } from "./resources/admin_roles.js";
import * as frontend from "../custom/shared/can.js";

const here = path.dirname(fileURLToPath(import.meta.url));

async function liveConfig() {
  const { admin } = await import("./index.js");
  return (admin as unknown as { config: never }).config;
}

const session = (permissions: string[]) => ({
  dbUser: { id: "u1", email: "ops@example.com", role: "operator" },
  permissions,
});

test("a session resolves to exactly the keys it carries, and nothing else", () => {
  assert.equal(sessionCan(session(["wallets:list"]), "wallets:list"), true);
  assert.equal(sessionCan(session(["wallets:list"]), "wallets:show"), false);
  assert.equal(sessionCan({ dbUser: { role: "security_admin" } }, "wallets:list"), false);
});

test("the wildcard is every key, including keys that do not exist yet", () => {
  const everything = session([WILDCARD]);
  assert.equal(sessionCan(everything, "wallets:list"), true);
  assert.equal(sessionCan(everything, "custom:withdrawals.create"), true);
  assert.equal(sessionCan(everything, "a_resource_invented_in_2027:delete"), true);
});

test("every malformed session holds nothing, rather than defaulting", () => {
  for (const broken of [
    undefined,
    null,
    {},
    { permissions: null },
    { permissions: "wallets:list" },
    { permissions: {} },
    { permissions: 7 },
    { dbUser: { role: "security_admin" }, permissions: undefined },
  ]) {
    assert.equal(permissionsOf(broken).size, 0, JSON.stringify(broken));
    assert.equal(sessionCan(broken, "wallets:list"), false, JSON.stringify(broken));
  }
  assert.deepEqual([...permissionsOf({ permissions: ["a", 1, "", null, "b"] })], ["a", "b"]);
});

test("a stored grant is read defensively, in either spelling the connector uses", () => {
  assert.deepEqual(grantsOf({ permissions: ["a", "b"] }), ["a", "b"]);
  assert.deepEqual(grantsOf({ permissions: '["a","b"]' }), ["a", "b"]);
  assert.deepEqual(grantsOf({ permissions: "not json" }), []);
  assert.deepEqual(grantsOf({ permissions: { a: true } }), []);
  assert.deepEqual(grantsOf(null), []);
  assert.deepEqual(grantsOf(undefined), []);
  assert.deepEqual(grantsOf({}), []);
});

test("a role name with no row resolves to no permissions", async () => {
  const store = {
    get: async (name: string) => (name === "operator" ? { permissions: ["wallets:list"] } : null),
  };
  assert.deepEqual(await permissionsForRole(store, "operator"), ["wallets:list"]);
  assert.deepEqual(await permissionsForRole(store, "deleted_role"), []);
  assert.deepEqual(await permissionsForRole(store, ""), []);
  assert.deepEqual(await permissionsForRole(store, undefined), []);
  assert.deepEqual(await permissionsForRole(store, 7), []);
});

test("the frontend copy of the check agrees with the server's on every arm", () => {
  const cases: { session: unknown; key: string }[] = [
    { session: session(["wallets:list"]), key: "wallets:list" },
    { session: session(["wallets:list"]), key: "wallets:show" },
    { session: session([WILDCARD]), key: "anything:at:all" },
    { session: session([]), key: "wallets:list" },
    { session: { permissions: ["a", 1, ""] }, key: "a" },
    { session: { permissions: "wallets:list" }, key: "wallets:list" },
    { session: { dbUser: { role: "security_admin" } }, key: "wallets:list" },
    { session: undefined, key: "wallets:list" },
    { session: null, key: "wallets:list" },
  ];
  for (const { session: subject, key } of cases) {
    assert.equal(
      frontend.can(subject, key),
      sessionCan(subject, key),
      `custom/shared/can.ts disagrees on ${key} for ${JSON.stringify(subject)}`,
    );
  }
  assert.equal(frontend.WILDCARD, WILDCARD);
  assert.equal(frontend.canAny(session(["b"]), ["a", "b"]), true);
  assert.equal(frontend.canAny(session(["c"]), ["a", "b"]), false);
  assert.equal(frontend.canAny(session([]), []), false);
});

// Hand-written on purpose: a list derived from seedRoles.ts would pass for any rules.
const SEEDED_OBSERVER = [
  "audit_events:filter",
  "audit_events:list",
  "audit_events:show",
  "blockchains:filter",
  "blockchains:list",
  "blockchains:show",
  "chain_sync_checkpoints:filter",
  "chain_sync_checkpoints:list",
  "chain_sync_checkpoints:show",
  "chain_transactions:filter",
  "chain_transactions:list",
  "chain_transactions:show",
  "chains:filter",
  "chains:list",
  "chains:show",
  "coins:filter",
  "coins:list",
  "coins:show",
  "confirmation_policy_heads:filter",
  "confirmation_policy_heads:list",
  "confirmation_policy_heads:show",
  "custom:balances.read",
  "custom:reference.read",
  "custom:webhooks.read",
  "deposit_gaps:filter",
  "deposit_gaps:list",
  "deposit_gaps:show",
  "deposit_wallets:filter",
  "deposit_wallets:list",
  "deposit_wallets:show",
  // No field: key: wallets.address would expose every customer deposit address (see seedRoles.ts).
  "outbound_canonical_reorg_cases:filter",
  "outbound_canonical_reorg_cases:list",
  "outbound_canonical_reorg_cases:show",
  "outbound_reconciliation_cases:filter",
  "outbound_reconciliation_cases:list",
  "outbound_reconciliation_cases:show",
  "page:/overview",
  "page:/rates",
  "payments:filter",
  "payments:list",
  "payments:show",
  "wallet_transactions:filter",
  "wallet_transactions:list",
  "wallet_transactions:show",
  "wallets:filter",
  "wallets:list",
  "wallets:show",
  "withdrawals:filter",
  "withdrawals:list",
  "withdrawals:show",
];

const SEEDED_OPERATOR = [
  ...SEEDED_OBSERVER,
  "coins:create",
  "custom:blockchains.configure",
  "custom:coins.price_sources",
  "custom:fee_policy.configure",
  "custom:lane_items.return",
  "custom:rate_sources.configure",
  "custom:sweeps.interval",
  "custom:sweeps.run",
  "custom:treasury.receive",
  "custom:treasury_incidents.acknowledge",
  "custom:webhooks.manage",
  "custom:withdrawals.create",
  "field:audit_events.after_state",
  "field:audit_events.before_state",
  "field:audit_events.metadata",
  "field:chain_transactions.recipient_address",
  "field:chain_transactions.sender_address",
  "field:deposit_wallets.address",
  "field:payments.deposit_address",
  "field:payments.sender_address",
  "field:wallet_transactions.recipient_address",
  "field:wallet_transactions.sender_address",
  "field:wallets.address",
  "field:withdrawals.destination_address",
  "field:withdrawals.destination_tag",
].sort();

// Merchant staff: money screens and their webhooks, nothing else from Blockchain or System.
const SEEDED_MERCHANT = [
  "custom:balances.read",
  "custom:reference.read",
  "custom:treasury.receive",
  "custom:webhooks.manage",
  "custom:webhooks.read",
  "custom:withdrawals.create",
  "deposit_wallets:filter",
  "deposit_wallets:list",
  "deposit_wallets:show",
  "field:deposit_wallets.address",
  "field:payments.deposit_address",
  "field:payments.sender_address",
  "field:withdrawals.destination_address",
  "field:withdrawals.destination_tag",
  "page:/overview",
  "payments:filter",
  "payments:list",
  "payments:show",
  "withdrawals:filter",
  "withdrawals:list",
  "withdrawals:show",
];

test("the seeded roles grant exactly what the matrix says", async () => {
  const seeds = seedRoleGrants(catalogInputFromConfig(await liveConfig()));
  assert.deepEqual(
    seeds.map((role) => role.name),
    ["merchant", "observer", "operator"],
  );
  assert.deepEqual(seeds[0].permissions, SEEDED_MERCHANT);
  assert.deepEqual(seeds[1].permissions, SEEDED_OBSERVER);
  assert.deepEqual(seeds[2].permissions, SEEDED_OPERATOR);
  assert.equal(SEEDED_MERCHANT.length, 21, "a merchant grant was added or removed without a decision");
  assert.equal(SEEDED_OBSERVER.length, 50, "an observer read was added or removed without a decision");
  assert.equal(SEEDED_OPERATOR.length, 75, "an operator grant was added or removed without a decision");
});

async function menuFor(permissions: string[]): Promise<string[]> {
  const config = (await liveConfig()) as unknown as {
    menu: { type?: string; label?: string; visible?: (user: unknown) => boolean }[];
  };
  const viewer = session(permissions);
  return config.menu.filter((item) => item.visible?.(viewer)).map((item) => String(item.label));
}

test("a merchant sees the Merchant section and Webhooks, nothing else", async () => {
  assert.deepEqual(await menuFor(SEEDED_MERCHANT), [
    "Merchant",
    "Home",
    "Receive",
    "Payments",
    "Payouts",
    "Customers",
    "System",
    "Webhooks",
  ]);
});

test("the menu per seeded role: an observer has no Receive, only security_admin has Users and Roles", async () => {
  const all = [
    "Merchant",
    "Home",
    "Receive",
    "Payments",
    "Payouts",
    "Customers",
    "Blockchain",
    "Networks",
    "Transactions",
    "Assets",
    "Cases",
    "System",
    "Audit log",
    "Prices",
    "Webhooks",
    "Payout approval",
    "Users",
    "Roles",
  ];
  assert.deepEqual(await menuFor([WILDCARD]), all);
  // Payout approval is security_admin's alone, as the key its route holds.
  assert.deepEqual(
    await menuFor(SEEDED_OPERATOR),
    all.filter((label) => !["Payout approval", "Users", "Roles"].includes(label)),
  );
  assert.deepEqual(
    await menuFor(SEEDED_OBSERVER),
    all.filter((label) => !["Receive", "Payout approval", "Users", "Roles"].includes(label)),
  );
});

test("a door-gated page shows by any one of its route keys and grants no page key", async () => {
  const menu = withMenuVisibility([
    { type: "heading", label: "Blockchain" },
    { label: "Cases", path: "/cases" },
    { label: "Receive", path: "/receive" },
  ]) as { visible?: (user: unknown) => boolean }[];
  const visible = (keys: string[]) => menu.map((item) => item.visible?.(session(keys)));
  for (const key of [
    "outbound_reconciliation_cases:list",
    "outbound_canonical_reorg_cases:list",
    "deposit_gaps:list",
  ]) {
    assert.deepEqual(visible([key]), [true, true, false], key);
  }
  assert.deepEqual(visible(["custom:treasury.receive"]), [true, false, true]);
  assert.deepEqual(visible(["page:/cases", "page:/receive", "withdrawals:list", "custom:balances.read"]), [
    false,
    false,
    false,
  ]);
  const keys = catalogKeys(catalogInputFromConfig(await liveConfig()));
  assert.ok(!keys.has("page:/cases") && !keys.has("page:/receive"), "a door-gated page added a grantable page key");
  assert.ok(!keys.has("page:/webhooks") && !keys.has("page:/webhooks/deliveries"), "a webhook page added a page key");
  // Webhooks shows to whoever may read, change or open them, by any one of the three keys, and to nobody else.
  const webhooks = withMenuVisibility([
    { type: "heading", label: "System" },
    { label: "Webhooks", path: "/webhooks" },
  ]) as { visible?: (user: unknown) => boolean }[];
  for (const key of ["custom:webhooks.read", "custom:webhooks.manage", "custom:webhooks.private_addresses"]) {
    assert.deepEqual(
      webhooks.map((item) => item.visible?.(session([key]))),
      [true, true],
      key,
    );
  }
  assert.deepEqual(
    webhooks.map((item) => item.visible?.(session(["page:/webhooks", "audit_events:list"]))),
    [false, false],
  );
});

test("the permission matrix reads exactly as before the Cases and Receive pages", async () => {
  const { CONSOLE_CATALOG_INPUT } = await import("./index.js");
  const sections = Object.fromEntries(
    catalogOf(CONSOLE_CATALOG_INPUT).map((section) => [section.title, section.subjects.map((subject) => subject.id)]),
  );
  assert.deepEqual(sections, {
    Merchant: ["payments", "withdrawals", "deposit_wallets"],
    Blockchain: [
      "chains",
      "blockchains",
      "coins",
      "chain_transactions",
      "confirmation_policy_heads",
      "wallets",
      "wallet_transactions",
      "chain_sync_checkpoints",
      "outbound_reconciliation_cases",
      "outbound_canonical_reorg_cases",
      "deposit_gaps",
    ],
    System: ["admin_users", "admin_roles", "audit_events", "agent_sessions", "agent_turns"],
    Pages: ["/overview", "/rates"],
    Actions: DOORS.map((door) => door.door),
    "Sensitive fields": SENSITIVE_FIELDS.map((field) => `${field.resourceId}.${field.column}`),
  });
});

test("the seeded roles hold no key the console does not check", async () => {
  const known = catalogKeys(catalogInputFromConfig(await liveConfig()));
  for (const role of seedRoleGrants(catalogInputFromConfig(await liveConfig()))) {
    for (const key of role.permissions) {
      assert.ok(known.has(key), `${role.name} holds ${key}, which nothing checks`);
    }
  }
  assert.deepEqual(unknownDoorsIn(["reference.read", "sweeps.run"]), []);
  assert.deepEqual(unknownDoorsIn(["reference.read", "typo.door"]), ["typo.door"]);
});

test("duties stay separated: no seeded role administers identity", async () => {
  const seeds = seedRoleGrants(catalogInputFromConfig(await liveConfig()));
  for (const role of seeds) {
    for (const action of RESOURCE_ACTIONS) {
      for (const table of ["admin_users", "admin_roles"]) {
        assert.equal(
          can(new Set(role.permissions), resourceKey(table, action)),
          false,
          `${role.name} reaches ${table}:${action}`,
        );
      }
    }
  }
  const byName = (name: string) => new Set(seeds.find((role) => role.name === name)?.permissions ?? []);
  const operator = byName("operator");
  assert.equal(can(operator, doorKey("confirmation_policy.configure")), false);
  assert.equal(can(operator, doorKey("fee_policy.configure")), true);
  assert.equal(can(operator, doorKey("withdrawals.create")), true);
  assert.equal(can(operator, doorKey("treasury_incidents.acknowledge")), true);
  assert.equal(can(operator, doorKey("lane_items.return")), true);

  const merchant = byName("merchant");
  assert.ok(merchant.size > 0);
  assert.ok(
    [...merchant].every((key) => operator.has(key)),
    "the merchant holds a key the operator does not",
  );
  assert.equal(can(merchant, doorKey("confirmation_policy.configure")), false);
  assert.equal(can(merchant, doorKey("sweeps.run")), false);
  // What a payout may spend in fees is the operator's, beside the network it adds.
  assert.equal(can(merchant, doorKey("fee_policy.configure")), false);
  // Merchant and observer see the incidents (balances.read) but cannot close them.
  assert.equal(can(merchant, doorKey("treasury_incidents.acknowledge")), false);

  const observer = byName("observer");
  assert.equal(can(observer, doorKey("treasury_incidents.acknowledge")), false);
  assert.equal(can(observer, doorKey("fee_policy.configure")), false);
  // Owner 2026-11-21: the treasury's receive address goes to the operator and the merchant, not the observer.
  assert.equal(can(observer, doorKey("treasury.receive")), false);
  for (const role of [operator, merchant]) assert.equal(can(role, doorKey("treasury.receive")), true);
  // Set-aside items are listed under balances.read; only the operator returns one to its lane.
  for (const role of [merchant, observer]) assert.equal(can(role, doorKey("lane_items.return")), false);
  // Counting, crediting a gap and accepting arrivals credit the ledger, and failing a payout frees its amount: no seeded
  // role holds them.
  // So are the doors that replaced CLI commands: security_admin's alone.
  for (const door of [
    "treasury.count",
    "deposit_gaps.credit",
    "unrequested_arrivals.decide",
    "withdrawals.fail_consumed_nonce",
    "withdrawals.fail",
    "payouts.release_repeated",
    "payouts.hold",
    "cases.resolve",
    "scanners.clear_halt",
  ]) {
    for (const role of seeds)
      assert.equal(can(new Set(role.permissions), doorKey(door)), false, `${role.name} holds ${door}`);
    assert.equal(can(new Set([WILDCARD]), doorKey(door)), true, door);
  }
  assert.ok([...observer].every((key) => operator.has(key)));
  assert.ok(observer.size < operator.size);
  for (const key of observer) {
    assert.ok(
      !key.endsWith(":create") && !key.endsWith(":edit") && !key.endsWith(":delete"),
      `observer holds the write ${key}`,
    );
  }
  const observerFields: string[] = [];
  for (const field of SENSITIVE_FIELDS) {
    const subject = `${field.resourceId}.${field.column}`;
    assert.equal(
      can(observer, fieldKey(field.resourceId, field.column)),
      observerFields.includes(subject),
      `observer x ${subject}`,
    );
    assert.equal(can(operator, fieldKey(field.resourceId, field.column)), true, subject);
  }
  assert.equal(SENSITIVE_FIELDS.length, 13);
});

test("every registered resource action is either off or bound to its own key", async () => {
  const config = (await liveConfig()) as unknown as {
    resources: { resourceId?: string; table?: string; options?: { allowedActions?: Record<string, unknown> } }[];
  };
  const every = catalogKeys(catalogInputFromConfig(await liveConfig()));

  let checked = 0;
  for (const resource of config.resources) {
    const id = resource.resourceId ?? resource.table ?? "";
    const allowed = resource.options?.allowedActions ?? {};
    for (const action of RESOURCE_ACTIONS) {
      const gate = allowed[action];
      if (gate === false) {
        assert.ok(!every.has(resourceKey(id, action)), `${id}:${action} is off but has a key`);
        continue;
      }
      assert.equal(typeof gate, "function", `${id}.${action} is not gated at all`);
      const key = resourceKey(id, action);
      assert.ok(every.has(key), `${id}.${action} is gated by ${key}, which is not in the catalog`);

      // Non-vacuous both ways: the key opens it, and everything else does not.
      const withKey = await (gate as (ctx: unknown) => Promise<boolean>)({ adminUser: session([key]) });
      assert.equal(withKey, true, `${key} does not open ${id}.${action}`);
      const withoutKey = await (gate as (ctx: unknown) => Promise<boolean>)({
        adminUser: session([...every].filter((other) => other !== key)),
      });
      assert.equal(withoutKey, false, `${id}.${action} opens without ${key}`);
      const roleless = await (gate as (ctx: unknown) => Promise<boolean>)({ adminUser: {} });
      assert.equal(roleless, false, `${id}.${action} opens for a session with no permissions`);
      checked += 1;
    }
  }
  assert.ok(checked >= 40, `only ${checked} gates were exercised; the config did not load`);
});

test("no list offers AdminForth's Delete checked, which deletes what its hooks pass and reports one refusal", async () => {
  const config = (await liveConfig()) as unknown as {
    resources: {
      resourceId: string;
      options: { allowedActions: Record<string, unknown>; bulkActions?: { label?: string }[] };
    }[];
  };
  const deletable = config.resources.filter((resource) => resource.options.allowedActions.delete !== false);
  assert.ok(
    deletable.some((resource) => resource.resourceId === "admin_roles"),
    "premise: roles are deleted one by one",
  );
  for (const resource of config.resources) {
    assert.deepEqual(
      (resource.options.bulkActions ?? []).map((action) => action.label),
      [],
      resource.resourceId,
    );
  }
});

// Every route index.ts starts, started the same way: each sits under the cookie's path behind AdminForth's session, refuses
// a session holding none of its keys before it reads, records or calls anything, and names keys the catalog contains.
test("every console route is gated by keys the catalog contains, before anything else runs", async (t) => {
  const every = catalogKeys(catalogInputFromConfig(await liveConfig()));
  const { initConsoleApi } = await import("./api/routes.js");
  const { CONSOLE_API_BASE } = await import("./api/route.js");
  const authorized = new Set<unknown>();
  const routes: { route: string; handler: (req: unknown, res: unknown) => Promise<void> }[] = [];
  const register = (method: string) => (route: string, handler: (req: unknown, res: unknown) => Promise<void>) =>
    routes.push({ route: `${method} ${route}`, handler });
  const touched: string[] = [];
  const admin = {
    express: {
      authorize: (handler: unknown) => {
        authorized.add(handler);
        return handler;
      },
    },
    resource: (id: string) => {
      touched.push(id);
      throw new Error(`a refused request read ${id}`);
    },
  };
  initConsoleApi({ get: register("GET"), post: register("POST") } as never, admin as never, "testnet");
  assert.ok(routes.length >= 60, `only ${routes.length} routes were started`);

  const fetched = t.mock.method(globalThis, "fetch", async () => {
    throw new Error("a refused request reached the backend");
  });
  for (const { route, handler } of routes) {
    assert.ok(route.split(" ")[1].startsWith(`${CONSOLE_API_BASE}/`), `${route} is outside the session cookie's path`);
    assert.ok(authorized.has(handler), `${route} skips AdminForth's session check`);
    let status = 200;
    let body: { error?: string } = {};
    const res = {
      status(code: number) {
        status = code;
        return res;
      },
      json(value: never) {
        body = value;
      },
      setHeader() {},
    };
    await handler(
      { adminUser: { dbUser: { role: "operator" }, permissions: [] }, params: {}, query: {}, body: {} },
      res,
    );
    assert.equal(status, 403, `${route} answered a session without keys`);
    const keys = /^Your role does not hold (?:any of )?(.+)$/.exec(body.error ?? "")?.[1].split(", ") ?? [];
    assert.ok(keys.length > 0, `${route} named no key: ${body.error}`);
    for (const key of keys) assert.ok(every.has(key), `${route} is gated by ${key}, which is not in the catalog`);
  }
  assert.deepEqual(touched, [], "a refused request read the database");
  assert.equal(fetched.mock.callCount(), 0);
});

// The gate lives in route() (api/route.ts), whose type needs a key: no module may register beside it.
test("no API module registers a route except through route()", async () => {
  const files = (await readdir(path.join(here, "api"))).filter(
    (name) => name.endsWith(".ts") && !name.endsWith(".test.ts"),
  );
  assert.ok(files.length >= 20, "the api directory did not load");
  // closedRoutes.ts answers AdminForth's own ungated paths with 404: it opens nothing.
  for (const file of files.filter((name) => name !== "route.ts" && name !== "closedRoutes.ts")) {
    const body = await readFile(path.join(here, "api", file), "utf8");
    assert.doesNotMatch(
      body,
      /\bapp\s*(?:\.\s*(?:get|post|put|patch|delete|all|use)\b|\[)/,
      `${file} registers a route on the app`,
    );
    assert.doesNotMatch(body, /\.express\.authorize\(/, `${file} authorizes a handler of its own`);
  }
});

test("a resource cannot be registered without gates, and a declared false survives", () => {
  // Explicit type argument, or TS infers { delete: boolean } and the indexed reads below do not compile.
  const gated = withPermissionGates<ResourceShape>([
    { resourceId: "widgets", options: { allowedActions: { delete: false } } },
    { table: "gadgets" },
  ]);
  assert.equal(gated[0].options?.allowedActions?.delete, false);
  for (const action of ["list", "show", "filter", "create", "edit"]) {
    assert.equal(typeof gated[0].options?.allowedActions?.[action], "function", action);
  }
  for (const action of RESOURCE_ACTIONS) {
    assert.equal(typeof gated[1].options?.allowedActions?.[action], "function", action);
  }
  assert.throws(() => withPermissionGates([{ label: "nameless" }]), /neither resourceId nor table/);
});

test("gateableActions reports what the matrix may offer", () => {
  assert.deepEqual(gateableActions({ resourceId: "x" }), [...RESOURCE_ACTIONS]);
  assert.deepEqual(
    gateableActions({ resourceId: "x", options: { allowedActions: { create: false, edit: false, delete: false } } }),
    ["list", "show", "filter"],
  );
});

test("a sidebar entry is hidden from a session that cannot open it", () => {
  const menu = withMenuVisibility([
    { type: "heading", label: "LEDGER" },
    { label: "Wallets", resourceId: "wallets" },
    { label: "Rates", path: "/rates" },
    { type: "heading", label: "SYSTEM" },
    { label: "Users", resourceId: "admin_users" },
  ]) as { visible?: (user: unknown) => boolean }[];

  const visible = (user: unknown) => menu.map((item) => item.visible?.(user));

  assert.deepEqual(visible(session(["wallets:list"])), [true, true, false, false, false]);
  assert.deepEqual(visible(session(["page:/rates"])), [true, false, true, false, false]);
  assert.deepEqual(visible(session(["admin_users:list"])), [false, false, false, true, true]);
  assert.deepEqual(visible(session([])), [false, false, false, false, false]);
  assert.deepEqual(visible(session([WILDCARD])), [true, true, true, true, true]);
  assert.equal(menu[3].visible?.(session(["wallets:list"])), false);
});

test("every menu entry in the live console resolves through a real key", async () => {
  const config = (await liveConfig()) as unknown as {
    menu: { type?: string; resourceId?: string; path?: string; visible?: (user: unknown) => boolean }[];
  };
  const every = [...catalogKeys(catalogInputFromConfig(await liveConfig()))];
  let entries = 0;
  for (const item of config.menu) {
    assert.equal(typeof item.visible, "function", `a menu entry has no visibility gate`);
    if (item.type === "heading") continue;
    const keys = item.resourceId
      ? [resourceKey(item.resourceId, "list")]
      : (DOOR_GATED_PAGES[item.path ?? ""] ?? [pageKey(item.path ?? "")]);
    for (const key of keys) {
      assert.ok(every.includes(key), `menu entry resolves ${key}, which is not in the catalog`);
      assert.equal(item.visible?.(session([key])), true, key);
    }
    assert.equal(item.visible?.(session(every.filter((other) => !keys.includes(other)))), false, keys.join());
    entries += 1;
  }
  assert.ok(entries >= 13, `only ${entries} menu entries were checked`);
});

test("a sensitive column is withheld from a session without its key, values and all", () => {
  const { backendOnly, showIn } = sensitiveColumn("wallets", "address");
  const key = fieldKey("wallets", "address");
  const holder = { adminUser: session([key]) };
  const stranger = { adminUser: session([]) };

  assert.equal(backendOnly(holder), false);
  assert.equal(backendOnly(stranger), true);
  for (const page of ["list", "show", "filter"] as const) {
    assert.equal((showIn[page] as (c: unknown) => boolean)(holder), true, page);
    assert.equal((showIn[page] as (c: unknown) => boolean)(stranger), false, page);
  }
  // Gating never widens where a column appears.
  const narrowed = sensitiveColumn("chain_transactions", "sender_address", { list: false });
  const senderHolder = { adminUser: session([fieldKey("chain_transactions", "sender_address")]) };
  assert.equal(narrowed.showIn.list, false);
  assert.equal((narrowed.showIn.show as (c: unknown) => boolean)(senderHolder), true);
  assert.equal((narrowed.showIn.show as (c: unknown) => boolean)(stranger), false);
  // ...and the key of a DIFFERENT sensitive column does not open this one.
  assert.equal((narrowed.showIn.show as (c: unknown) => boolean)(holder), false);
});

test("who acted (an admin's email) goes only to a session that may read the audit log", async () => {
  const config = (await liveConfig()) as unknown as {
    resources: {
      resourceId?: string;
      table?: string;
      columns?: { name: string; backendOnly?: unknown; showIn?: Record<string, unknown> }[];
    }[];
  };
  for (const [id, name] of [
    ["deposit_gaps", "credited_by"],
    ["outbound_reconciliation_cases", "resolution_actor_id"],
  ] as const) {
    const column = config.resources
      .find((resource) => (resource.resourceId ?? resource.table) === id)
      ?.columns?.find((c) => c.name === name);
    assert.ok(column, `${id}.${name} is not a registered column`);
    const gate = column.backendOnly as (ctx: { adminUser: unknown }) => boolean;
    const shown = column.showIn?.show as (ctx: { adminUser: unknown }) => boolean;
    for (const [keys, sent] of [
      [["audit_events:list"], true],
      [[WILDCARD], true],
      [[`${id}:list`, `${id}:show`], false],
      [[], false],
    ] as const) {
      assert.equal(gate({ adminUser: session([...keys]) }), !sent, `${id}.${name} for ${keys.join(",") || "no key"}`);
      assert.equal(shown({ adminUser: session([...keys]) }), sent, `${id}.${name} for ${keys.join(",") || "no key"}`);
    }
    assert.deepEqual([column.showIn?.list, column.showIn?.filter], [false, false]);
  }
});

test("every declared sensitive field is a real column, and is actually gated", async () => {
  const config = (await liveConfig()) as unknown as {
    resources: { resourceId?: string; table?: string; columns?: { name: string; backendOnly?: unknown }[] }[];
  };
  assert.ok(SENSITIVE_FIELDS.length > 0);
  for (const field of SENSITIVE_FIELDS) {
    const resource = config.resources.find(
      (candidate) => (candidate.resourceId ?? candidate.table) === field.resourceId,
    );
    assert.ok(resource, `${field.resourceId} is not a registered resource`);
    const column = resource.columns?.find((candidate) => candidate.name === field.column);
    assert.ok(column, `${field.resourceId} has no column ${field.column}`);
    assert.equal(
      typeof column.backendOnly,
      "function",
      `${field.resourceId}.${field.column} is declared sensitive but is not gated`,
    );
  }
});

test("the catalog covers every registered resource and reads in sidebar order", async () => {
  const { CONSOLE_CATALOG_INPUT } = await import("./index.js");
  const sections = catalogOf(CONSOLE_CATALOG_INPUT);
  const titles = sections.map((section) => section.title);
  assert.deepEqual(titles, ["Merchant", "Blockchain", "System", "Pages", "Actions", "Sensitive fields"]);

  const config = (await liveConfig()) as unknown as { resources: { resourceId?: string; table?: string }[] };
  const covered = new Set(
    sections.flatMap((section) => (section.actions.length > 1 ? section.subjects.map((s) => s.id) : [])),
  );
  for (const resource of config.resources) {
    const id = resource.resourceId ?? resource.table ?? "";
    assert.ok(covered.has(id), `${id} is registered but absent from the permission matrix`);
  }

  for (const section of sections) {
    assert.ok(section.subjects.length > 0, `${section.title} is empty`);
    for (const subject of section.subjects) {
      const cells = Object.values(subject.cells).filter(Boolean);
      assert.ok(cells.length > 0, `${section.title}/${subject.id} grants nothing`);
      for (const cell of cells) {
        assert.match(cell!.key, /^[a-z_]+[a-z_./:0-9-]*$/, cell!.key);
        assert.ok(["normal", "high"], cell!.risk);
      }
    }
  }

  assert.equal(
    catalogKeys(catalogInputFromConfig(await liveConfig())).size,
    108,
    "the permission vocabulary changed size without a decision",
  );
});

test("every door in the vocabulary is a key, and the risky ones are marked", async () => {
  const sections = catalogOf(catalogInputFromConfig(await liveConfig()));
  const doors = sections.find((section) => section.title === "Actions");
  assert.ok(doors);
  assert.deepEqual(
    doors.subjects.map((subject) => subject.id),
    DOORS.map((door) => door.door),
  );
  for (const subject of doors.subjects) {
    assert.equal(subject.cells.access?.key, doorKey(subject.id));
    assert.ok(subject.description, `${subject.id} has no description for the matrix`);
  }
  const risk = (door: string) => doors.subjects.find((subject) => subject.id === door)?.cells.access?.risk;
  assert.equal(risk("withdrawals.create"), "high");
  assert.equal(risk("confirmation_policy.configure"), "high");
  assert.equal(risk("fee_policy.configure"), "high");
  assert.equal(risk("coins.price_sources"), "high");
  assert.equal(risk("sweeps.run"), "high");
  assert.equal(risk("treasury_incidents.acknowledge"), "high");
  assert.equal(risk("treasury.count"), "high");
  assert.equal(risk("treasury.receive"), "high");
  assert.equal(risk("lane_items.return"), "high");
  assert.equal(risk("withdrawals.fail_consumed_nonce"), "high");
  assert.equal(risk("withdrawals.fail"), "high");
  for (const door of ["payouts.release_repeated", "payouts.hold", "cases.resolve", "scanners.clear_halt"]) {
    assert.equal(risk(door), "high", door);
  }
  assert.equal(risk("reference.read"), "normal");
});

test("custom resource renderers retain resource grants without adding page grants", () => {
  const input = catalogInputFromConfig({
    resources: [{ resourceId: "wallets", table: "wallets" }],
    customization: {
      customPages: [{ path: "/resource/wallets" }, { path: "/resource/wallets/show/:id" }, { path: "/overview" }],
    },
  });
  assert.deepEqual(input.pages, [{ path: "/overview", label: "/overview" }]);
  const keys = catalogKeys(input);
  assert.ok(keys.has("wallets:list"));
  assert.ok(!keys.has("page:/resource/wallets"));
});

test("Roles and Users open at their resource paths, each handed the live permission catalog", async () => {
  const { admin, CONSOLE_CATALOG_INPUT } = await import("./index.js");
  const pages = admin.config.customization.customPages ?? [];
  for (const [path, file] of [
    ["/resource/admin_roles", "@@/pages/Roles.vue"],
    ["/resource/admin_users", "@@/pages/Users.vue"],
  ]) {
    const component = pages.find((page) => page.path === path)?.component as
      { file?: string; meta?: { catalog?: unknown } } | undefined;
    assert.equal(component?.file, file, `${path} does not open ${file}`);
    assert.deepEqual(
      component?.meta?.catalog,
      catalogOf(CONSOLE_CATALOG_INPUT),
      `${path} has no catalog to draw its grid from`,
    );
  }
});

test("the roles editor refuses a key nothing checks, and the wildcard", async () => {
  const adminforth = { config: await liveConfig() } as never;

  const good = validateGrants(adminforth, ["wallets:list", "wallets:list", "chains:show"]);
  assert.deepEqual(good, { ok: true, permissions: ["chains:show", "wallets:list"] });

  const wildcard = validateGrants(adminforth, [WILDCARD]);
  assert.equal(wildcard.ok, false);
  assert.match((wildcard as { error: string }).error, /cannot be saved from the console/);

  const invented = validateGrants(adminforth, ["wallets:list", "treasury:drain"]);
  assert.equal(invented.ok, false);
  assert.match((invented as { error: string }).error, /No such permission: treasury:drain/);

  const wrongShape = validateGrants(adminforth, { wallets: true });
  assert.equal(wrongShape.ok, false);

  // An empty grant is a role that may do nothing, which is allowed to exist.
  assert.deepEqual(validateGrants(adminforth, []), { ok: true, permissions: [] });
  assert.deepEqual(validateGrants(adminforth, undefined), { ok: true, permissions: [] });
});

const view = (users: { id: string; role?: unknown }[], roles: { name: string; permissions?: unknown }[]) => ({
  users: async () => users,
  roles: async () => roles,
  role: async (name: string) => roles.find((role) => role.name === name) ?? null,
});

test("a change that would leave nobody able to edit roles is refused", async () => {
  const roles = [
    { name: "security_admin", permissions: [WILDCARD] },
    { name: "operator", permissions: ["wallets:list"] },
  ];
  const users = [
    { id: "boss", role: "security_admin" },
    { id: "ops", role: "operator" },
  ];
  const accounts = view(users, roles);

  assert.equal(await roleAdministratorsAfter(accounts), 1);

  assert.equal(
    await roleAdministratorsAfter(accounts, { role: { name: "security_admin", permissions: ["wallets:list"] } }),
    0,
  );
  const refused = await refuseIfLastAdministrator(
    accounts,
    { role: { name: "security_admin", permissions: ["wallets:list"] } },
    "Saving role",
  );
  assert.equal(refused?.ok, false);
  assert.match(refused!.error, /no account able to edit roles/);
  // Words, not keys: the refusal is read by a person.
  assert.doesNotMatch(refused!.error, new RegExp(ROLE_ADMINISTRATION_KEY));

  assert.equal(
    await refuseIfLastAdministrator(
      accounts,
      { role: { name: "security_admin", permissions: [...ROLE_ADMINISTRATION_KEYS] } },
      "Saving role",
    ),
    null,
  );

  assert.equal(await roleAdministratorsAfter(accounts, { user: { id: "boss", role: "operator" } }), 0);
  assert.equal(await roleAdministratorsAfter(accounts, { user: { id: "boss", role: null } }), 0);
  assert.equal(await roleAdministratorsAfter(accounts, { user: { id: "ops", role: null } }), 1);
});

test("a second administrator makes every one of those changes safe", async () => {
  const accounts = view(
    [
      { id: "boss", role: "security_admin" },
      { id: "deputy", role: "grantor" },
    ],
    [
      { name: "security_admin", permissions: [WILDCARD] },
      { name: "grantor", permissions: [...ROLE_ADMINISTRATION_KEYS] },
    ],
  );
  assert.equal(await roleAdministratorsAfter(accounts), 2);
  assert.equal(await refuseIfLastAdministrator(accounts, { user: { id: "boss", role: null } }, "Deleting"), null);
  assert.equal(
    await refuseIfLastAdministrator(accounts, { role: { name: "security_admin", permissions: [] } }, "Saving"),
    null,
  );
});

test("a role nobody holds administers nothing, so counting is over accounts", async () => {
  const accounts = view(
    [{ id: "ops", role: "operator" }],
    [
      { name: "operator", permissions: ["wallets:list"] },
      { name: "unheld_grantor", permissions: [...ROLE_ADMINISTRATION_KEYS] },
    ],
  );
  assert.equal(await roleAdministratorsAfter(accounts), 0);
  assert.equal(await roleAdministratorsAfter(view([{ id: "x", role: "ghost" }], [])), 0);
  assert.equal(await roleAdministratorsAfter(view([{ id: "x" }], [])), 0);
});

function hooksOf(config: unknown, resourceId: string, action: string, phase: string) {
  const resource = (config as { resources: { resourceId?: string; table?: string; hooks?: never }[] }).resources.find(
    (candidate) => (candidate.resourceId ?? candidate.table) === resourceId,
  );
  assert.ok(resource, `${resourceId} is not registered`);
  const hook = ((resource.hooks ?? {}) as Record<string, Record<string, unknown>>)[action]?.[phase];
  const list = (Array.isArray(hook) ? hook : [hook]).filter(
    (entry): entry is (ctx: never) => Promise<{ ok: boolean; error?: string }> => typeof entry === "function",
  );
  assert.ok(list.length > 0, `${resourceId}.${action}.${phase} has no hook`);
  return list;
}

function fakeAdminforth(
  config: unknown,
  users: { id: string; email?: string; role?: unknown }[],
  roles: { name: string; permissions?: unknown }[],
) {
  const audited: Record<string, unknown>[] = [];
  const tables: Record<string, unknown> = {
    admin_users: { list: async () => users },
    admin_roles: {
      list: async () => roles,
      get: async (filter: { value?: unknown }[]) => roles.find((role) => role.name === filter?.[0]?.value) ?? null,
    },
    audit_events: {
      create: async (row: Record<string, unknown>) => {
        audited.push(row);
        return { ok: true };
      },
    },
  };
  return {
    audited,
    adminforth: {
      config,
      resource: (id: string) => {
        assert.ok(id in tables, `the fake models no resource ${id}`);
        return tables[id];
      },
    },
  };
}

/** Runs a hook chain the way AdminForth does: stop at the first refusal. */
async function runHooks(hooks: ((ctx: never) => Promise<{ ok: boolean; error?: string }>)[], ctx: unknown) {
  for (const hook of hooks) {
    const outcome = await hook(ctx as never);
    if (outcome && outcome.ok === false) return outcome;
  }
  return { ok: true as const };
}

test("the authorize hook turns a role name into the session's permissions", async () => {
  const { permissionResolvingHook } = await import("./permissions.js");
  const roles = [
    { name: "operator", permissions: ["wallets:list", "wallets:show"] },
    { name: "empty", permissions: [] },
    { name: "broken", permissions: "not json" },
  ];
  const hook = permissionResolvingHook(() => ({
    get: async (name: string) => roles.find((role) => role.name === name) ?? null,
  }));

  const resolve = async (role: unknown) => {
    const adminUser: Record<string, unknown> = { dbUser: { role } };
    const outcome = await hook({ adminUser, adminforth: {} });
    return { permissions: adminUser.permissions, allowed: outcome.allowed };
  };

  assert.deepEqual((await resolve("operator")).permissions, ["wallets:list", "wallets:show"]);
  for (const role of ["empty", "broken", "deleted_role", "", undefined, null, 7, {}]) {
    assert.deepEqual((await resolve(role)).permissions, [], JSON.stringify(role));
  }
  assert.equal((await resolve("empty")).allowed, true);
  assert.equal((await resolve("deleted_role")).allowed, true);
  assert.equal((await hook(undefined)).allowed, true);
  assert.equal((await hook({})).allowed, true);
});

test("every sensitive column's registered gate actually withholds its value", async () => {
  const config = (await liveConfig()) as unknown as {
    resources: {
      resourceId?: string;
      table?: string;
      columns?: { name: string; backendOnly?: unknown; showIn?: Record<string, unknown> }[];
    }[];
  };

  let checked = 0;
  for (const field of SENSITIVE_FIELDS) {
    const resource = config.resources.find(
      (candidate) => (candidate.resourceId ?? candidate.table) === field.resourceId,
    );
    const column = resource?.columns?.find((candidate) => candidate.name === field.column);
    assert.ok(column, `${field.resourceId}.${field.column} is not a registered column`);

    const key = fieldKey(field.resourceId, field.column);
    const gate = column.backendOnly as (ctx: { adminUser: unknown }) => boolean;
    assert.equal(typeof gate, "function", `${key} is not gated`);

    // Invoked, not type-checked: a gate on a mistyped key is still a function that returns a boolean.
    assert.equal(gate({ adminUser: session([key]) }), false, `${key} withholds from its holder`);
    assert.equal(gate({ adminUser: session([]) }), true, `${key} is sent without its key`);
    assert.equal(
      gate({ adminUser: session([...catalogKeys(catalogInputFromConfig(config as never))].filter((k) => k !== key)) }),
      true,
      `${key} is sent to a session holding every OTHER key`,
    );
    assert.equal(gate({ adminUser: {} }), true, `${key} is sent to a session with no permissions`);
    assert.equal(gate({ adminUser: session([WILDCARD]) }), false, `${key} withholds from the wildcard`);
    checked += 1;
  }
  assert.equal(checked, SENSITIVE_FIELDS.length);
  assert.equal(checked, 13, "a sensitive column was added or removed without a decision");
});

test("the identity doors are wired to the lockout and amplification guards", async () => {
  const config = await liveConfig();
  const sole = [{ id: "boss", email: "boss@example.com", role: "security_admin" }];
  const roles = [
    { name: "security_admin", permissions: [WILDCARD] },
    { name: "weak", permissions: ["wallets:list"] },
  ];
  const wildcardSession = { dbUser: { id: "boss", role: "security_admin" }, permissions: [WILDCARD] };

  {
    const { adminforth } = fakeAdminforth(config, sole, roles);
    const outcome = await runHooks(hooksOf(config, "admin_users", "edit", "beforeSave"), {
      oldRecord: { id: "boss", email: "boss@example.com", role: "security_admin" },
      updates: { role: "weak" },
      adminUser: { dbUser: { id: "somebody_else", role: "security_admin" }, permissions: [WILDCARD] },
      adminforth,
    });
    assert.equal(outcome.ok, false, "the last administrator was moved off role administration");
    assert.match(outcome.error ?? "", /no account able to edit roles/);
  }

  {
    const { adminforth } = fakeAdminforth(config, sole, roles);
    const outcome = await runHooks(hooksOf(config, "admin_users", "delete", "beforeSave"), {
      record: { id: "boss", email: "boss@example.com", role: "security_admin" },
      adminUser: wildcardSession,
      adminforth,
    });
    assert.equal(outcome.ok, false, "the last administrator was deleted");
    assert.match(outcome.error ?? "", /no account able to edit roles/);
  }

  {
    const { adminforth } = fakeAdminforth(config, sole, roles);
    const outcome = await runHooks(hooksOf(config, "admin_roles", "edit", "beforeSave"), {
      oldRecord: { name: "security_admin", label: "x", permissions: [WILDCARD] },
      updates: { permissions: ["wallets:list"] },
      adminUser: wildcardSession,
      adminforth,
    });
    assert.equal(outcome.ok, false, "role administration was edited away");
    assert.match(outcome.error ?? "", /no account able to edit roles/);
  }

  // Positive half: without it the refusals above would pass for doors that refuse everything.
  {
    const two = [...sole, { id: "deputy", email: "deputy@example.com", role: "grantor" }];
    const withGrantor = [...roles, { name: "grantor", permissions: [...ROLE_ADMINISTRATION_KEYS] }];
    const { adminforth, audited } = fakeAdminforth(config, two, withGrantor);
    const outcome = await runHooks(hooksOf(config, "admin_users", "delete", "beforeSave"), {
      record: { id: "boss", email: "boss@example.com", role: "security_admin" },
      adminUser: wildcardSession,
      adminforth,
    });
    assert.equal(outcome.ok, true, outcome.error ?? "no error text");
    assert.equal(audited.length, 1, "the deletion wrote no audit evidence");
    assert.equal(audited[0].action, "admin_console.admin_users.delete");
  }
});

test("an identity door refuses to hand out more than the actor holds", async () => {
  const config = await liveConfig();
  const roles = [
    { name: "security_admin", permissions: [WILDCARD] },
    { name: "helpdesk", permissions: ["admin_users:list", "admin_users:show", "admin_users:edit"] },
  ];
  const users = [
    { id: "boss", email: "boss@example.com", role: "security_admin" },
    { id: "help", email: "help@example.com", role: "helpdesk" },
  ];
  const helpdesk = {
    dbUser: { id: "help", role: "helpdesk" },
    permissions: roles[1].permissions,
  };

  // Editing a stronger account is a takeover too: password is writable on edit.
  for (const [what, ctx] of [
    [
      "raising an account into a stronger role",
      {
        oldRecord: { id: "help", email: "help@example.com", role: "helpdesk" },
        updates: { role: "security_admin", password: "Takeover123" },
      },
    ],
    [
      "editing an account that already outranks it",
      {
        oldRecord: { id: "boss", email: "boss@example.com", role: "security_admin" },
        updates: { password: "Takeover123" },
      },
    ],
  ] as const) {
    const { adminforth } = fakeAdminforth(config, users, roles);
    const outcome = await runHooks(hooksOf(config, "admin_users", "edit", "beforeSave"), {
      ...ctx,
      adminUser: helpdesk,
      adminforth,
    });
    assert.equal(outcome.ok, false, what);
    assert.match(outcome.error ?? "", /your own role does not hold|cannot change your own role/);
  }

  {
    const { adminforth } = fakeAdminforth(config, users, roles);
    const outcome = await runHooks(hooksOf(config, "admin_users", "create", "beforeSave"), {
      record: { email: "new@example.com", role: "security_admin", password: "Takeover123" },
      adminUser: helpdesk,
      adminforth,
    });
    assert.equal(outcome.ok, false, "a weaker account created a stronger one");
    assert.match(outcome.error ?? "", /your own role does not hold/);
  }

  // And the positive half: editing a peer is fine, and still audited.
  {
    const { adminforth, audited } = fakeAdminforth(config, users, roles);
    const outcome = await runHooks(hooksOf(config, "admin_users", "edit", "beforeSave"), {
      oldRecord: { id: "other", email: "other@example.com", role: "helpdesk" },
      updates: { email: "renamed@example.com" },
      adminUser: helpdesk,
      adminforth,
    });
    assert.equal(outcome.ok, true, outcome.error ?? "no error text");
    assert.equal(audited.length, 1);
  }
});

test("deleting a seeded role is capped by the grants the next start gives it back", async () => {
  const config = await liveConfig();
  // The delete hook derives what a start gives back from the live config; it must be what the start uses.
  const { CONSOLE_CATALOG_INPUT } = await import("./index.js");
  assert.deepEqual(seedRoleGrants(catalogInputFromConfig(config as never)), seedRoleGrants(CONSOLE_CATALOG_INPUT));
  const merchant = seedRoleGrants(catalogInputFromConfig(config as never)).find((seed) => seed.name === "merchant")!;
  const access = {
    dbUser: { id: "access", role: "access_admin" },
    permissions: ["admin_roles:list", "admin_roles:show", "admin_roles:create", "admin_roles:delete"],
  };

  // A deleted seeded role comes back holding its seed grants, so those are what deleting it hands out.
  for (const [who, adminUser, allowed] of [
    ["an administrator without merchant's seed grants", access, false],
    [
      "an administrator holding them",
      { ...access, permissions: [...access.permissions, ...merchant.permissions] },
      true,
    ],
    ["full access", { dbUser: { id: "boss", role: "security_admin" }, permissions: [WILDCARD] }, true],
  ] as const) {
    const { adminforth, audited } = fakeAdminforth(config, [], []);
    const outcome = await runHooks(hooksOf(config, "admin_roles", "delete", "beforeSave"), {
      record: { name: "merchant", label: "Merchant", permissions: [] },
      adminUser,
      adminforth,
    });
    assert.equal(outcome.ok, allowed, `${who}: ${outcome.error}`);
    if (!allowed) {
      assert.match(outcome.error ?? "", /^Deleting role "merchant" needs permissions your own role does not hold: /);
    }
    assert.equal(audited.length, allowed ? 1 : 0, who);
  }

  // A role no start re-creates is not under the seed ceiling, only under its own grants.
  const { adminforth } = fakeAdminforth(config, [], []);
  const custom = await runHooks(hooksOf(config, "admin_roles", "delete", "beforeSave"), {
    record: { name: "lister", label: "Lister", permissions: ["admin_roles:list"] },
    adminUser: access,
    adminforth,
  });
  assert.equal(custom.ok, true, custom.error ?? "no error text");
  const stronger = await runHooks(hooksOf(config, "admin_roles", "delete", "beforeSave"), {
    record: { name: "payer", label: "Payer", permissions: ["custom:withdrawals.create"] },
    adminUser: access,
    adminforth,
  });
  assert.equal(stronger.ok, false, "a delegated administrator deleted a role holding what it does not");
  assert.match(
    stronger.error ?? "",
    /^Deleting role "payer" needs permissions your own role does not hold: custom:withdrawals\.create\.$/,
  );
});

test("a delegated role editor cannot change a role that holds more than it does, the full-access role first", async () => {
  const config = await liveConfig();
  const editor = {
    dbUser: { id: "del", role: "role_editor" },
    permissions: ["admin_roles:list", "admin_roles:show", "admin_roles:edit", "wallets:list"],
  };
  const users = [
    { id: "boss", email: "boss@example.com", role: "security_admin" },
    { id: "del", email: "del@example.com", role: "role_editor" },
  ];
  const securityAdmin = { name: "security_admin", label: "Security Admin", permissions: [WILDCARD] };
  const payer = { name: "payer", label: "Payer", permissions: ["custom:withdrawals.create"] };
  const reader = { name: "reader", label: "Reader", permissions: ["wallets:list"] };
  const roles = [
    securityAdmin,
    { name: "role_editor", label: "Edits roles", permissions: editor.permissions },
    payer,
    reader,
  ];
  const edit = async (oldRecord: typeof reader, updates: Record<string, unknown>, adminUser: unknown = editor) => {
    const { adminforth, audited } = fakeAdminforth(config, users, roles);
    const outcome = await runHooks(hooksOf(config, "admin_roles", "edit", "beforeSave"), {
      oldRecord,
      updates,
      adminUser,
      adminforth,
    });
    return { outcome, audited };
  };

  for (const [what, oldRecord, updates, beyond] of [
    ["stripping the full-access role to one key", securityAdmin, { permissions: ["admin_roles:list"] }, "\\*"],
    ["emptying the full-access role", securityAdmin, { permissions: [] }, "\\*"],
    ["relabelling the full-access role", securityAdmin, { label: "Mine now" }, "\\*"],
    [
      "stripping a stronger role down to the editor's own keys",
      payer,
      { permissions: ["wallets:list"] },
      "custom:withdrawals\\.create",
    ],
  ] as const) {
    const { outcome, audited } = await edit(oldRecord, { ...updates });
    assert.equal(outcome.ok, false, what);
    assert.match(
      outcome.error ?? "",
      new RegExp(`^Editing role "${oldRecord.name}" needs permissions your own role does not hold: ${beyond}\\.$`),
      what,
    );
    assert.equal(audited.length, 0, `${what} wrote an audit row`);
  }

  // Positive halves: a role within the editor's grants, and a full-access holder on the stronger roles.
  const within = await edit(reader, { permissions: [] });
  assert.equal(within.outcome.ok, true, within.outcome.error ?? "no error text");
  assert.equal(within.audited.length, 1);
  const owner = { dbUser: { id: "boss", role: "security_admin" }, permissions: [WILDCARD] };
  for (const oldRecord of [payer, securityAdmin]) {
    const byOwner = await edit(oldRecord, { permissions: ["wallets:list"] }, owner);
    assert.equal(byOwner.outcome.ok, true, `${oldRecord.name}: ${byOwner.outcome.error}`);
  }
});

// list() honours its limit as AdminForth's does, so a capped read of these tables misses rows past the cap.
function pagedAdminforth(
  config: unknown,
  users: { id: string; email?: string; role?: unknown }[],
  roles: { name: string; permissions?: unknown }[],
) {
  const fake = fakeAdminforth(config, users, roles);
  const pages: Record<string, unknown[]> = { admin_users: users, admin_roles: roles };
  const resource = fake.adminforth.resource;
  fake.adminforth.resource = (id: string) => {
    const table = resource(id) as Record<string, unknown>;
    if (!(id in pages)) return table;
    return {
      ...table,
      list: async (_filters: unknown, limit?: number | null) => pages[id].slice(0, limit ?? undefined),
    };
  };
  return fake;
}

const fillers = (count: number, permissions: string[]) =>
  Array.from({ length: count }, (_, at) => ({ name: `filler_${at}`, permissions }));

test("the ceiling reads a role by its name, past any page of roles, and refuses a role it cannot read", async () => {
  const config = await liveConfig();
  // More roles than a page; the stronger role sorts after them.
  const roles = [
    ...fillers(1000, ["wallets:list"]),
    { name: "payout_admin", permissions: ["custom:withdrawals.create"] },
    { name: "peer", permissions: ["wallets:list"] },
  ];
  const users = [
    { id: "boss", email: "boss@example.com", role: "security_admin" },
    { id: "p1", email: "p1@example.com", role: "peer" },
  ];
  const provisioner = {
    dbUser: { id: "prov", role: "provisioner" },
    permissions: ["admin_users:list", "admin_users:show", "admin_users:create", "admin_users:edit", "wallets:list"],
  };
  const create = async (role: string) => {
    const { adminforth, audited } = pagedAdminforth(config, users, roles);
    const outcome = await runHooks(hooksOf(config, "admin_users", "create", "beforeSave"), {
      record: { email: "new@example.com", role, password: "Takeover123" },
      adminUser: provisioner,
      adminforth,
    });
    return { outcome, audited };
  };

  const stronger = await create("payout_admin");
  assert.equal(
    stronger.outcome.ok,
    false,
    "an account was created in a role past the first page that holds more than its creator",
  );
  assert.match(stronger.outcome.error ?? "", /your own role does not hold: custom:withdrawals\.create/);
  assert.equal(stronger.audited.length, 0);

  const unknown = await create("ghost_role");
  assert.equal(unknown.outcome.ok, false, "an account was created in a role nobody can read");
  assert.match(unknown.outcome.error ?? "", /is refused: no role named "ghost_role" exists\.$/);

  const { adminforth } = pagedAdminforth(config, users, roles);
  const raised = await runHooks(hooksOf(config, "admin_users", "edit", "beforeSave"), {
    oldRecord: users[1],
    updates: { role: "payout_admin" },
    adminUser: provisioner,
    adminforth,
  });
  assert.equal(raised.ok, false, "an account was moved into a stronger role past the first page");

  // Positive half: a role past the page that holds nothing beyond the creator.
  const peer = await create("peer");
  assert.equal(peer.outcome.ok, true, peer.outcome.error ?? "no error text");
});

test("an account's role is checked as the database will read it: a value that is not a role's name is refused", async () => {
  const config = await liveConfig();
  // The role column is text and nothing checks a request's type: a JSON true is stored as the role named "true".
  const roles = [
    { name: "security_admin", permissions: [WILDCARD] },
    { name: "true", permissions: ["custom:withdrawals.create"] },
    { name: "peer", permissions: ["wallets:list"] },
  ];
  const users = [
    { id: "boss", email: "boss@example.com", role: "security_admin" },
    { id: "p1", email: "p1@example.com", role: "peer" },
  ];
  const provisioner = {
    dbUser: { id: "prov", role: "provisioner" },
    permissions: ["admin_users:list", "admin_users:show", "admin_users:create", "admin_users:edit", "wallets:list"],
  };
  const save = async (phase: "create" | "edit", role: unknown) => {
    const { adminforth, audited } = fakeAdminforth(config, users, roles);
    const ctx =
      phase === "create"
        ? { record: { email: "new@example.com", role, password: "Takeover123" } }
        : { oldRecord: users[1], updates: { role } };
    const outcome = await runHooks(hooksOf(config, "admin_users", phase, "beforeSave"), {
      ...ctx,
      adminUser: provisioner,
      adminforth,
    });
    return { outcome, audited };
  };

  for (const phase of ["create", "edit"] as const) {
    for (const role of [true, false, 7, ["true"], { pk: true }, { pk: ["true"] }, { label: "x" }]) {
      const { outcome, audited } = await save(phase, role);
      assert.equal(outcome.ok, false, `${phase} with role ${JSON.stringify(role)} passed the ceiling`);
      assert.match(
        outcome.error ?? "",
        /is refused: a role is named by its name, as text\.$/,
        `${phase} ${JSON.stringify(role)}`,
      );
      assert.equal(audited.length, 0);
    }
    // Named as text or as AdminForth's { pk }: the ceiling reads it, and a role within the actor passes.
    for (const role of ["true", { pk: "true", label: "True" }]) {
      const { outcome } = await save(phase, role);
      assert.match(
        outcome.error ?? "",
        /your own role does not hold: custom:withdrawals\.create/,
        `${phase} ${JSON.stringify(role)}`,
      );
    }
    for (const role of ["peer", { pk: "peer" }]) {
      const { outcome } = await save(phase, role);
      assert.equal(outcome.ok, true, `${phase} ${JSON.stringify(role)}: ${outcome.error}`);
    }
  }
});

test("the role-administration floor counts every account and every role, past any page", async () => {
  const config = await liveConfig();
  const grantor = { name: "grantor", permissions: [...ROLE_ADMINISTRATION_KEYS] };
  const boss = { id: "boss", email: "boss@example.com", role: "grantor" };
  const operators = Array.from({ length: 1000 }, (_, at) => ({
    id: `u${at}`,
    email: `u${at}@example.com`,
    role: "operator",
  }));
  const operator = { name: "operator", permissions: ["wallets:list"] };

  // The only administrator sorts after a page of accounts, then its role after a page of roles.
  const manyAccounts = pagedAdminforth(config, [...operators, boss], [operator, grantor]).adminforth;
  assert.equal(await roleAdministratorsAfter(accountsViewOf(manyAccounts as never)), 1);
  const manyRoles = pagedAdminforth(config, [boss], [...fillers(1000, []), operator, grantor]).adminforth;
  assert.equal(await roleAdministratorsAfter(accountsViewOf(manyRoles as never)), 1);
});

// The SQL copy of ROLE_ADMINISTRATION_KEYS is checked in Go (internal/schemarules): the admin
// image has no backend/migrations, so a test here reading it would fail the image build.

test("a gated column cannot be filtered or sorted on either", async () => {
  const config = (await liveConfig()) as unknown as {
    resources: {
      resourceId?: string;
      table?: string;
      hooks?: Record<string, { beforeDatasourceRequest?: unknown }>;
    }[];
  };

  const guardsOf = (resourceId: string, phase: string) => {
    const resource = config.resources.find((candidate) => (candidate.resourceId ?? candidate.table) === resourceId);
    assert.ok(resource, `${resourceId} is not registered`);
    const hooks = resource.hooks?.[phase]?.beforeDatasourceRequest;
    return (Array.isArray(hooks) ? hooks : [hooks]).filter(
      (entry): entry is (ctx: never) => Promise<{ ok: boolean; error?: string }> => typeof entry === "function",
    );
  };

  const run = async (resourceId: string, phase: string, query: unknown, adminUser: unknown) => {
    for (const guard of guardsOf(resourceId, phase)) {
      const outcome = await guard({ query, adminUser, filtersTools: {}, adminforth: {} } as never);
      if (outcome && outcome.ok === false) return outcome;
    }
    return { ok: true as const };
  };

  const key = fieldKey("withdrawals", "destination_address");
  for (const phase of ["list", "show"]) {
    const refused = await run(
      "withdrawals",
      phase,
      { filters: [{ field: "destination_address", operator: "eq", value: "TR7NHq" }] },
      session([]),
    );
    assert.equal(refused.ok, false, `${phase} accepted a filter on a withheld column`);
    assert.match(refused.error ?? "", /may not filter or sort by destination_address/);

    assert.equal(
      (await run("withdrawals", phase, { sort: [{ field: "destination_address", direction: "asc" }] }, session([]))).ok,
      false,
      `${phase} accepted a sort on a withheld column`,
    );
    assert.equal(
      (
        await run(
          "withdrawals",
          phase,
          { filters: { operator: "and", subFilters: [{ field: "destination_address", operator: "eq", value: "x" }] } },
          session([]),
        )
      ).ok,
      false,
      `${phase} accepted a nested filter on a withheld column`,
    );

    // Holders pass: a guard that refused everybody would satisfy the assertions above.
    assert.equal(
      (
        await run(
          "withdrawals",
          phase,
          { filters: [{ field: "destination_address", operator: "eq", value: "x" }] },
          session([key]),
        )
      ).ok,
      true,
      `${phase} refused the column's own holder`,
    );
    assert.equal(
      (
        await run(
          "withdrawals",
          phase,
          { filters: [{ field: "destination_address", operator: "eq", value: "x" }] },
          session([WILDCARD]),
        )
      ).ok,
      true,
      `${phase} refused the wildcard`,
    );
    assert.equal(
      (
        await run(
          "withdrawals",
          phase,
          { filters: [{ field: "status", operator: "eq", value: "queued" }] },
          session([]),
        )
      ).ok,
      true,
      `${phase} blocked a filter on an ungated column`,
    );
  }

  // The resource's own hook must survive beside the guard: wallet_transactions' network fence is load-bearing.
  const resourcesWithFields = [...new Set(SENSITIVE_FIELDS.map((field) => field.resourceId))];
  assert.equal(resourcesWithFields.length, 7);
  for (const resourceId of resourcesWithFields) {
    assert.ok(guardsOf(resourceId, "list").length >= 1, `${resourceId} list has no query guard`);
    assert.ok(guardsOf(resourceId, "show").length >= 1, `${resourceId} show has no query guard`);
  }
  // The bounds, the network fence, the query guard.
  assert.equal(
    guardsOf("wallet_transactions", "list").length,
    3,
    "installing the guards replaced wallet_transactions' network fence instead of joining it",
  );
});

// From each column's own gate, not the key list: a column gated by another column's key is found too.
test("every column a session may not read can be neither filtered nor sorted on, in a list, a show or a dropdown", async () => {
  type Column = {
    name?: string;
    backendOnly?: unknown;
    foreignResource?: { resourceId?: string; hooks?: { dropdownList?: { beforeDatasourceRequest?: unknown } } };
  };
  type Guard = (ctx: never) => Promise<{ ok: boolean; error?: string }>;
  const config = (await liveConfig()) as unknown as {
    resources: {
      resourceId?: string;
      table?: string;
      columns?: Column[];
      hooks?: Record<string, { beforeDatasourceRequest?: unknown }>;
    }[];
  };
  const guards = (hooks: unknown) =>
    (Array.isArray(hooks) ? hooks : [hooks]).filter((entry): entry is Guard => typeof entry === "function");
  // The query guard is appended after a resource's own hooks (a network fence needs a live request).
  const run = async (hooks: unknown, query: unknown, last = false) => {
    for (const guard of last ? guards(hooks).slice(-1) : guards(hooks)) {
      const outcome = await guard({ query, adminUser: session([]), filtersTools: {}, adminforth: {} } as never);
      if (outcome && outcome.ok === false) return outcome;
    }
    return { ok: true as const };
  };
  const idOf = (resource: (typeof config.resources)[number]) => resource.resourceId ?? resource.table;
  const withheld = new Map<string, string[]>();
  for (const resource of config.resources) {
    const names = (resource.columns ?? [])
      .filter(
        (column) =>
          column.backendOnly === true ||
          (typeof column.backendOnly === "function" && column.backendOnly({ adminUser: session([]) }) === true),
      )
      .map((column) => String(column.name));
    if (names.length > 0) withheld.set(String(idOf(resource)), names);
  }

  let aliases = 0;
  for (const resource of config.resources) {
    for (const column of withheld.get(String(idOf(resource))) ?? []) {
      const registered = [...SENSITIVE_FIELDS, ...SERVER_ONLY_FIELDS].some(
        (field) => field.resourceId === idOf(resource) && field.column === column,
      );
      if (!registered) aliases += 1;
      for (const phase of ["list", "show"]) {
        for (const query of [
          { filters: [{ field: column, operator: "eq", value: "x" }] },
          { sort: [{ field: column, direction: "desc" }] },
        ]) {
          const outcome = await run(resource.hooks?.[phase]?.beforeDatasourceRequest, query, true);
          assert.equal(outcome.ok, false, `${idOf(resource)} ${phase} accepted ${JSON.stringify(query)}`);
          assert.match(outcome.error ?? "", new RegExp(`may not filter or sort by ${column}`));
        }
      }
    }
    for (const column of resource.columns ?? []) {
      for (const target of withheld.get(String(column.foreignResource?.resourceId)) ?? []) {
        const query = {
          filters: [{ field: target, operator: "like", value: "%" }],
          sort: [{ field: target, direction: "asc" }],
        };
        assert.equal((await run(column.foreignResource?.hooks?.dropdownList?.beforeDatasourceRequest, query)).ok, true);
        assert.deepEqual(
          query,
          { filters: [], sort: [] },
          `${idOf(resource)}.${column.name}'s dropdown kept ${target}`,
        );
      }
    }
  }
  // Outside the key list, under the audit log's key: three actor columns and an audit row's source (IP, user agent, request).
  assert.equal(aliases, 6, "a column gated by another column's key was added or removed");
});

test("a read past a bound is refused, naming the bound; the console's own largest reads fit", async () => {
  const uuids = Array.from({ length: 200 }, (_, at) => `00000000-0000-4000-8000-${String(at).padStart(12, "0")}`);
  const fits = [
    // The audit log's roles, a Cases page's payouts by id, and AdminForth's own counts (no limit).
    { limit: 500, filters: [] },
    { limit: 200, filters: [{ field: "id", operator: "in", value: uuids }] },
    { limit: null, filters: { operator: "or", subFilters: [{ field: "id", operator: "eq", value: "a" }] } },
    // Each bound itself.
    { limit: READ_BOUNDS.rows, filters: [{ field: "id", operator: "nin", value: Array(READ_BOUNDS.values).fill(1) }] },
    { limit: 1, filters: [{ field: "note", operator: "ilike", value: "x".repeat(READ_BOUNDS.characters) }] },
  ];
  for (const query of fits) assert.deepEqual(await readBoundsGuard({ query }), { ok: true }, JSON.stringify(query));

  const rows = `at most ${READ_BOUNDS.rows} rows`;
  const values = `at most ${READ_BOUNDS.values} values and ${READ_BOUNDS.characters} characters`;
  const refused: [unknown, string][] = [
    [{ limit: 1_000_000, filters: [] }, rows],
    [{ limit: READ_BOUNDS.rows + 1 }, rows],
    [{ limit: 10, filters: [{ field: "id", operator: "in", value: Array(25_000).fill("a") }] }, values],
    // Spread over nested groups and single values, not one list.
    [
      {
        limit: 10,
        filters: [
          {
            operator: "or",
            subFilters: Array.from({ length: READ_BOUNDS.values + 1 }, () => ({
              field: "id",
              operator: "eq",
              value: 1,
            })),
          },
        ],
      },
      values,
    ],
    [
      { limit: 10, filters: { field: "note", operator: "like", value: "x".repeat(READ_BOUNDS.characters + 1) } },
      values,
    ],
    [{ limit: 10, search: "x".repeat(READ_BOUNDS.characters + 1) }, values],
  ];
  for (const [query, bound] of refused) {
    const outcome = await readBoundsGuard({ query });
    assert.equal(outcome.ok, false, JSON.stringify(query).slice(0, 120));
    assert.ok(outcome.error?.includes(bound), String(outcome.error));
  }
});

test("every resource's list and show reads and every foreign-key dropdown check the bounds first, before any fence", async () => {
  type Hooked = { hooks?: Record<string, { beforeDatasourceRequest?: unknown }> };
  const config = (await liveConfig()) as unknown as {
    resources: (Hooked & {
      resourceId?: string;
      columns?: {
        name?: string;
        foreignResource?: { hooks?: { dropdownList?: { beforeDatasourceRequest?: unknown } } };
      }[];
    })[];
  };
  const first = (hooks: unknown) => (Array.isArray(hooks) ? hooks[0] : hooks);
  let dropdowns = 0;
  for (const resource of config.resources) {
    for (const phase of ["list", "show"]) {
      assert.equal(
        first(resource.hooks?.[phase]?.beforeDatasourceRequest),
        readBoundsGuard,
        `${resource.resourceId} ${phase}`,
      );
    }
    for (const column of resource.columns ?? []) {
      if (!column.foreignResource) continue;
      dropdowns += 1;
      assert.equal(
        first(column.foreignResource.hooks?.dropdownList?.beforeDatasourceRequest),
        readBoundsGuard,
        `${resource.resourceId}.${column.name}'s dropdown`,
      );
    }
  }
  assert.ok(dropdowns > 0, "no foreign key was checked");
});

test("amplification is what the actor would be granting beyond itself", () => {
  const held = (keys: string[]) => new Set(keys);

  assert.deepEqual(amplification(held(["a", "b"]), ["a"]), []);
  assert.deepEqual(amplification(held(["a", "b"]), ["a", "b"]), []);
  assert.deepEqual(amplification(held(["a"]), []), []);

  assert.deepEqual(amplification(held(["a"]), ["b", "c", "b"]), ["b", "c"]);

  assert.deepEqual(amplification(held([WILDCARD]), ["anything", WILDCARD]), []);
  assert.deepEqual(amplification(held(["a"]), [WILDCARD]), [WILDCARD]);
  assert.deepEqual(amplification(held([]), ["a"]), ["a"]);
  assert.deepEqual(amplification(held([]), []), []);
});

test("the foreign-key dropdown cannot be filtered or sorted on a withheld column", async () => {
  const config = (await liveConfig()) as unknown as {
    resources: {
      resourceId?: string;
      table?: string;
      columns?: {
        name?: string;
        foreignResource?: {
          resourceId?: string;
          polymorphicResources?: { resourceId?: string | null }[];
          hooks?: { dropdownList?: { beforeDatasourceRequest?: unknown } };
        };
      }[];
    }[];
  };

  const dropdownGuards = (column: {
    foreignResource?: { hooks?: { dropdownList?: { beforeDatasourceRequest?: unknown } } };
  }) => {
    const hooks = column.foreignResource?.hooks?.dropdownList?.beforeDatasourceRequest;
    return (Array.isArray(hooks) ? hooks : [hooks]).filter(
      (entry): entry is (ctx: never) => Promise<{ ok: boolean; error?: string }> => typeof entry === "function",
    );
  };

  const run = async (column: Parameters<typeof dropdownGuards>[0], query: unknown, adminUser: unknown) => {
    for (const guard of dropdownGuards(column)) {
      const outcome = await guard({ query, adminUser, filtersTools: {}, adminforth: {} } as never);
      if (outcome && outcome.ok === false) return outcome;
    }
    return { ok: true as const };
  };

  const targetsOf = (
    foreign: NonNullable<NonNullable<(typeof config.resources)[number]["columns"]>[number]["foreignResource"]>,
  ) =>
    foreign.resourceId
      ? [foreign.resourceId]
      : (foreign.polymorphicResources ?? [])
          .map((option) => option?.resourceId)
          .filter((value): value is string => typeof value === "string");

  let exercised = 0;
  for (const resource of config.resources) {
    for (const column of resource.columns ?? []) {
      if (!column.foreignResource) continue;
      const sensitive = targetsOf(column.foreignResource).flatMap((target) =>
        SENSITIVE_FIELDS.filter((field) => field.resourceId === target),
      );
      if (sensitive.length === 0) continue;

      const where = `${resource.resourceId ?? resource.table}.${column.name}`;
      assert.ok(
        dropdownGuards(column).length > 0,
        `${where} is a foreign key into a resource with withheld columns and carries no dropdown guard`,
      );

      for (const field of sensitive) {
        const key = fieldKey(field.resourceId, field.column);

        // Stripped, not refused: this endpoint hangs instead of delivering a refusal.
        const legitimate = { field: "tx_hash", operator: "like", value: "9820" };
        const query = {
          filters: [{ ...legitimate }, { field: field.column, operator: "like", value: "T%" }],
          sort: [{ field: field.column, direction: "asc" }],
        };
        const stripped = await run(column, query, session([]));
        assert.equal(stripped.ok, true, `${where} refused instead of stripping, which hangs the request`);
        assert.deepEqual(
          query.filters,
          [legitimate],
          `${where} did not strip the filter naming ${field.column} (or dropped a legitimate one with it)`,
        );
        assert.deepEqual(query.sort, [], `${where} did not strip the sort naming ${field.column}`);

        // Holders keep the query untouched, so the dropdown still works for them.
        const held = {
          filters: [{ ...legitimate }, { field: field.column, operator: "like", value: "T%" }],
          sort: [{ field: field.column, direction: "asc" }],
        };
        const untouched = await run(column, held, session([key]));
        assert.equal(untouched.ok, true, `${where} refused ${field.column} to a session holding ${key}`);
        assert.deepEqual(
          held.sort,
          [{ field: field.column, direction: "asc" }],
          `${where} stripped ${field.column} from a session that holds ${key}`,
        );
        assert.equal(held.filters.length, 2, `${where} stripped a filter a key holder may use`);
        exercised++;
      }
    }
  }

  // A guard nothing reaches passes silently; this is the anti-vacuity fence.
  assert.ok(exercised > 0, "no foreign key into a resource with withheld columns was exercised");
});

test("a role cannot be given permissions the actor does not hold", async () => {
  // Otherwise admin_roles:edit could raise the actor's own role instead of the account.
  const adminforth = { config: await liveConfig() } as never;

  const modest = session(["wallets:list", "wallets:show"]);
  const seizing = validateGrants(adminforth, ["wallets:list", "admin_roles:edit", "admin_users:edit"], modest);
  assert.equal(seizing.ok, false, "a role was granted keys the actor does not hold");
  assert.match((seizing as { error: string }).error, /permissions your own role does not hold/);
  assert.match((seizing as { error: string }).error, /admin_roles:edit/);

  const within = validateGrants(adminforth, ["wallets:list"], modest);
  assert.equal(within.ok, true, "an actor could not grant a permission it holds");

  const wildcardHolder = validateGrants(adminforth, ["admin_roles:edit", "admin_users:edit"], session([WILDCARD]));
  assert.equal(wildcardHolder.ok, true, "a `*` holder was refused by its own ceiling");

  assert.equal(validateGrants(adminforth, ["wallets:list"]).ok, true);
});
