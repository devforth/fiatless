import test from "node:test";
import assert from "node:assert/strict";
import { readFile, readdir } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";

import {
  DOORS,
  RESOURCE_ACTIONS,
  SENSITIVE_FIELDS,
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
  resourceKey,
  roleSummary,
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
  amplification,
  refuseIfLastAdministrator,
  roleAdministratorsAfter,
} from "./lockout.js";
import { validateGrants } from "./resources/admin_roles.js";
import * as frontend from "./custom/can.js";

const here = path.dirname(fileURLToPath(import.meta.url));

/** The live configuration, which is what the console actually enforces. */
async function liveConfig() {
  const { admin } = await import("./index.js");
  return (admin as unknown as { config: never }).config;
}

const session = (permissions: string[]) => ({
  dbUser: { id: "u1", email: "ops@example.com", role: "operator" },
  permissions,
});

/* ------------------------------------------------------------------ *
 * Resolution
 * ------------------------------------------------------------------ */

test("a session resolves to exactly the keys it carries, and nothing else", () => {
  assert.equal(sessionCan(session(["wallets:list"]), "wallets:list"), true);
  assert.equal(sessionCan(session(["wallets:list"]), "wallets:show"), false);
  // The old model's shape: a role name on dbUser grants nothing by itself.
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
  // A list with junk in it keeps the strings and drops the rest.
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

/**
 * The console's Vue bundle cannot import the module above it, so custom/can.ts
 * restates the lookup. This is the pin that keeps the restatement honest: the
 * two are asked the same questions and must answer identically.
 */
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
      `custom/can.ts disagrees on ${key} for ${JSON.stringify(subject)}`,
    );
  }
  assert.equal(frontend.WILDCARD, WILDCARD);
  assert.equal(frontend.canAny(session(["b"]), ["a", "b"]), true);
  assert.equal(frontend.canAny(session(["c"]), ["a", "b"]), false);
  assert.equal(frontend.canAny(session([]), []), false);
});

/* ------------------------------------------------------------------ *
 * The seeded roles: the second, hand-written statement of the policy
 * ------------------------------------------------------------------ */

/**
 * Deliberately NOT derived from seedRoles.ts -- a test that recomputes the
 * table it is checking passes for any table. These two lists were read off the
 * derivation once, reviewed, and written down. If they disagree with the rules
 * in seedRoles.ts, a human decides which is wrong.
 *
 * What a diff here means, concretely: a resource was added and nobody decided
 * whether an observer may read it, or a key was renamed and a seeded role
 * quietly stopped holding a door.
 */
const SEEDED_OBSERVER = [
  "audit_events:filter", "audit_events:list", "audit_events:show",
  "blockchains:filter", "blockchains:list", "blockchains:show",
  "chain_sync_checkpoints:filter", "chain_sync_checkpoints:list", "chain_sync_checkpoints:show",
  "chain_transactions:filter", "chain_transactions:list", "chain_transactions:show",
  "chains:filter", "chains:list", "chains:show",
  "coins:filter", "coins:list", "coins:show",
  "confirmation_policy_heads:filter", "confirmation_policy_heads:list", "confirmation_policy_heads:show",
  "custom:reference.read",
  "deposit_wallets:filter", "deposit_wallets:list", "deposit_wallets:show",
  // No field: key at all. `wallets.address` was briefly here; it is the HD
  // derivation table, so it carries every customer deposit address and was a
  // superset of the key two lines of seedRoles.ts deliberately withhold.
  "outbound_canonical_reorg_cases:filter", "outbound_canonical_reorg_cases:list", "outbound_canonical_reorg_cases:show",
  "outbound_reconciliation_cases:filter", "outbound_reconciliation_cases:list", "outbound_reconciliation_cases:show",
  "page:/overview",
  "page:/rates",
  "tokens:filter", "tokens:list", "tokens:show",
  "wallet_transactions:filter", "wallet_transactions:list", "wallet_transactions:show",
  "wallets:filter", "wallets:list", "wallets:show",
  "withdrawals:filter", "withdrawals:list", "withdrawals:show",
];

