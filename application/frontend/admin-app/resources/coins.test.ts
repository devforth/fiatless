import assert from "node:assert/strict";
import test from "node:test";

import { withPermissionGates, type ResourceShape } from "../permissions.js";

const resource = (await import("./coins.js")).default;
const hook = (resource.hooks as any).create.beforeSave as (params: Record<string, unknown>) => Promise<any>;
const allowedActions = (resource.options as any).allowedActions;

const COIN_CREATE = "coins:create";

const session = (role: unknown, permissions: string[]) => ({
  pk: "u1",
  username: "ops@example.com",
  dbUser: { id: "u1", email: "ops@example.com", role },
  permissions,
});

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
  assert.equal(allowedActions.edit, false);
  assert.equal(allowedActions.delete, false);
  // Any other gate declared here would never run: withPermissionGates replaces it.
  assert.deepEqual(Object.keys(allowedActions).sort(), ["delete", "edit"]);

  const gates = (withPermissionGates([resource as unknown as ResourceShape])[0].options as any).allowedActions;
  assert.equal(await gates.create({ adminUser: creator }), true);
  assert.equal(await gates.create({ adminUser: session("security_admin", ["*"]) }), true);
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

function withMode(t: { after(fn: () => void): void }, mode: string) {
  const prior = process.env.MODE;
  process.env.MODE = mode;
  t.after(() => {
    if (prior === undefined) delete process.env.MODE;
    else process.env.MODE = prior;
  });
}

test("creating a coin: audited first, sent to the backend, AdminForth's own write aborted with the backend's id", async (t) => {
  withMode(t, "testnet");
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
  // is_active is not the API's: a coin is quoted when it has rate sources.
  // The code goes as typed; the backend normalises it.
  const body = {
    code: " USDx ",
    name: "USD X",
    symbol: "USDX",
    logo_url: "/static/usdx.svg",
    rate_sources: { kraken: "USDXUSD", gemini: "usdxusd" },
  };
  const created = {
    id: "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11",
    code: "usdx", name: "USD X", symbol: "USDX", logo_url: "/static/usdx.svg",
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

  // The hook re-checks coins:create: the gate on the button only decides rendering.
  for (const refused of [session("observer", ["coins:list"]), session("auditor", [])]) {
    const label = JSON.stringify(refused.permissions);
    const outcome = await invoke(refused);
    assert.equal(outcome.ok, false, label);
    assert.equal(outcome.error, `Your role does not hold ${COIN_CREATE}`, label);
  }
  assert.deepEqual(order, [], `${order.join(", ")} happened for a session without ${COIN_CREATE}`);

  // AdminForth's abort-and-redirect shape: ok false, error null, redirectToRecordId.
  assert.deepEqual(await invoke(creator), { ok: false, error: null, redirectToRecordId: created.id });
  assert.deepEqual(order, ["audit", "fetch"], "the backend was asked before the human was named");
  assert.equal(rows.length, 1);
  assert.equal(rows[0].action, "admin_console.coins.create");
  assert.equal(rows[0].actor_id, "ops@example.com");
  assert.equal(rows[0].target_type, "coin");
  assert.equal(rows[0].target_id, "usdx");
  assert.deepEqual(rows[0].after_state, body);

  const { meta: _meta, ...withoutMeta } = { ...record, is_active: false };
  void _meta;
  fetchMock.mock.mockImplementationOnce(async (...[, options]: Parameters<typeof fetch>) => {
    assert.deepEqual(JSON.parse(String(options?.body)), { ...body, rate_sources: {} });
    return new Response(JSON.stringify(created), { status: 201 });
  });
  assert.equal((await invoke(creator, withoutMeta)).redirectToRecordId, created.id);
  upstream = { status: 201, body: { code: "usdx" } };
  assert.deepEqual(await invoke(creator), { ok: false, error: "The request failed with status 201" });
  upstream = { status: 200, body: created };
  assert.deepEqual(await invoke(creator), { ok: false, error: "The request failed with status 200" });
  upstream = { status: 201, body: created };
  fetchMock.mock.mockImplementationOnce(async () => new Response(JSON.stringify({
    error: { code: "invalid_request", message: "code must be 1-64 lowercase letters, digits, '-' or '_'" }, request_id: "r",
  }), { status: 400 }));
  assert.deepEqual(await invoke(creator, {}), { ok: false, error: "code must be 1-64 lowercase letters, digits, '-' or '_' (invalid_request)" });
  assert.equal(rows[rows.length - 1].target_id, "unspecified");

  upstream = { status: 409, body: { error: { code: "resource_conflict", message: 'coin "usdx" already exists' }, request_id: "r" } };
  assert.deepEqual(await invoke(creator), { ok: false, error: 'coin "usdx" already exists (resource_conflict)' });
  upstream = {
    status: 400,
    body: { error: { code: "invalid_request", message: "rate_sources.kraken: expected an uppercase Kraken pair ending in USD, e.g. XXBTZUSD" }, request_id: "r" },
  };
  assert.deepEqual(await invoke(creator), {
    ok: false,
    error: "rate_sources.kraken: expected an uppercase Kraken pair ending in USD, e.g. XXBTZUSD (invalid_request)",
  });
  upstream = { status: 502, body: "bad gateway" };
  assert.deepEqual(await invoke(creator), { ok: false, error: "The request failed with status 502" });

  // Round 30 F11's class: a value the backend refuses never reaches the append-only trail first.
  const kept = rows.length;
  const nested = await invoke(creator, { ...record, meta: { rate_sources: { kraken: { pair: "USDXUSD", key: "SENTINEL" } } } });
  assert.deepEqual(nested, { ok: false, error: "Each price source names its provider's instrument as text." });
  assert.equal(rows.length, kept, "a mapping the backend refuses was audited");

  ({ rows, order, adminforth } = fakeAdminforth({ ok: false, error: "audit_events is unavailable" }));
  const before = fetchMock.mock.callCount();
  const refused = await invoke(creator);
  assert.equal(refused.ok, false);
  assert.equal(refused.error, "This change could not be recorded, so it was not made. Try again.");
  assert.equal(refused.redirectToRecordId, undefined);
  assert.equal(fetchMock.mock.callCount(), before, "an unrecorded change reached the backend");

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

test("on mainnet, whose backend mounts no coin route, creating one is refused before the audit row or the call, naming the CLI", async (t) => {
  withMode(t, "mainnet");
  const priorKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "coins-test-key";
  t.after(() => {
    if (priorKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = priorKey;
  });
  const fetchMock = t.mock.method(globalThis, "fetch", async () => new Response("404 page not found\n", { status: 404 }));
  const { rows, order, adminforth } = fakeAdminforth({ ok: true });
  const outcome = await hook({ record: { code: "usdx", name: "USD X", symbol: "USDX", is_active: true }, adminUser: creator, resource, adminforth });
  assert.equal(outcome.ok, false);
  assert.match(String(outcome.error), /^On mainnet, networks and assets come from the server: list a token there with fiatless admit-asset, then fiatless enable-asset, as section 5 of the mainnet launch checklist shows\.$/);
  assert.equal(outcome.redirectToRecordId, undefined);
  assert.deepEqual(order, [], "a mainnet coin was recorded");
  assert.equal(rows.length, 0);
  assert.equal(fetchMock.mock.callCount(), 0, "a mainnet coin reached the backend");
});
