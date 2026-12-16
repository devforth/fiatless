import assert from "node:assert/strict";
import test from "node:test";
import { auditSources } from "../consoleAudit.js";
import { BACKEND_TIMEOUT_MS, callFiatless, useBackend } from "./fiatless.js";
import { CONSOLE_API_BASE, refused, route, type RouteHandler } from "./route.js";

type Row = Record<string, unknown>;
const session = (permissions: string[]) => ({
  pk: "u1",
  dbUser: { id: "u1", email: "ops@example.com", role: "operator" },
  permissions,
});

function harness(audit: { ok: boolean; error?: string } = { ok: true }) {
  const routes = new Map<string, RouteHandler>();
  const order: string[] = [];
  const rows: Row[] = [];
  const app = {
    get: (path: string, handler: RouteHandler) => routes.set(`GET ${path}`, handler),
    post: (path: string, handler: RouteHandler) => routes.set(`POST ${path}`, handler),
  };
  const admin = {
    express: { authorize: (handler: RouteHandler) => handler },
    resource: () => ({
      async create(row: Row) {
        order.push("audit");
        rows.push(row);
        return audit;
      },
    }),
  };
  const call = async (key: string, req: Row) => {
    const reply = { status: 200, body: undefined as unknown, headers: {} as Record<string, unknown> };
    const res = {
      status(code: number) {
        reply.status = code;
        return res;
      },
      json(body: unknown) {
        reply.body = body;
        return res;
      },
      setHeader(name: string, value: unknown) {
        reply.headers[name.toLowerCase()] = value;
        return res;
      },
    };
    await routes.get(key)!({ params: {}, query: {}, body: {}, ...req } as never, res as never);
    return reply;
  };
  return { app: app as never, admin: admin as never, routes, order, rows, call };
}

test("a route without a key does not compile, and an empty key does not register", () => {
  const h = harness();
  // @ts-expect-error a route names the key its session must hold
  assert.throws(() => route(h.app, h.admin, { method: "get", path: "/nothing", handle: () => {} }), /names no key/);
  assert.throws(
    () => route(h.app, h.admin, { method: "get", path: "/nothing", key: [], handle: () => {} }),
    /names no key/,
  );
  assert.throws(
    () => route(h.app, h.admin, { method: "get", path: "/nothing", key: " ", handle: () => {} }),
    /names no key/,
  );
  assert.equal(h.routes.size, 0);
});

test("a GET records nothing: a door with an audit row registers only as a POST", () => {
  const h = harness();
  const audit = () => ({ action: "treasury.receive", targetType: "blockchain", targetId: "n1" });
  assert.throws(
    () => route(h.app, h.admin, { method: "get", path: "/reveal", key: "custom:things.do", audit, handle: () => {} }),
    /records an audit row on a GET/,
  );
  assert.equal(h.routes.size, 0);
  route(h.app, h.admin, { method: "post", path: "/reveal", key: "custom:things.do", audit, handle: () => {} });
  assert.deepEqual([...h.routes.keys()], [`POST ${CONSOLE_API_BASE}/reveal`]);
});

test("the key comes first, then the request, then the audit row, then the door, which reads the row's id", async () => {
  const h = harness();
  route(h.app, h.admin, {
    method: "post",
    path: "/things/:id",
    key: "custom:things.do",
    parse: (req) => (req.params.id === "good" ? { ok: true, value: { id: req.params.id } } : refused("Not a thing")),
    audit: (value) => ({ action: "things.do", targetType: "thing", targetId: value.id }),
    handle: async ({ res, value, auditEventId }) => {
      h.order.push("door");
      res.json({ done: value.id, audit: auditEventId });
    },
  });
  const key = `POST ${CONSOLE_API_BASE}/things/:id`;

  const refusedKey = await h.call(key, { adminUser: session(["custom:other"]), params: { id: "good" } });
  assert.deepEqual([refusedKey.status, refusedKey.body], [403, { error: "Your role does not hold custom:things.do" }]);
  const refusedBody = await h.call(key, { adminUser: session(["custom:things.do"]), params: { id: "bad" } });
  assert.deepEqual([refusedBody.status, refusedBody.body], [400, { error: "Not a thing" }]);
  assert.deepEqual(h.order, [], "a refused request was recorded or acted on");

  const done = await h.call(key, { adminUser: session(["custom:things.do"]), params: { id: "good" } });
  assert.equal(done.status, 200);
  assert.deepEqual(h.order, ["audit", "door"]);
  assert.equal(done.headers["cache-control"], "no-store");
  assert.equal(h.rows[0].action, "admin_console.things.do");
  assert.equal(h.rows[0].actor_id, "ops@example.com");
  assert.deepEqual(done.body, { done: "good", audit: h.rows[0].id });
});