const SEEDED_OPERATOR = [
  ...SEEDED_OBSERVER,
  "coins:create",
  "custom:blockchains.configure",
  "custom:rate_sources.configure",
  "custom:sweeps.run",
  "custom:withdrawals.create",
  // The audit trail re-serves every gated value, so its payload columns are
  // gated too -- an observer reads who did what, not what was in it.
  "field:audit_events.after_state",
  "field:audit_events.before_state",
  "field:audit_events.metadata",
  "field:chain_transactions.recipient_address",
  "field:chain_transactions.sender_address",
  "field:deposit_wallets.address",
  "field:wallet_transactions.recipient_address",
  "field:wallet_transactions.sender_address",
  "field:wallets.address",
  "field:withdrawals.destination_address",
  "field:withdrawals.destination_memo",
  "field:withdrawals.destination_tag",
].sort();

test("the seeded roles grant exactly what the matrix says", async () => {
  const seeds = seedRoleGrants(catalogInputFromConfig(await liveConfig()));
  assert.deepEqual(seeds.map((role) => role.name), ["observer", "operator"]);
  assert.deepEqual(seeds[0].permissions, SEEDED_OBSERVER);
  assert.deepEqual(seeds[1].permissions, SEEDED_OPERATOR);
  // 45 since 2026-09-16: page:/overview. An observer SHOULD see the
  // payout-readiness board — it is the read that answers "is money moving",
  // and every figure on it is separately gated by wallets:show anyway.
  assert.equal(SEEDED_OBSERVER.length, 45, "an observer read was added or removed without a decision");
  // 62 since 2026-09-16: SEEDED_OPERATOR spreads SEEDED_OBSERVER, so it
  // inherits page:/overview. An operator sees everything an observer does.
  assert.equal(SEEDED_OPERATOR.length, 62, "an operator grant was added or removed without a decision");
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

test("duties stay separated: neither seeded role administers identity", async () => {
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
  // And the one door the operator is deliberately not given.
  const operator = new Set(seeds[1].permissions);
  assert.equal(can(operator, doorKey("confirmation_policy.configure")), false);
  assert.equal(can(operator, doorKey("withdrawals.create")), true);

  // Observer is strictly smaller than operator, and reads only.
  const observer = new Set(seeds[0].permissions);
  assert.ok([...observer].every((key) => operator.has(key)));
  assert.ok(observer.size < operator.size);
  for (const key of observer) {
    assert.ok(
      !key.endsWith(":create") && !key.endsWith(":edit") && !key.endsWith(":delete"),
      `observer holds the write ${key}`,
    );
  }
  // The point of the field gate: an auditor reads the flow, not the
  // counterparties. The treasury's own address is the one exception, because
  // withholding it leaves the Wallets screen with nothing but timestamps.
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
  assert.equal(SENSITIVE_FIELDS.length, 12);
});

/* ------------------------------------------------------------------ *
 * Exhaustiveness: nothing the console offers is outside the matrix
 * ------------------------------------------------------------------ */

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
        // Off for everybody. No key exists, so the matrix offers no cell.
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

test("every console route is gated by a key the catalog contains", async () => {
  const every = catalogKeys(catalogInputFromConfig(await liveConfig()));
  const files = (await readdir(path.join(here, "api")))
    .filter((name) => name.endsWith(".ts") && !name.endsWith(".test.ts"));
  assert.ok(files.length >= 4, "the api directory did not load");

  let routes = 0;
  for (const file of files) {
    const body = await readFile(path.join(here, "api", file), "utf8");
    for (const match of body.matchAll(/requireAction\(\s*"([^"]+)"/g)) {
      const key = match[1];
      assert.ok(every.has(key), `${file} gates a route with ${key}, which is not in the catalog`);
      routes += 1;
    }
  }
  // Overview operations and the two wallet catalogues reuse existing grants;
  // wallet balance details still require wallets:show inside the list route.
  assert.equal(routes, 26, "a console route was added or removed without a permission decision");
});

test("a resource cannot be registered without gates, and a declared false survives", () => {
  // Annotated, or TypeScript infers `{ delete: boolean }` for the whole
  // allowedActions and the indexed reads below will not compile.
  const gated = withPermissionGates<ResourceShape>([
    { resourceId: "widgets", options: { allowedActions: { delete: false } } },
    { table: "gadgets" },
  ]);
  assert.equal(gated[0].options?.allowedActions?.delete, false);
  for (const action of ["list", "show", "filter", "create", "edit"]) {
    assert.equal(typeof gated[0].options?.allowedActions?.[action], "function", action);
  }
  // resourceId defaults to the table, the way AdminForth defaults it.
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

/* ------------------------------------------------------------------ *
 * The sidebar
 * ------------------------------------------------------------------ */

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
  // A heading over nothing is not rendered; this is the regression that made
  // every role see "Users" and learn it was refused by clicking.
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
    const key = item.resourceId ? resourceKey(item.resourceId, "list") : pageKey(item.path ?? "");
    assert.ok(every.includes(key), `menu entry resolves ${key}, which is not in the catalog`);
    assert.equal(item.visible?.(session([key])), true, key);
    assert.equal(item.visible?.(session(every.filter((other) => other !== key))), false, key);
    entries += 1;
  }
  assert.ok(entries >= 14, `only ${entries} menu entries were checked`);
});

/* ------------------------------------------------------------------ *
 * Sensitive fields
 * ------------------------------------------------------------------ */

test("a sensitive column is withheld from a session without its key, values and all", () => {
  const { backendOnly, showIn } = sensitiveColumn("wallets", "address");
  const key = fieldKey("wallets", "address");
  const holder = { adminUser: session([key]) };
  const stranger = { adminUser: session([]) };

  // backendOnly is the one that matters: it decides whether the value is sent.
  assert.equal(backendOnly(holder), false);
  assert.equal(backendOnly(stranger), true);
  for (const page of ["list", "show", "filter"] as const) {
    assert.equal((showIn[page] as (c: unknown) => boolean)(holder), true, page);
    assert.equal((showIn[page] as (c: unknown) => boolean)(stranger), false, page);
  }
  // A page the column was already off is still off for everybody -- gating a
  // column must never widen where it appears.
  const narrowed = sensitiveColumn("chain_transactions", "sender_address", { list: false });
  const senderHolder = { adminUser: session([fieldKey("chain_transactions", "sender_address")]) };
  assert.equal(narrowed.showIn.list, false);
  assert.equal((narrowed.showIn.show as (c: unknown) => boolean)(senderHolder), true);
  assert.equal((narrowed.showIn.show as (c: unknown) => boolean)(stranger), false);
  // ...and the key of a DIFFERENT sensitive column does not open this one.
  assert.equal((narrowed.showIn.show as (c: unknown) => boolean)(holder), false);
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
    // A declared sensitive field whose column forgot the gate is the silent
    // failure this catches: the matrix offers the tick, the value ships anyway.
    assert.equal(
      typeof column.backendOnly,
      "function",
      `${field.resourceId}.${field.column} is declared sensitive but is not gated`,
    );
  }
});

