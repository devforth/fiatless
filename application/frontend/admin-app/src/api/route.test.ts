import assert from "node:assert/strict";
import { once } from "node:events";
import { readFileSync } from "node:fs";
import type { AddressInfo } from "node:net";
import test from "node:test";
import express from "express";
import { auditSources } from "../consoleAudit.js";
import { BACKEND_TIMEOUT_MS, callFiatless, useBackend } from "./fiatless.js";
import { CONSOLE_API_BASE, refused, route, sameOriginWrites, type RouteHandler } from "./route.js";
import { STEP_UP_PROMPT, STEP_UP_REQUIRED } from "../../custom/shared/stepUp.js";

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

// A money door asks the two-factor plugin for a fresh code once the request reads: refused, it answers 428 with the
// plugin's words and records and does nothing; a door that is not one, or a request its rule exempts, is never asked.
test("a step-up door answers 428 before anything is recorded, and goes on once the code is taken", async () => {
  const asked: unknown[] = [];
  let verdict: { ok?: true; error?: string; code?: string } = { error: "Confirmation result is required" };
  const h = harness();
  (h.admin as { getPluginByClassName?: unknown }).getPluginByClassName = (name: string) => {
    assert.equal(name, "TwoFactorsAuthPlugin");
    return { verify: async (confirmation: unknown) => (asked.push(confirmation), verdict) };
  };
  const ran: string[] = [];
  for (const [path, stepUp] of [
    ["/money", true],
    ["/sometimes", (value: { money: boolean }) => value.money],
    ["/plain", false],
  ] as const) {
    route<{ money: boolean }>(h.app, h.admin, {
      method: "post",
      path,
      key: "custom:things.do",
      parse: (req) => ({ ok: true, value: { money: Boolean((req.body as { money?: unknown }).money) } }),
      stepUp,
      audit: () => ({ action: "things.do", targetType: "thing", targetId: path }),
      handle: ({ res }) => void (ran.push(path), res.json({ ok: true })),
    });
  }
  const as = session(["custom:things.do"]);
  const refused = await h.call(`POST ${CONSOLE_API_BASE}/money`, { adminUser: as, headers: {} });
  assert.equal(refused.status, 428);
  assert.deepEqual(refused.body, { error: STEP_UP_PROMPT, code: STEP_UP_REQUIRED });
  assert.deepEqual([h.order, ran], [[], []], "a refused change was recorded or run");
  assert.equal(
    (await h.call(`POST ${CONSOLE_API_BASE}/sometimes`, { adminUser: as, body: { money: true } })).status,
    428,
  );
  assert.equal(asked.length, 2);

  for (const path of ["/plain", "/sometimes"]) {
    assert.equal((await h.call(`POST ${CONSOLE_API_BASE}${path}`, { adminUser: as })).status, 200);
  }
  assert.equal(asked.length, 2, "a door that needs no code asked for one");
  verdict = { ok: true };
  assert.equal((await h.call(`POST ${CONSOLE_API_BASE}/money`, { adminUser: as, headers: {} })).status, 200);
  assert.deepEqual(ran, ["/plain", "/sometimes", "/money"]);
  assert.deepEqual(h.order, ["audit", "audit", "audit"]);
});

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

// As index.ts serves the console: sameOriginWrites ahead of the JSON parser and the doors, then a URL-only door.
test("a console write takes JSON from the console's own pages: a form, plain text or another site's page never reaches the door", async (t) => {
  const rows: Row[] = [];
  let ran = 0;
  const admin = {
    express: {
      authorize: (handler: RouteHandler) => (req: express.Request, res: express.Response) =>
        handler(Object.assign(req, { adminUser: session(["custom:webhooks.manage"]) }) as never, res),
    },
    resource: () => ({
      async create(row: Row) {
        rows.push(row);
        return { ok: true };
      },
    }),
  };
  const app = express();
  sameOriginWrites(app);
  app.use(express.json());
  route(app, admin as never, {
    method: "post",
    path: "/webhooks/endpoints/:id/rotate-secret",
    key: "custom:webhooks.manage",
    parse: (req) => ({ ok: true, value: String(req.params.id) }),
    audit: (id) => ({ action: "webhook_endpoint.rotate_secret", targetType: "webhook_endpoint", targetId: id }),
    handle: ({ res }) => {
      ran += 1;
      res.json({ rotated: true });
    },
  });
  route(app, admin as never, {
    method: "get",
    path: "/things",
    key: "custom:webhooks.manage",
    handle: ({ res }) => void res.json({}),
  });
  const server = app.listen(0, "127.0.0.1");
  t.after(() => server.close());
  await once(server, "listening");
  const base = `http://127.0.0.1:${(server.address() as AddressInfo).port}${CONSOLE_API_BASE}`;
  const post = async (headers: Record<string, string>, body?: string) => {
    const reply = await fetch(`${base}/webhooks/endpoints/e1/rotate-secret`, { method: "POST", headers, body });
    return [reply.status, await reply.json()];
  };
  const notJson = [415, { error: "A console request carries a JSON body." }];
  const elsewhere = [403, { error: "The console takes changes from its own pages only." }];

  // What another site's page sends without asking first: plain text, a form or a multipart form, empty or not.
  for (const type of ["text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"]) {
    assert.deepEqual(await post({ "content-type": type }, ""), notJson, type);
    assert.deepEqual(await post({ "content-type": type }, "{}"), notJson, type);
  }
  assert.deepEqual(await post({}), notJson, "no body");
  for (const site of ["same-site", "cross-site"]) {
    assert.deepEqual(await post({ "content-type": "application/json", "sec-fetch-site": site }, "{}"), elsewhere, site);
  }
  assert.deepEqual([ran, rows.length], [0, 0], "a refused write was recorded or acted on");

  // The console's own pages, and a client that sends no Sec-Fetch-Site; a read is no write.
  for (const headers of [
    { "content-type": "application/json", "sec-fetch-site": "same-origin" },
    { "content-type": "Application/JSON; charset=utf-8" },
  ] as Record<string, string>[]) {
    assert.deepEqual(await post(headers, "{}"), [200, { rotated: true }], JSON.stringify(headers));
  }
  assert.deepEqual([ran, rows.length], [2, 2]);
  assert.equal((await fetch(`${base}/things`, { headers: { "sec-fetch-site": "cross-site" } })).status, 200);

  // index.ts refuses them ahead of the JSON parser and every door, its own and AdminForth's.
  const index = readFileSync(new URL("../index.ts", import.meta.url), "utf8");
  const start = index.indexOf("async function startAdminApp");
  const routes = index.slice(index.indexOf("export function routeConsole"), start);
  const mounted = routes.indexOf("  sameOriginWrites(app);\n");
  assert.ok(mounted > 0, "index.ts never mounts sameOriginWrites");
  for (const later of ["parseJsonBodies(app);", "initConsoleApi("]) {
    assert.ok(routes.indexOf(later) > mounted, `${later} comes before sameOriginWrites`);
  }
  const routed = index.indexOf("  routeConsole(app);\n", start);
  assert.ok(
    routed > start && index.indexOf("admin.express.serve(app);", start) > routed,
    "AdminForth's routes come first",
  );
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