test("a door whose row cannot be written answers 503 and never acts; a list of keys admits any one", async (t) => {
  const h = harness({ ok: false, error: "permission denied for table audit_events" });
  // guardWithAudit logs why the row was not written.
  t.mock.method(console, "error", () => {});
  route(h.app, h.admin, {
    method: "post",
    path: "/things",
    key: ["custom:a", "custom:b"],
    audit: () => ({ action: "things.do", targetType: "thing", targetId: "x" }),
    handle: async ({ res }) => {
      h.order.push("door");
      res.json({});
    },
  });
  const key = `POST ${CONSOLE_API_BASE}/things`;
  const none = await h.call(key, { adminUser: session([]) });
  assert.deepEqual(none.body, { error: "Your role does not hold any of custom:a, custom:b" });
  const unwritten = await h.call(key, { adminUser: session(["custom:b"]) });
  assert.equal(unwritten.status, 503);
  assert.deepEqual(h.order, ["audit"], "the door ran without its evidence");
});

// The console's request names where a change came from on its row, and the api's rows by the same id.
test("an audited door's row carries the request's id, the caller's address and its user agent", async (t) => {
  const h = harness();
  const calls: { url: string; requestId: string | null }[] = [];
  t.mock.method(globalThis, "fetch", async (url: string, init: RequestInit) => {
    calls.push({ url, requestId: new Headers(init.headers).get("X-Request-ID") });
    return Response.json({});
  });
  useBackend({ url: "http://api.internal:8080", key: "console-service-key" });
  t.after(() => useBackend(null));
  route(h.app, h.admin, {
    method: "post",
    path: "/things",
    key: "custom:things.do",
    audit: () => ({ action: "things.do", targetType: "thing", targetId: "x" }),
    handle: async ({ res }) => {
      await callFiatless("/api/v1/things", "POST", {});
      res.json({});
    },
  });
  const handler = h.routes.get(`POST ${CONSOLE_API_BASE}/things`)!;
  const headers: Record<string, string> = {};
  const res = {
    status() {
      return res;
    },
    json() {
      return res;
    },
    setHeader(name: string, value: string) {
      headers[name] = value;
      return res;
    },
  };
  const req = {
    headers: { "user-agent": "Mozilla/5.0 (console test)", "x-forwarded-for": "203.0.113.9" },
    socket: { remoteAddress: "::ffff:198.51.100.7" },
    params: {},
    query: {},
    body: {},
    adminUser: session(["custom:things.do"]),
  };
  // No client-address header configured: the peer is the source, whatever a client claims in X-Forwarded-For.
  await new Promise<void>((resolve, reject) =>
    auditSources()(req as never, res as never, () => {
      handler(req as never, res as never).then(resolve, reject);
    }),
  );
  const row = h.rows[0];
  assert.equal(row.source_ip, "198.51.100.7");
  assert.equal(row.user_agent, "Mozilla/5.0 (console test)");
  assert.match(String(row.request_id), /^[0-9a-f-]{36}$/);
  assert.equal(headers["X-Request-ID"], row.request_id);
  assert.deepEqual(calls, [{ url: "http://api.internal:8080/api/v1/things", requestId: row.request_id }]);
});

test("a backend that does not answer in time is a 504, never a request held until undici gives up", async (t) => {
  useBackend({ url: "http://api.internal:8080", key: "console-service-key" });
  t.after(() => useBackend(null));
  const signals: AbortSignal[] = [];
  t.mock.method(
    globalThis,
    "fetch",
    (_url: string, init: RequestInit) =>
      new Promise((_resolve, reject) => {
        signals.push(init.signal!);
        init.signal!.addEventListener("abort", () => reject(init.signal!.reason));
      }),
  );
  assert.deepEqual(await callFiatless("/api/v1/slow", "GET", undefined, {}, 20), {
    ok: false,
    error: "The backend did not answer in time",
    status: 504,
  });
  assert.equal(signals.length, 1);
  assert.ok(BACKEND_TIMEOUT_MS.default <= 30_000 && BACKEND_TIMEOUT_MS.slow <= 120_000);
  useBackend(null);
  assert.deepEqual(await callFiatless("/api/v1/slow", "GET"), {
    ok: false,
    error: "Backend API credential is not configured",
    status: 503,
  });
});