/* ------------------------------------------------------------------ *
 * The catalog
 * ------------------------------------------------------------------ */

test("the catalog covers every registered resource and reads in sidebar order", async () => {
  const sections = catalogOf(catalogInputFromConfig(await liveConfig()));
  const titles = sections.map((section) => section.title);
  assert.deepEqual(titles, ["Ledger", "Operations", "System", "Other", "Pages", "Doors", "Sensitive fields"]);

  const config = (await liveConfig()) as unknown as { resources: { resourceId?: string; table?: string }[] };
  const covered = new Set(
    sections.flatMap((section) => (section.actions.length > 1 ? section.subjects.map((s) => s.id) : [])),
  );
  for (const resource of config.resources) {
    const id = resource.resourceId ?? resource.table ?? "";
    assert.ok(covered.has(id), `${id} is registered but absent from the permission matrix`);
  }

  // Every cell that exists names a key; every subject has at least one.
  for (const section of sections) {
    assert.ok(section.subjects.length > 0, `${section.title} is empty`);
    for (const subject of section.subjects) {
      const cells = Object.values(subject.cells).filter(Boolean);
      assert.ok(cells.length > 0, `${section.title}/${subject.id} grants nothing`);
      for (const cell of cells) {
        assert.match(cell!.key, /^[a-z_]+[a-z_.\/:0-9-]*$/, cell!.key);
        assert.ok(["normal", "high"], cell!.risk);
      }
    }
  }

  // 75 since 2026-09-16: page:/overview, the payout-readiness landing page.
  assert.equal(catalogKeys(catalogInputFromConfig(await liveConfig())).size, 75,
    "the permission vocabulary changed size without a decision");
});

