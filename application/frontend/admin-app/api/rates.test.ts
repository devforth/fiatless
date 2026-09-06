import assert from "node:assert/strict";
import test from "node:test";
import { initInternalApi, type requireAction } from "./fiatless.js";
import { referenceState, type Rate } from "../custom/rates.js";

const rate: Rate = {
  coin_id: "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11",
  coin_code: "btc",
  quote_currency: "USD",
  price: "123456.123456789123456789",
  status: "fresh",
  source_count: 2,
  sources: ["kraken", "coinpaprika"],
  as_of: "2026-09-06T10:00:00Z",
  expires_at: "2026-09-06T10:02:00Z",
  observations: [],
  usable_for_quote: true,
};

test("an open rates screen stops presenting an expired snapshot as eligible", () => {
  assert.deepEqual(referenceState(rate, Date.parse("2026-09-06T10:01:59Z")), { status: "fresh", eligible: true });
  assert.deepEqual(referenceState(rate, Date.parse("2026-09-06T10:02:00Z")), { status: "stale", eligible: false });
  for (const expires_at of [null, "not a timestamp"]) {
    assert.deepEqual(referenceState({ ...rate, expires_at }, 0), { status: "stale", eligible: false });
  }
  for (const status of ["degraded", "disputed", "stale", "unavailable"] as const) {
    assert.equal(referenceState({ ...rate, status }, Date.parse("2026-09-06T10:01:00Z")).eligible, false);
  }
});

test("rates use the authorized console proxy and preserve exact prices and backend failures", async (t) => {
  type Handler = ReturnType<typeof requireAction>;
  let handler: Handler | undefined;
  const authorized = new Set<Handler>();
  initInternalApi({
    get(path: string, candidate: Handler) {
      if (path === "/admin/api/rates") {
        assert.ok(authorized.has(candidate), "rates bypassed AdminForth authorization");
        handler = candidate;
      }
    },
    post() {},
  } as never, {
    express: { authorize(candidate: Handler) { authorized.add(candidate); return candidate; } },
  } as never);
  assert.ok(handler, "rates route was not registered");

  const priorKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "rates-proxy-test-key";
  t.after(() => {
    if (priorKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = priorKey;
  });
  const body = { data: [rate], providers: [], quote_currency: "USD", collection_enabled: false };
  let upstreamStatus = 200;
  const fetchMock = t.mock.method(globalThis, "fetch", async (...[url, options]: Parameters<typeof fetch>) => {
    assert.equal(new URL(String(url)).pathname, "/api/v1/rates");
    assert.equal(options?.method, "GET");
    assert.equal(new Headers(options?.headers).get("Authorization"), "Bearer rates-proxy-test-key");
    return new Response(JSON.stringify(body), { status: upstreamStatus, headers: { "content-type": "application/json" } });
  });
  const invoke = async (role: string) => {
    let statusCode = 200;
    let result: unknown;
    const headers: Record<string, string> = {};
    const response = {
      setHeader(name: string, value: string) { headers[name] = value; },
      status(value: number) { statusCode = value; return response; },
      json(value: unknown) { result = value; },
      send(value: Buffer) { result = JSON.parse(value.toString()); },
    };
    await handler!({ adminUser: { dbUser: { role } } } as never, response as never);
    return { statusCode, result, headers };
  };

  assert.equal((await invoke("unknown")).statusCode, 403);
  assert.equal(fetchMock.mock.callCount(), 0, "an unauthorized role reached the backend");
  for (const role of ["observer", "operator", "security_admin"]) {
    const response = await invoke(role);
    assert.equal(response.statusCode, 200);
    assert.equal(response.headers["Cache-Control"], "no-store");
    assert.deepEqual(response.result, body);
  }
  upstreamStatus = 503;
  assert.equal((await invoke("observer")).statusCode, 503);
  delete process.env.FIATLESS_API_KEY;
  const before = fetchMock.mock.callCount();
  assert.equal((await invoke("observer")).statusCode, 503);
  assert.equal(fetchMock.mock.callCount(), before);
});
