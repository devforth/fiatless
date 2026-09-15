import assert from "node:assert/strict";
import test from "node:test";

import { withPermissionGates, type ResourceShape } from "../permissions.js";

// The resource is driven the way AdminForth drives it: through its
// allowedActions predicate and its create hook, with the same argument shapes
// (adminforth/dist/index.js createResourceRecord, restApi.js /create_record).
const resource = (await import("./coins.js")).default;
const hook = (resource.hooks as any).create.beforeSave as (params: Record<string, unknown>) => Promise<any>;
const allowedActions = (resource.options as any).allowedActions;

/** The key both halves of the coins Create door are gated on. */
const COIN_CREATE = "coins:create";

/**
 * A session the way the authorize hook hands it to a gate: `permissions` is the
 * flat list of keys every gate reads, and `dbUser.role` is only what the audit
 * row records.
 */
const session = (role: unknown, permissions: string[]) => ({
  pk: "u1",
  username: "ops@example.com",
  dbUser: { id: "u1", email: "ops@example.com", role },
  permissions,
});

/** Holds the create key, and nothing else it does not need. */
const creator = session("operator", [COIN_CREATE]);

function fakeAdminforth(sink: { ok: boolean; error?: string }) {
  const rows: Array<Record<string, unknown>> = [];
  const order: string[] = [];
  const adminforth = {
    resource(id: string) {
      assert.equal(id, "audit_events");
      return {
        async create(row: Record<string, unknown>) {
          order.push("audit");
          if (!sink.ok) return sink;
          rows.push(row);
          return { ok: true };
        },
      };
    },
  };
  return { rows, order, adminforth };
}

test("the coins page offers no edit or delete, and leaves every other action to the central gate", async () => {
  // Off for everybody, which is not a permission question: the console's
  // database role holds SELECT only on coins, so no key exists for these.
  assert.equal(allowedActions.edit, false);
  assert.equal(allowedActions.delete, false);
  // And the resource declares nothing else. withPermissionGates binds every
  // action a resource has not turned off to `<resourceId>:<action>` and
  // REPLACES whatever the resource declared, so a gate written here would be a
  // gate that never runs.
  assert.deepEqual(Object.keys(allowedActions).sort(), ["delete", "edit"]);

  // What that central gate makes of this resource, which is what AdminForth
  // actually calls: Create follows coins:create per session, edit and delete
  // stay off.
  const gates = (withPermissionGates([resource as unknown as ResourceShape])[0].options as any).allowedActions;
  assert.equal(await gates.create({ adminUser: creator }), true);
  // `*` is every key there is: the arm a fresh deployment's first account holds.
  assert.equal(await gates.create({ adminUser: session("security_admin", ["*"]) }), true);
  // Another of the coins keys, no keys at all, and a session that never passed
  // the authorize hook: each one fails closed.
  for (const permissions of [["coins:list"], [], undefined]) {
    assert.equal(
      await gates.create({ adminUser: { dbUser: { id: "u1", role: "observer" }, permissions } }),
      false,
      JSON.stringify(permissions),
    );
  }
  assert.equal(gates.edit, false);
  assert.equal(gates.delete, false);
});

test("the id is the backend's: the console never fills one in", () => {
  const id = (resource.columns as any[]).find((column) => column.primaryKey);
  assert.equal(id.name, "id");
  assert.equal(id.fillOnCreate, undefined);
  assert.equal(id.showIn.create, false);
  const meta = (resource.columns as any[]).find((column) => column.name === "meta");
  assert.equal(meta.showIn.create, true, "a column hidden on create is refused by the create endpoint");
  assert.equal(meta.components.create.file, "@@/RateSources.vue");
});