test("every door in the vocabulary is a key, and the risky ones are marked", async () => {
  const sections = catalogOf(catalogInputFromConfig(await liveConfig()));
  const doors = sections.find((section) => section.title === "Doors");
  assert.ok(doors);
  assert.deepEqual(doors.subjects.map((subject) => subject.id), DOORS.map((door) => door.door));
  for (const subject of doors.subjects) {
    assert.equal(subject.cells.access?.key, doorKey(subject.id));
    assert.ok(subject.description, `${subject.id} has no description for the matrix`);
  }
  // Money and finality are marked; the read-only feed is not.
  const risk = (door: string) =>
    doors.subjects.find((subject) => subject.id === door)?.cells.access?.risk;
  assert.equal(risk("withdrawals.create"), "high");
  assert.equal(risk("confirmation_policy.configure"), "high");
  assert.equal(risk("sweeps.run"), "high");
  assert.equal(risk("reference.read"), "normal");
});

test("custom resource renderers retain resource grants without adding page grants", () => {
  const input = catalogInputFromConfig({
    resources: [{ resourceId: "wallets", table: "wallets" }],
    customization: { customPages: [
      { path: "/resource/wallets" },
      { path: "/resource/wallets/show/:id" },
      { path: "/overview" },
    ] },
  });
  assert.deepEqual(input.pages, [{ path: "/overview", label: "/overview" }]);
  const keys = catalogKeys(input);
  assert.ok(keys.has("wallets:list"));
  assert.ok(!keys.has("page:/resource/wallets"));
});

test("a role's list-page summary names the wildcard instead of counting it", () => {
  assert.equal(roleSummary({ permissions: [WILDCARD] }, 74), "Full access");
  assert.equal(roleSummary({ permissions: [] }, 74), "No permissions");
  assert.equal(roleSummary({ permissions: ["a", "b"] }, 74), "2 of 74");
  assert.equal(roleSummary(null, 74), "No permissions");
});

/* ------------------------------------------------------------------ *
 * What the roles resource refuses
 * ------------------------------------------------------------------ */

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

/* ------------------------------------------------------------------ *
 * Self-lockout
 * ------------------------------------------------------------------ */

const view = (
  users: { id: string; role?: unknown }[],
  roles: { name: string; permissions?: unknown }[],
) => ({ users: async () => users, roles: async () => roles });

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

  // Editing the administering role down to nothing.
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
  assert.match(refused!.error, new RegExp(ROLE_ADMINISTRATION_KEY.replace(":", ":")));

  // Keeping the key is fine, even while removing everything else.
  assert.equal(
    await refuseIfLastAdministrator(
      accounts,
      { role: { name: "security_admin", permissions: [...ROLE_ADMINISTRATION_KEYS] } },
      "Saving role",
    ),
    null,
  );

  // Moving the only administrator to another role, and deleting them.
  assert.equal(await roleAdministratorsAfter(accounts, { user: { id: "boss", role: "operator" } }), 0);
  assert.equal(await roleAdministratorsAfter(accounts, { user: { id: "boss", role: null } }), 0);
  // Moving somebody who was not an administrator changes nothing.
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
  // An account whose role has no row holds nothing.
  assert.equal(await roleAdministratorsAfter(view([{ id: "x", role: "ghost" }], [])), 0);
  assert.equal(await roleAdministratorsAfter(view([{ id: "x" }], [])), 0);
});

