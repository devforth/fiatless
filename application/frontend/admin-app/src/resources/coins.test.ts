import assert from "node:assert/strict";
import test from "node:test";

import { withPermissionGates, type ResourceShape } from "../permissions.js";
import { useBackend } from "../api/fiatless.js";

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

const PRICE_SOURCES = "custom:coins.price_sources";
const creator = session("operator", [COIN_CREATE, PRICE_SOURCES]);

// The backend's body: the audit row's, with the row's id, which names the person.
const sentWith = (options: RequestInit | undefined, rows: Array<Record<string, unknown>>) => {
  const { console_audit_event_id: event, ...sent } = JSON.parse(String(options?.body));
  assert.equal(event, rows.at(-1)?.id, "the request names the row the hook wrote");
  return sent;
};

// The two-factor plugin as src/stepUp.ts reads it: by default a code already confirmed this browser's change.
type StepUpPlugin = { verify: (confirmation: unknown) => Promise<object>; verifyAuto?: (...args: any[]) => unknown };

function fakeAdminforth(
  sink: { ok: boolean; error?: string },
  plugin: StepUpPlugin = { verify: async () => ({ ok: true }) },
) {
  const rows: Array<Record<string, unknown>> = [];
  const order: string[] = [];
  const adminforth = {
    getPluginByClassName: (name: string) => (assert.equal(name, "TwoFactorsAuthPlugin"), plugin),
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
  const sources = (resource.columns as any[]).find((column) => column.name === "rate_sources");
  assert.equal(sources.showIn.create, true, "a column hidden on create is refused by the create endpoint");
  assert.equal(sources.components.create.file, "@@/components/RateSources.vue");
});

function withMode(t: { after(fn: () => void): void }, mode: string) {
  const prior = process.env.MODE;
  process.env.MODE = mode;
  t.after(() => {
    if (prior === undefined) delete process.env.MODE;
    else process.env.MODE = prior;
  });
}

