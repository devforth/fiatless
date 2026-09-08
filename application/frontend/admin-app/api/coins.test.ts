import assert from "node:assert/strict";
import test from "node:test";
import { initInternalApi, type requireAction } from "./fiatless.js";
import { coinCreationAudit } from "./coins.js";

test("creating a coin is audited under the console prefix before the backend is asked", async (t) => {
  type Handler = ReturnType<typeof requireAction>;
  let handler: Handler | undefined;
  const authorized = new Set<Handler>();
  const order: string[] = [];
  const written: Array<Record<string, unknown>> = [];
  let auditAccepts = true;

  initInternalApi({ get() {}, post(path: string, candidate: Handler) {
    if (path === "/admin/api/coins") {
      assert.ok(authorized.has(candidate), "the coin door bypassed AdminForth authorization");
      handler = candidate;
    }
  } } as never, {
    express: { authorize(candidate: Handler) { authorized.add(candidate); return candidate; } },
    resource(id: string) {
      assert.equal(id, "audit_events");
      return { async create(row: Record<string, unknown>) {
        order.push("audit");
        if (!auditAccepts) return { ok: false, error: "audit_events is unavailable" };
        written.push(row);
        return { ok: true };
      } };
    },
  } as never);
  assert.ok(handler, "the coin door was not registered");

  const priorKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "coins-test-key";
  t.after(() => {
    if (priorKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = priorKey;
  });

  const body = {
    code: " USDx ",
    name: "USD X",
    symbol: "USDX",
    logo_url: "/static/usdx.svg",
    is_active: true,
    rate_sources: { kraken: "USDXUSD", gemini: "usdxusd" },
  };
  const created = { id: "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11", code: "usdx", name: "USD X", symbol: "USDX", logoUrl: "/static/usdx.svg", isActive: true };
  let upstream: { status: number; body: unknown } = { status: 201, body: created };
  const fetchMock = t.mock.method(globalThis, "fetch", async (...[url, options]: Parameters<typeof fetch>) => {
    order.push("fetch");
    assert.equal(new URL(String(url)).pathname, "/api/v1/coins");
    assert.equal(options?.method, "POST");
    assert.equal(new Headers(options?.headers).get("Authorization"), "Bearer coins-test-key");
    assert.deepEqual(JSON.parse(String(options?.body)), body);
    return new Response(JSON.stringify(upstream.body), { status: upstream.status, headers: { "content-type": "application/json" } });
  });

  const invoke = async (role: string) => {
    let statusCode = 200;
    let result: unknown;
    const response = {
      setHeader() {},
      status(value: number) { statusCode = value; return response; },
      json(value: unknown) { result = value; },
      send(value: Buffer) { result = JSON.parse(value.toString()); },
      end() {},
    };
    await handler!({ adminUser: { dbUser: { role, email: "ops@example.com" } }, body } as never, response as never);
    return { statusCode, result };
  };

  // Read-only and identity-administration roles hold no configuration duty:
  // refused before the audit row, let alone the backend.
  for (const role of ["observer", "security_admin", "unknown"]) {
    assert.equal((await invoke(role)).statusCode, 403, role);
  }
  assert.deepEqual(order, [], `${order.join(", ")} happened for a role that may not create coins`);

  assert.deepEqual(await invoke("operator"), { statusCode: 201, result: created });
  assert.deepEqual(order, ["audit", "fetch"], "the backend was asked before the human was named");
  assert.equal(written.length, 1);
  assert.equal(written[0].action, "admin_console.coins.create");
  assert.equal(written[0].actor_id, "ops@example.com");
  assert.equal(written[0].target_type, "coin");
  assert.equal(written[0].target_id, "usdx");
  // Every field is registry data; none is redacted and none is dropped.
  assert.deepEqual(written[0].after_state, body);

  // A refusal reaches the dialog with the backend's own words and status.
  upstream = { status: 409, body: { error: 'coin "usdx" already exists', request_id: "r" } };
  assert.deepEqual(await invoke("operator"), { statusCode: 409, result: upstream.body });

  // Evidence that cannot be written stops the change: the backend is never asked.
  auditAccepts = false;
  const before = fetchMock.mock.callCount();
  assert.equal((await invoke("operator")).statusCode, 503);
  assert.equal(fetchMock.mock.callCount(), before, "an unrecorded change reached the backend");
});

test("the audit row names the coin the registry will, and keeps only registry fields", () => {
  const adminUser = { dbUser: { email: "ops@example.com", role: "operator" } } as never;
  assert.equal(coinCreationAudit(adminUser, { code: " USDx " }).targetId, "usdx");
  assert.equal(coinCreationAudit(adminUser, {}).targetId, "unspecified");
  assert.equal(coinCreationAudit(adminUser, { code: 42 }).targetId, "unspecified");
  const entry = coinCreationAudit(adminUser, { code: "usdx", password: "hunter2", extra: 1 });
  assert.deepEqual(entry.after, { code: "usdx" });
  assert.deepEqual(entry.metadata, { submitted_fields: ["code", "password", "extra"] });
});