/* ------------------------------------------------------------------ *
 * The seams themselves, invoked. Everything above tests the functions;
 * these test that the console is actually wired to them -- which is the
 * half that was missing when three real holes got through a green suite.
 * ------------------------------------------------------------------ */

/** The hooks of a registered resource, however AdminForth normalised them. */
function hooksOf(config: unknown, resourceId: string, action: string, phase: string) {
  const resource = (config as { resources: { resourceId?: string; table?: string; hooks?: never }[] })
    .resources.find((candidate) => (candidate.resourceId ?? candidate.table) === resourceId);
  assert.ok(resource, `${resourceId} is not registered`);
  const hook = ((resource.hooks ?? {}) as Record<string, Record<string, unknown>>)[action]?.[phase];
  const list = (Array.isArray(hook) ? hook : [hook]).filter(
    (entry): entry is (ctx: never) => Promise<{ ok: boolean; error?: string }> =>
      typeof entry === "function",
  );
  assert.ok(list.length > 0, `${resourceId}.${action}.${phase} has no hook`);
  return list;
}

/** An adminforth whose two identity tables and audit sink are in memory. */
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
      get: async (filter: { value?: unknown }[]) =>
        roles.find((role) => role.name === filter?.[0]?.value) ?? null,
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
async function runHooks(
  hooks: ((ctx: never) => Promise<{ ok: boolean; error?: string }>)[],
  ctx: unknown,
) {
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
  // Every arm that must resolve to nothing, because this is the one place a
  // bypass would be invisible: a version of this hook attaching ["*"] to every
  // session passed the entire suite before this test existed.
  for (const role of ["empty", "broken", "deleted_role", "", undefined, null, 7, {}]) {
    assert.deepEqual((await resolve(role)).permissions, [], JSON.stringify(role));
  }
  // It resolves, it does not judge: an account that may do nothing still logs in.
  assert.equal((await resolve("empty")).allowed, true);
  assert.equal((await resolve("deleted_role")).allowed, true);
  // And with no context there is nothing to attach, which is also nothing held.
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

    // INVOKED, not type-checked. A gate built with a mistyped resource or
    // column name is still a function, and still returns a boolean -- it just
    // answers about a key nobody holds, so it withholds from everybody, or
    // (with the holder's key) from nobody. Both directions are asserted.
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
  assert.equal(checked, 12, "a sensitive column was added or removed without a decision");
});

test("the identity doors are wired to the lockout and amplification guards", async () => {
  const config = await liveConfig();
  const sole = [{ id: "boss", email: "boss@example.com", role: "security_admin" }];
  const roles = [
    { name: "security_admin", permissions: [WILDCARD] },
    { name: "weak", permissions: ["wallets:list"] },
  ];
  const wildcardSession = { dbUser: { id: "boss", role: "security_admin" }, permissions: [WILDCARD] };

  // admin_users.edit: moving the only administrator to a weaker role.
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

  // admin_users.delete: deleting the only administrator.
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

  // admin_roles.edit: editing the administering role down to nothing.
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

  // The positive half: with a second administrator, each of those is allowed
  // and writes its evidence. Without this the three above would also pass if
  // the doors refused everything.
  {
    const two = [...sole, { id: "deputy", email: "deputy@example.com", role: "grantor" }];
    const withGrantor = [...roles, { name: "grantor", permissions: [...ROLE_ADMINISTRATION_KEYS] }];
    const { adminforth, audited } = fakeAdminforth(config, two, withGrantor);
    const outcome = await runHooks(hooksOf(config, "admin_users", "delete", "beforeSave"), {
      record: { id: "boss", email: "boss@example.com", role: "security_admin" },
      adminUser: wildcardSession,
      adminforth,
    });
    assert.equal(outcome.ok, true, outcome.error);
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
  // A helpdesk session: it may edit accounts, and nothing else.
  const helpdesk = {
    dbUser: { id: "help", role: "helpdesk" },
    permissions: roles[1].permissions,
  };

  // The takeover it must not have: move the boss's account to a role it cannot
  // hold, or edit that account at all (password is writable on edit).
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

  // Creating one is the same move with no old record.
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
    assert.equal(outcome.ok, true, outcome.error);
    assert.equal(audited.length, 1);
  }
});