test("creating a coin: audited first, sent to the backend, AdminForth's own write aborted with the backend's id", async (t) => {
  const priorKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "coins-test-key";
  t.after(() => {
    if (priorKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = priorKey;
  });

  const record = {
    code: " USDx ",
    name: "USD X",
    symbol: "USDX",
    logo_url: "/static/usdx.svg",
    is_active: true,
    meta: { rate_sources: { kraken: "USDXUSD", gemini: "usdxusd" } },
  };
  // Exactly the backend's CreateCoinRequestBody; the code is sent as typed,
  // the backend normalises it.
  const body = {
    code: " USDx ",
    name: "USD X",
    symbol: "USDX",
    logo_url: "/static/usdx.svg",
    is_active: true,
    rate_sources: { kraken: "USDXUSD", gemini: "usdxusd" },
  };
  const created = {
    id: "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11",
    code: "usdx", name: "USD X", symbol: "USDX", logoUrl: "/static/usdx.svg", isActive: true,
  };
  let upstream: { status: number; body: unknown } = { status: 201, body: created };
  let { rows, order, adminforth } = fakeAdminforth({ ok: true });
  const fetchMock = t.mock.method(globalThis, "fetch", async (...[url, options]: Parameters<typeof fetch>) => {
    order.push("fetch");
    assert.equal(new URL(String(url)).pathname, "/api/v1/coins");
    assert.equal(options?.method, "POST");
    assert.equal(new Headers(options?.headers).get("Authorization"), "Bearer coins-test-key");
    assert.deepEqual(JSON.parse(String(options?.body)), body);
    return new Response(JSON.stringify(upstream.body), {
      status: upstream.status,
      headers: { "content-type": "application/json" },
    });
  });
  const invoke = (adminUser: unknown, input: Record<string, unknown> = record) =>
    hook({ record: { ...input }, adminUser, resource, adminforth });

  // The Create button is gated on coins:create centrally; the hook checks the
  // same key again on the request itself, because the button only decides
  // rendering. A session holding another of the coins keys, and one holding
  // nothing, are both refused before the audit row, let alone the backend.
  for (const refused of [session("observer", ["coins:list"]), session("auditor", [])]) {
    const label = JSON.stringify(refused.permissions);
    const outcome = await invoke(refused);
    assert.equal(outcome.ok, false, label);
    assert.equal(outcome.error, `Your role does not hold ${COIN_CREATE}`, label);
  }
  assert.deepEqual(order, [], `${order.join(", ")} happened for a session without ${COIN_CREATE}`);

  // The abort-and-redirect shape createResourceRecord recognises: ok false,
  // error null, redirectToRecordId. The SPA opens the show page for that id.
  assert.deepEqual(await invoke(creator), { ok: false, error: null, redirectToRecordId: created.id });
  assert.deepEqual(order, ["audit", "fetch"], "the backend was asked before the human was named");
  assert.equal(rows.length, 1);
  assert.equal(rows[0].action, "admin_console.coins.create");
  assert.equal(rows[0].actor_id, "ops@example.com");
  assert.equal(rows[0].target_type, "coin");
  assert.equal(rows[0].target_id, "usdx");
  // Every field is registry data; none is redacted and none is dropped.
  assert.deepEqual(rows[0].after_state, body);

  // A form with no rate sources touched carries no meta at all, and "No" is
  // sent as false, not dropped; a code that is blank names no target yet.
  const { meta: _meta, ...withoutMeta } = { ...record, is_active: false };
  void _meta;
  fetchMock.mock.mockImplementationOnce(async (...[, options]: Parameters<typeof fetch>) => {
    assert.deepEqual(JSON.parse(String(options?.body)), { ...body, is_active: false, rate_sources: {} });
    return new Response(JSON.stringify(created), { status: 201 });
  });
  assert.equal((await invoke(creator, withoutMeta)).redirectToRecordId, created.id);
  // A 201 that names no id is not a redirect to nowhere, and an id on any
  // other status is not a creation: only a 201 opens the new coin's page.
  upstream = { status: 201, body: { code: "usdx" } };
  assert.deepEqual(await invoke(creator), { ok: false, error: "Backend answered 201" });
  upstream = { status: 200, body: created };
  assert.deepEqual(await invoke(creator), { ok: false, error: "Backend answered 200" });
  upstream = { status: 201, body: created };
  fetchMock.mock.mockImplementationOnce(async () => new Response(JSON.stringify({ error: "code must be 1-64 lowercase letters, digits, '-' or '_'" }), { status: 400 }));
  assert.deepEqual(await invoke(creator, {}), { ok: false, error: "code must be 1-64 lowercase letters, digits, '-' or '_'" });
  assert.equal(rows[rows.length - 1].target_id, "unspecified");

  // A refusal reaches the form with the backend's own words; no id, no redirect.
  upstream = { status: 409, body: { error: 'coin "usdx" already exists', request_id: "r" } };
  assert.deepEqual(await invoke(creator), { ok: false, error: 'coin "usdx" already exists' });
  upstream = {
    status: 400,
    body: { error: "rate_sources.kraken: expected an uppercase Kraken pair ending in USD, e.g. XXBTZUSD", request_id: "r" },
  };
  assert.deepEqual(await invoke(creator), {
    ok: false,
    error: "rate_sources.kraken: expected an uppercase Kraken pair ending in USD, e.g. XXBTZUSD",
  });
  // An answer with no message still surfaces the status rather than a redirect.
  upstream = { status: 502, body: "bad gateway" };
  assert.deepEqual(await invoke(creator), { ok: false, error: "Backend answered 502" });

  // Evidence that cannot be written stops the change: the backend is never asked.
  ({ rows, order, adminforth } = fakeAdminforth({ ok: false, error: "audit_events is unavailable" }));
  const before = fetchMock.mock.callCount();
  const refused = await invoke(creator);
  assert.equal(refused.ok, false);
  assert.equal(refused.error, "Could not record console audit evidence: audit_events is unavailable");
  assert.equal(refused.redirectToRecordId, undefined);
  assert.equal(fetchMock.mock.callCount(), before, "an unrecorded change reached the backend");

  // The backend cannot be reached, or the console has no credential for it.
  ({ rows, order, adminforth } = fakeAdminforth({ ok: true }));
  fetchMock.mock.mockImplementation(async () => {
    throw new TypeError("fetch failed");
  });
  assert.deepEqual(await invoke(creator), { ok: false, error: "Could not reach backend" });
  delete process.env.FIATLESS_API_KEY;
  const unreachable = fetchMock.mock.callCount();
  assert.deepEqual(await invoke(creator), { ok: false, error: "Backend API credential is not configured" });
  assert.equal(fetchMock.mock.callCount(), unreachable, "a call went out without a credential");
});
