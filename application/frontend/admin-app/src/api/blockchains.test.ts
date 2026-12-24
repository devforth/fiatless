import assert from "node:assert/strict";
import test from "node:test";

import { initInternalApi, useBackend } from "./fiatless.js";
import type { RouteHandler } from "./route.js";
import { CONSOLE_AUDIT_ACTION_PREFIX } from "../consoleAudit.js";

type Handler = RouteHandler;

const session = (role: unknown, permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "operator@example.com", role },
  permissions,
});

const configurerOfPolicies = session("operator", ["custom:confirmation_policy.configure"]);
const wildcard = session("security_admin", ["*"]);
const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const policyChange = { required_confirmation_count: 70, change_reason: "two epochs and a margin" };

// The doors read MODE per request.
function withMode(t: { after(fn: () => void): void }, mode: string) {
  const prior = process.env.MODE;
  process.env.MODE = mode;
  t.after(() => {
    if (prior === undefined) delete process.env.MODE;
    else process.env.MODE = prior;
  });
}

function registerConsoleRoutes(events: string[], auditRows: Array<Record<string, unknown>>) {
  const handlers = new Map<string, Handler>();
  const authorized = new Set<Handler>();
  const register = (method: string) => (path: string, candidate: Handler) => {
    assert.ok(authorized.has(candidate), `${method} ${path} bypassed AdminForth authorization`);
    handlers.set(`${method} ${path}`, candidate);
  };
  initInternalApi(
    { get: register("GET"), post: register("POST") } as never,
    {
      express: {
        authorize(candidate: Handler) {
          authorized.add(candidate);
          return candidate;
        },
      },
      // A money door asks for a fresh second factor: this plugin takes the request as confirmed.
      getPluginByClassName: () => ({ verify: async () => ({ ok: true }) }),
      resource(id: string) {
        assert.equal(id, "audit_events");
        return {
          async create(row: Record<string, unknown>) {
            events.push("audit");
            auditRows.push(row);
            return { ok: true };
          },
        };
      },
    } as never,
  );
  return handlers;
}

for (const mode of ["testnet", "mainnet"])
  test(`on ${mode} a policy change is audited first, then forwarded to its network`, async (t) => {
    const events: string[] = [];
    const auditRows: Array<Record<string, unknown>> = [];
    const handlers = registerConsoleRoutes(events, auditRows);
    withMode(t, mode);
    useBackend({ url: "http://localhost:8080", key: "blockchains-proxy-test-key" });
    t.after(() => {
      useBackend(null);
    });
    t.mock.method(globalThis, "fetch", async (...[url, options]: Parameters<typeof fetch>) => {
      events.push("fetch");
      assert.equal(new URL(String(url)).pathname, `/api/v1/networks/${NETWORK}/confirmation-policy`);
      assert.equal(options?.method, "POST");
      // And the row the door wrote first, which names the person.
      assert.deepEqual(JSON.parse(String(options?.body)), {
        ...policyChange,
        console_audit_event_id: auditRows.at(-1)?.id,
      });
      return Response.json({ version: 2 }, { status: 201 });
    });
    let statusCode = 200;
    const response = {
      setHeader() {},
      status(value: number) {
        statusCode = value;
        return response;
      },
      json() {},
      send() {},
      end() {},
    };
    await handlers.get("POST /admin/api/networks/:networkId/confirmation-policy")!(
      { adminUser: configurerOfPolicies, params: { networkId: NETWORK }, body: policyChange } as never,
      response as never,
    );
    assert.equal(statusCode, 201);
    assert.deepEqual(events, ["audit", "fetch"]);
    assert.equal(auditRows[0].action, `${CONSOLE_AUDIT_ACTION_PREFIX}confirmation_policy.configure`);
    assert.deepEqual(auditRows[0].after_state, policyChange);
  });