test("every console route registration carries a gate", async () => {
  // The earlier test asserts every KEY a route names is in the catalog. That
  // only fires in the safe direction: a route with no requireAction at all is
  // invisible to it. This counts the registrations themselves.
  const files = (await readdir(path.join(here, "api")))
    .filter((name) => name.endsWith(".ts") && !name.endsWith(".test.ts"));
  let registrations = 0;
  let gates = 0;
  for (const file of files) {
    const body = await readFile(path.join(here, "api", file), "utf8");
    registrations += [...body.matchAll(/\bapp\.(get|post|put|patch|delete)\s*\(/g)].length;
    gates += [...body.matchAll(/requireAction\(\s*"/g)].length;
    // Bitcoin evidence has one route for two allowlisted record resources.
    // Its gate is selected from that record's resource; the API tests exercise
    // both show grants and reject cross-resource permission substitution.
    if (file === "bitcoinFlow.ts") {
      assert.match(body, /const permission = resourceKey\(resource, "show"\)/);
      assert.match(body, /if \(!sessionCan\(req.adminUser, permission\)\)/);
      gates += 1;
    }
  }
  assert.equal(
    registrations,
    gates,
    `${registrations} console route registration(s) but ${gates} permission gate(s) — a route was added without one`,
  );
  assert.equal(registrations, 27, "a console route was added or removed without a permission decision");
});

/**
 * The SQL side of ROLE_ADMINISTRATION_KEYS is asserted in Go, not here.
 *
 * Migration 19 enforces the last-administrator invariant in a trigger, because
 * the console's built-in bulk delete evaluates every record's hook concurrently
 * and no application-level count can see the other deletes -- so those two keys
 * are the one piece of this vocabulary the schema knows, and the two spellings
 * have to be compared somewhere.
 *
 * It cannot be compared HERE: the admin image copies only api/, custom/,
 * resources/ and the root *.ts files, so `../../backend/migrations` does not
 * exist inside the container that runs `npm test` during the image build. A
 * test that read it would pass on a developer's machine and fail the build --
 * which is exactly what it did. `TestConsoleRoleAdministrationMatchesTheConsolesOwnKeys`
 * in internal/repositories reads both files from the repository, where both
 * exist.
 */

test("a gated column cannot be filtered or sorted on either", async () => {
  // A withheld value is not a withheld answer: `destination_address eq T...`
  // comes back with the row or without it, which is a yes/no oracle over a
  // column the role was not given. AdminForth checks filtered columns against
  // backendOnly on /aggregate and NOT on the list path, so the console checks.
  const config = (await liveConfig()) as unknown as {
    resources: {
      resourceId?: string;
      table?: string;
      hooks?: Record<string, { beforeDatasourceRequest?: unknown }>;
    }[];
  };

  const guardsOf = (resourceId: string, phase: string) => {
    const resource = config.resources.find(
      (candidate) => (candidate.resourceId ?? candidate.table) === resourceId,
    );
    assert.ok(resource, `${resourceId} is not registered`);
    const hooks = resource.hooks?.[phase]?.beforeDatasourceRequest;
    return (Array.isArray(hooks) ? hooks : [hooks]).filter(
      (entry): entry is (ctx: never) => Promise<{ ok: boolean; error?: string }> =>
        typeof entry === "function",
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
    // A session without the key cannot ask about the column...
    const refused = await run(
      "withdrawals",
      phase,
      { filters: [{ field: "destination_address", operator: "eq", value: "TR7NHq" }] },
      session([]),
    );
    assert.equal(refused.ok, false, `${phase} accepted a filter on a withheld column`);
    assert.match(refused.error ?? "", /may not filter or sort by destination_address/);

    // ...nor sort by it, nor hide it inside a nested filter tree.
    assert.equal(
      (await run("withdrawals", phase, { sort: [{ field: "destination_address", direction: "asc" }] }, session([])))
        .ok,
      false,
      `${phase} accepted a sort on a withheld column`,
    );
    assert.equal(
      (await run(
        "withdrawals",
        phase,
        { filters: { operator: "and", subFilters: [{ field: "destination_address", operator: "eq", value: "x" }] } },
        session([]),
      )).ok,
      false,
      `${phase} accepted a nested filter on a withheld column`,
    );

    // The holder may, and so may the wildcard: a guard that refused everybody
    // would pass the three assertions above.
    assert.equal(
      (await run("withdrawals", phase, { filters: [{ field: "destination_address", operator: "eq", value: "x" }] }, session([key]))).ok,
      true,
      `${phase} refused the column's own holder`,
    );
    assert.equal(
      (await run("withdrawals", phase, { filters: [{ field: "destination_address", operator: "eq", value: "x" }] }, session([WILDCARD]))).ok,
      true,
      `${phase} refused the wildcard`,
    );
    // And an ungated column is nobody's business to block.
    assert.equal(
      (await run("withdrawals", phase, { filters: [{ field: "status", operator: "eq", value: "queued" }] }, session([]))).ok,
      true,
      `${phase} blocked a filter on an ungated column`,
    );
  }

  // Every resource with a sensitive column carries the guard, and the hook a
  // resource declared for itself survives beside it: wallet_transactions' own
  // network fence is load bearing.
  const resourcesWithFields = [...new Set(SENSITIVE_FIELDS.map((field) => field.resourceId))];
  assert.equal(resourcesWithFields.length, 6);
  for (const resourceId of resourcesWithFields) {
    assert.ok(guardsOf(resourceId, "list").length >= 1, `${resourceId} list has no query guard`);
    assert.ok(guardsOf(resourceId, "show").length >= 1, `${resourceId} show has no query guard`);
  }
  assert.equal(
    guardsOf("wallet_transactions", "list").length,
    2,
    "installing the query guard replaced wallet_transactions' network fence instead of joining it",
  );
});

test("amplification is what the actor would be granting beyond itself", () => {
  const held = (keys: string[]) => new Set(keys);

  // Nothing beyond what the actor holds.
  assert.deepEqual(amplification(held(["a", "b"]), ["a"]), []);
  assert.deepEqual(amplification(held(["a", "b"]), ["a", "b"]), []);
  assert.deepEqual(amplification(held(["a"]), []), []);

  // Everything else is named, sorted and deduplicated, so the message is stable.
  assert.deepEqual(amplification(held(["a"]), ["b", "c", "b"]), ["b", "c"]);

  // The wildcard, both ways round: holding it amplifies nothing, and handing it
  // out is the largest amplification there is.
  assert.deepEqual(amplification(held([WILDCARD]), ["anything", WILDCARD]), []);
  assert.deepEqual(amplification(held(["a"]), [WILDCARD]), [WILDCARD]);
  // An actor holding nothing may hand out nothing.
  assert.deepEqual(amplification(held([]), ["a"]), ["a"]);
  assert.deepEqual(amplification(held([]), []), []);
});

test("the foreign-key dropdown cannot be filtered or sorted on a withheld column", async () => {
  // The list path refuses this (test above); /get_resource_foreign_data is a
  // SECOND way to the same values and did not, because it never runs the target
  // resource's list hooks. It checks `list` against the SOURCE resource, then
  // applies the caller's filters and sort to the TARGET, offering only
  // `column.foreignResource.hooks.dropdownList` (restApi.js:1667-1678).
  //
  // Not hypothetical: from the seeded observer -- which holds no `field:` grant
  // at all -- 301 requests naming `sender_address` with a `like '<prefix>%'`
  // filter recovered a withheld address a character at a time, and sorting by
  // it returned exactly `ORDER BY sender_address`, verified against the database.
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

  const dropdownGuards = (column: { foreignResource?: { hooks?: { dropdownList?: { beforeDatasourceRequest?: unknown } } } }) => {
    const hooks = column.foreignResource?.hooks?.dropdownList?.beforeDatasourceRequest;
    return (Array.isArray(hooks) ? hooks : [hooks]).filter(
      (entry): entry is (ctx: never) => Promise<{ ok: boolean; error?: string }> =>
        typeof entry === "function",
    );
  };

  const run = async (column: Parameters<typeof dropdownGuards>[0], query: unknown, adminUser: unknown) => {
    for (const guard of dropdownGuards(column)) {
      const outcome = await guard({ query, adminUser, filtersTools: {}, adminforth: {} } as never);
      if (outcome && outcome.ok === false) return outcome;
    }
    return { ok: true as const };
  };

  // EVERY foreign key pointing at a resource that declares a sensitive column
  // must carry the guard -- the point is that one added later is covered too.
  const targetsOf = (foreign: NonNullable<NonNullable<(typeof config.resources)[number]["columns"]>[number]["foreignResource"]>) =>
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

        // STRIPPED, not refused -- and the difference is load bearing. This
        // endpoint cannot deliver a refusal: its hook loop runs inside
        // `new Promise(async (resolve) => ...)` and answers an error by
        // returning from the executor without resolving, so the request hangs
        // until the client gives up. Verified against the running console: the
        // refusing version left the browser waiting and was aborted at 6s.
        // So the offending node is removed and the query proceeds without it.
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

        // With the key, the same query is left exactly as sent -- so the guard
        // is a gate and not a wall, and holders keep a working dropdown.
        const held = {
          filters: [{ ...legitimate }, { field: field.column, operator: "like", value: "T%" }],
          sort: [{ field: field.column, direction: "asc" }],
        };
        const untouched = await run(column, held, session([key]));
        assert.equal(untouched.ok, true, `${where} refused ${field.column} to a session holding ${key}`);
        assert.deepEqual(held.sort, [{ field: field.column, direction: "asc" }],
          `${where} stripped ${field.column} from a session that holds ${key}`);
        assert.equal(held.filters.length, 2, `${where} stripped a filter a key holder may use`);
        exercised++;
      }
    }
  }

  // A guard nothing reaches passes silently; this is the anti-vacuity fence.
  assert.ok(exercised > 0, "no foreign key into a resource with withheld columns was exercised");
});

test("a role cannot be given permissions the actor does not hold", async () => {
  // The account resource already refuses moving somebody INTO a role stronger
  // than the actor's (refuseIfAmplifying, four call sites in adminuser.ts).
  // Without the same ceiling on the role resource that guard is one step of
  // indirection from useless: instead of raising the ACCOUNT, hold
  // `admin_roles:edit` and raise the account's own ROLE. `*` is refused
  // separately, but `*` is only shorthand -- the catalog can be ticked by hand.
  const adminforth = { config: await liveConfig() } as never;

  const modest = session(["wallets:list", "wallets:show"]);
  const seizing = validateGrants(
    adminforth,
    ["wallets:list", "admin_roles:edit", "admin_users:edit"],
    modest,
  );
  assert.equal(seizing.ok, false, "a role was granted keys the actor does not hold");
  assert.match(
    (seizing as { error: string }).error,
    /permissions your own role does not hold/,
  );
  // It names what was seized, so the refusal is actionable.
  assert.match((seizing as { error: string }).error, /admin_roles:edit/);

  // A gate, not a wall: granting a subset of what the actor holds is fine...
  const within = validateGrants(adminforth, ["wallets:list"], modest);
  assert.equal(within.ok, true, "an actor could not grant a permission it holds");

  // ...and a `*` holder amplifies nothing, so the seeded security_admin is
  // unaffected and can still build any role.
  const wildcardHolder = validateGrants(
    adminforth,
    ["admin_roles:edit", "admin_users:edit"],
    session([WILDCARD]),
  );
  assert.equal(wildcardHolder.ok, true, "a `*` holder was refused by its own ceiling");

  // And with no actor the pure validator still works, which is what the
  // existing shape/catalog tests above rely on.
  assert.equal(validateGrants(adminforth, ["wallets:list"]).ok, true);
});