for (const mode of ["testnet", "mainnet"])
  test(`on ${mode}, creating a coin: audited first, sent to the backend, AdminForth's own write aborted with the backend's id`, async (t) => {
    withMode(t, mode);
    useBackend({ url: "http://localhost:8080", key: "coins-test-key" });
    t.after(() => {
      useBackend(null);
    });

    const record = {
      code: " USDx ",
      name: "USD X",
      symbol: "USDX",
      logo_url: "/static/usdx.svg",
      rate_sources: { kraken: "USDXUSD", gemini: "usdxusd" },
    };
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
      code: "usdx",
      name: "USD X",
      symbol: "USDX",
      logo_url: "/static/usdx.svg",
    };
    let upstream: { status: number; body: unknown } = { status: 201, body: created };
    let { rows, order, adminforth } = fakeAdminforth({ ok: true });
    const fetchMock = t.mock.method(globalThis, "fetch", async (...[url, options]: Parameters<typeof fetch>) => {
      order.push("fetch");
      assert.equal(new URL(String(url)).pathname, "/api/v1/coins");
      assert.equal(options?.method, "POST");
      assert.equal(new Headers(options?.headers).get("Authorization"), "Bearer coins-test-key");
      assert.deepEqual(sentWith(options, rows), body);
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
    // Price sources decide what a coin's payouts count against the limits: naming them takes their own key.
    const unpriced = await invoke(session("operator", [COIN_CREATE]));
    assert.deepEqual(unpriced, { ok: false, error: `Your role does not hold ${PRICE_SOURCES}` });
    assert.deepEqual(order, [], `${order.join(", ")} happened for a session without ${PRICE_SOURCES}`);

    // AdminForth's abort-and-redirect shape: ok false, error null, redirectToRecordId.
    assert.deepEqual(await invoke(creator), { ok: false, error: null, redirectToRecordId: created.id });
    assert.deepEqual(order, ["audit", "fetch"], "the backend was asked before the human was named");
    assert.equal(rows.length, 1);
    assert.equal(rows[0].action, "admin_console.coins.create");
    assert.equal(rows[0].actor_id, "ops@example.com");
    assert.equal(rows[0].target_type, "coin");
    assert.equal(rows[0].target_id, "usdx");
    assert.deepEqual(rows[0].after_state, body);

    const { rate_sources: _sources, ...withoutSources } = record;
    void _sources;
    fetchMock.mock.mockImplementationOnce(async (...[, options]: Parameters<typeof fetch>) => {
      assert.deepEqual(sentWith(options, rows), { ...body, rate_sources: {} });
      return new Response(JSON.stringify(created), { status: 201 });
    });
    assert.equal(
      (await invoke(session("operator", [COIN_CREATE]), withoutSources)).redirectToRecordId,
      created.id,
      "a coin with no price sources needs coins:create alone",
    );
    upstream = { status: 201, body: { code: "usdx" } };
    assert.deepEqual(await invoke(creator), { ok: false, error: "The backend sent an unexpected answer" });
    upstream = { status: 200, body: created };
    assert.deepEqual(await invoke(creator), { ok: false, error: "The request failed with status 200" });
    upstream = { status: 201, body: created };
    fetchMock.mock.mockImplementationOnce(
      async () =>
        new Response(
          JSON.stringify({
            error: { code: "invalid_request", message: "code must be 1-64 lowercase letters, digits, '-' or '_'" },
            request_id: "r",
          }),
          { status: 400 },
        ),
    );
    assert.deepEqual(await invoke(creator, {}), {
      ok: false,
      error: "code must be 1-64 lowercase letters, digits, '-' or '_' (invalid_request)",
    });
    assert.equal(rows[rows.length - 1].target_id, "unspecified");

    upstream = {
      status: 409,
      body: { error: { code: "resource_conflict", message: 'coin "usdx" already exists' }, request_id: "r" },
    };
    assert.deepEqual(await invoke(creator), { ok: false, error: 'coin "usdx" already exists (resource_conflict)' });
    upstream = {
      status: 400,
      body: {
        error: {
          code: "invalid_request",
          message: "rate_sources.kraken: expected an uppercase Kraken pair ending in USD, e.g. XXBTZUSD",
        },
        request_id: "r",
      },
    };
    assert.deepEqual(await invoke(creator), {
      ok: false,
      error: "rate_sources.kraken: expected an uppercase Kraken pair ending in USD, e.g. XXBTZUSD (invalid_request)",
    });
    upstream = { status: 502, body: "bad gateway" };
    assert.deepEqual(await invoke(creator), { ok: false, error: "The backend answered 502" });

    // A value the backend refuses never reaches the append-only trail first.
    const kept = rows.length;
    const nested = await invoke(creator, { ...record, rate_sources: { kraken: { pair: "USDXUSD", key: "SENTINEL" } } });
    assert.deepEqual(nested, { ok: false, error: "Each price source names its provider's instrument as text." });
    assert.equal(rows.length, kept, "a mapping the backend refuses was audited");

    ({ order, adminforth } = fakeAdminforth({ ok: false, error: "audit_events is unavailable" }));
    const before = fetchMock.mock.callCount();
    const refused = await invoke(creator);
    assert.equal(refused.ok, false);
    assert.equal(refused.error, "This change could not be recorded, so it was not made. Try again.");
    assert.equal(refused.redirectToRecordId, undefined);
    assert.equal(fetchMock.mock.callCount(), before, "an unrecorded change reached the backend");

    ({ order, adminforth } = fakeAdminforth({ ok: true }));
    fetchMock.mock.mockImplementation(async () => {
      throw new TypeError("fetch failed");
    });
    assert.deepEqual(await invoke(creator), { ok: false, error: "Could not reach backend" });
    useBackend(null);
    const unreachable = fetchMock.mock.callCount();
    assert.deepEqual(await invoke(creator), { ok: false, error: "Backend API credential is not configured" });
    assert.equal(fetchMock.mock.callCount(), unreachable, "a call went out without a credential");
  });

// Price sources set what a coin's payouts count against the limits, so the create page asks for a fresh second-factor
// code for them, as the /coins door does, before anything is recorded or sent; a coin with none asks for no code.
test("creating a coin with price sources asks for a fresh second-factor code first", async (t) => {
  useBackend({ url: "http://localhost:8080", key: "coins-test-key" });
  t.after(() => {
    useBackend(null);
  });
  const asked: string[] = [];
  const plugin = {
    verify: async (confirmation: unknown) =>
      (confirmation as { mode?: unknown } | undefined)?.mode === "totp"
        ? { ok: true }
        : { error: "Confirmation result is required" },
    verifyAuto: async (_adminUser: unknown, description: string) => {
      asked.push(description);
      return { ok: false, error: "2FA auto verification requires an active browser request context" };
    },
    spend: async () => null,
  };
  const { rows, order, adminforth } = fakeAdminforth({ ok: true }, plugin);
  const id = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
  t.mock.method(globalThis, "fetch", async () => {
    order.push("fetch");
    return new Response(JSON.stringify({ id, code: "usdx" }), { status: 201 });
  });
  const record = { code: "USDx", name: "USD X", symbol: "USDX", rate_sources: { kraken: "USDXUSD" } };
  const create = (input: Record<string, unknown>, headers: Record<string, string> = {}) =>
    hook({ record: { ...input }, adminUser: creator, resource, adminforth, extra: { headers, cookies: [] } });

  assert.deepEqual(await create(record), {
    ok: false,
    error: "2FA auto verification requires an active browser request context",
  });
  assert.deepEqual(asked, ["Create coin usdx with its price sources"]);
  assert.deepEqual(order, [], "a coin's price sources were recorded or sent without a code");

  const code = { "x-step-up": JSON.stringify({ mode: "totp", result: "123456" }) };
  assert.equal((await create(record, code)).redirectToRecordId, id);
  assert.deepEqual(order, ["audit", "fetch"]);
  assert.equal(rows.length, 1);

  assert.equal((await create({ ...record, rate_sources: {} })).redirectToRecordId, id, "a coin with no price sources");
  assert.equal(asked.length, 1, "a coin with no price sources asked for a code");
});