// Go reads member names whatever their case and keeps the last, so the audit said 30 while 1 applied.
test("a member the backend would read under another name, or of another type, is refused before an audit row or a call", async (t) => {
  const events: string[] = [];
  const auditRows: Array<Record<string, unknown>> = [];
  const handlers = registerConsoleRoutes(events, auditRows);
  withMode(t, "testnet");
  useBackend({ url: "http://localhost:8080", key: "blockchains-proxy-test-key" });
  t.after(() => {
    useBackend(null);
  });
  const forwarded: unknown[] = [];
  t.mock.method(globalThis, "fetch", async (...[, options]: Parameters<typeof fetch>) => {
    events.push("fetch");
    forwarded.push(JSON.parse(String(options?.body)));
    return Response.json({ version: 2 }, { status: 201 });
  });
  const send = async (route: string, body: unknown) => {
    let statusCode = 200;
    let result: { error?: unknown } | undefined;
    const response = {
      setHeader() {},
      status(value: number) {
        statusCode = value;
        return response;
      },
      json(value: { error?: unknown }) {
        result = value;
      },
      send() {},
      end() {},
    };
    await handlers.get(route)!(
      { adminUser: wildcard, params: { networkId: NETWORK }, body } as never,
      response as never,
    );
    return { statusCode, error: String(result?.error) };
  };
  const POLICY = "POST /admin/api/networks/:networkId/confirmation-policy";
  const SOURCE = "POST /admin/api/rates/sources";

  for (const [route, body] of [
    [
      POLICY,
      JSON.parse(
        '{"required_confirmation_count": 30, "change_reason": "raise Nile to 30", "REQUIRED_CONFIRMATION_COUNT": 1}',
      ),
    ],
    [POLICY, { ...policyChange, Change_Reason: "another" }],
    // Go also folds Unicode: a long s (U+017F) reads as "s".
    [POLICY, { ...policyChange, ["change_reaſon"]: "another" }],
    [POLICY, { ...policyChange, required_confirmation_count: "30" }],
    [POLICY, { ...policyChange, required_confirmation_count: 30.5 }],
    [POLICY, [policyChange]],
    [POLICY, null],
    [SOURCE, JSON.parse('{"coin_code":"btc","provider":"bitstamp","enabled":false,"Enabled":true,"reason":"r"}')],
    [SOURCE, { coin_code: "btc", provider: "kraken", enabled: "false", reason: "r" }],
  ] as const) {
    const answer = await send(route, body);
    assert.equal(answer.statusCode, 400, `${route} ${JSON.stringify(body)}`);
    assert.match(answer.error, /^This request takes a JSON object of /);
  }
  assert.deepEqual(events, [], "a refused body was recorded or forwarded");

  // A repeated member keeps its last value, as Go does, so the audit and the backend read the same one.
  const repeated = JSON.parse(
    '{"required_confirmation_count": 1, "change_reason": "two epochs", "required_confirmation_count": 30}',
  );
  assert.equal((await send(POLICY, repeated)).statusCode, 201);
  assert.deepEqual(forwarded, [
    { required_confirmation_count: 30, change_reason: "two epochs", console_audit_event_id: auditRows[0].id },
  ]);
  assert.deepEqual(
    auditRows.map((row) => row.after_state),
    [{ required_confirmation_count: 30, change_reason: "two epochs" }],
  );
  // Null is a Go pointer field's absence: forwarded as sent, for the backend to refuse.
  assert.equal(
    (await send(SOURCE, { coin_code: "btc", provider: "kraken", enabled: null, reason: "r" })).statusCode,
    201,
  );
  // The backend names the coin code; the console's own command keeps coin_code.
  assert.deepEqual(forwarded.at(-1), {
    code: "btc",
    provider: "kraken",
    enabled: null,
    reason: "r",
    console_audit_event_id: auditRows.at(-1)?.id,
  });
});

test("no network list is proxied: the console lists networks itself, and the backend's GET /api/v1/networks is a merchant read", () => {
  const handlers = registerConsoleRoutes([], []);
  assert.ok(handlers.has("POST /admin/api/networks/:networkId/confirmation-policy"), "premise: the routes registered");
  assert.equal(handlers.has("GET /admin/api/networks"), false);
});
