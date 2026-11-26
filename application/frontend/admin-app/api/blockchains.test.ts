import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import { AUDITED_BLOCKCHAIN_FIELDS, initInternalApi, type requireAction } from "./fiatless.js";
import { AUDIT_UNWRITTEN, CONSOLE_AUDIT_ACTION_PREFIX } from "../consoleAudit.js";

// The 400 text below is the one the Go handler test pins for a profile the catalog lacks.

type Handler = ReturnType<typeof requireAction>;

const CONFIGURE = "custom:blockchains.configure";
const REFERENCE_READ = "custom:reference.read";

const session = (role: unknown, permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "operator@example.com", role },
  permissions,
});

const configurer = session("operator", [CONFIGURE, REFERENCE_READ]);
const configurerOfPolicies = session("operator", ["custom:confirmation_policy.configure"]);
const wildcard = session("security_admin", ["*"]);
const refusedSessions = [
  session("observer", [REFERENCE_READ]),
  { pk: "9f6c1d20-0000-4000-8000-000000000002", dbUser: { id: "x", email: "nobody@example.com", role: "auditor" } },
];

const payload = {
  name: "Base",
  symbol: "ETH",
  chain_id: 8453,
  explorer_url: "https://basescan.org",
  native_name: "Ether",
  native_symbol: "ETH",
  native_decimals: 18,
  slip44: 60,
  signer_profile: "evm-hot-a",
  node_profile: "base-node",
  indexer_profile: "base-indexer",
  maximum_gas_limit: 200000,
  maximum_fee_per_gas_atomic: "1000000000",
  maximum_total_fee_atomic: "200000000000000",
};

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

function registerConsoleRoutes(events: string[], auditRows: Array<Record<string, unknown>>, audit: { ok: boolean }) {
  const handlers = new Map<string, Handler>();
  const authorized = new Set<Handler>();
  const register = (method: string) => (path: string, candidate: Handler) => {
    assert.ok(authorized.has(candidate), `${method} ${path} bypassed AdminForth authorization`);
    handlers.set(`${method} ${path}`, candidate);
  };
  initInternalApi({ get: register("GET"), post: register("POST") } as never, {
    express: { authorize(candidate: Handler) { authorized.add(candidate); return candidate; } },
    resource(id: string) {
      assert.equal(id, "audit_events");
      return {
        async create(row: Record<string, unknown>) {
          events.push("audit");
          if (!audit.ok) return { ok: false, error: "audit_events is read-only" };
          auditRows.push(row);
          return { ok: true };
        },
      };
    },
  } as never);
  return handlers;
}

async function invoke(handler: Handler, adminUser: unknown, body?: unknown) {
  let statusCode = 200;
  let result: unknown;
  const response = {
    setHeader() {},
    status(value: number) { statusCode = value; return response; },
    json(value: unknown) { result = value; },
    send(value: Buffer) { result = JSON.parse(value.toString()); },
    end() {},
  };
  await handler({ adminUser, body } as never, response as never);
  return { statusCode, result };
}

test("adding a chain needs custom:blockchains.configure, is recorded before the backend is called, and answered in the backend's words", async (t) => {
  const events: string[] = [];
  const auditRows: Array<Record<string, unknown>> = [];
  const audit = { ok: true };
  const handlers = registerConsoleRoutes(events, auditRows, audit);
  const create = handlers.get("POST /admin/api/blockchains");
  assert.ok(create, "POST /admin/api/blockchains was not registered");
  withMode(t, "testnet");

  const priorKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "blockchains-proxy-test-key";
  t.after(() => {
    if (priorKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = priorKey;
  });

  let upstream = { status: 202, body: { id: "6f0c4a2e-1d2b-5c3f-8a9b-0c1d2e3f4a5b", status: "pending_restart", config_digest: "ab" } as unknown };
  const fetchMock = t.mock.method(globalThis, "fetch", async (...[url, options]: Parameters<typeof fetch>) => {
    events.push("fetch");
    assert.equal(new URL(String(url)).pathname, "/api/v1/blockchains");
    assert.equal(options?.method, "POST");
    assert.equal(new Headers(options?.headers).get("Authorization"), "Bearer blockchains-proxy-test-key");
    assert.equal(new Headers(options?.headers).get("Content-Type"), "application/json");
    assert.deepEqual(JSON.parse(String(options?.body)), payload);
    return new Response(JSON.stringify(upstream.body), { status: upstream.status, headers: { "content-type": "application/json" } });
  });

  for (const refused of refusedSessions) {
    const answer = await invoke(create, refused, payload);
    assert.equal(answer.statusCode, 403, String(refused.dbUser.role));
    assert.deepEqual(answer.result, { error: `Your role does not hold ${CONFIGURE}` });
  }
  assert.equal(fetchMock.mock.callCount(), 0, "a refused session reached the backend");
  assert.equal(auditRows.length, 0, "a refused session was recorded as acting");

  const staged = await invoke(create, configurer, payload);
  assert.equal(staged.statusCode, 202);
  assert.deepEqual(staged.result, upstream.body);
  assert.deepEqual(events, ["audit", "fetch"], "the human must be on record before the service key is used");

  assert.equal(auditRows.length, 1);
  const row = auditRows[0];
  assert.equal(row.action, `${CONSOLE_AUDIT_ACTION_PREFIX}blockchains.configure`);
  assert.equal(row.actor_type, "admin_user");
  assert.equal(row.actor_id, "operator@example.com");
  assert.equal(row.target_type, "blockchain");
  assert.equal(row.target_id, "8453");
  const kept = Object.fromEntries(AUDITED_BLOCKCHAIN_FIELDS.map((field) => [field, payload[field]]));
  assert.deepEqual(row.after_state, kept);
  assert.ok(!("explorer_url" in (row.after_state as object)));
  assert.deepEqual(row.metadata, { submitted_fields: Object.keys(payload), actor_role: "operator" });

  upstream = {
    status: 400,
    body: { error: 'Invalid dynamic EVM configuration: dynamic EVM signer profile "missing-signer" is unavailable for testnet', request_id: "r1" },
  };
  const refused = await invoke(create, configurer, payload);
  assert.equal(refused.statusCode, 400);
  assert.deepEqual(refused.result, upstream.body);

  audit.ok = false;
  const calls = fetchMock.mock.callCount();
  const unrecorded = await invoke(create, configurer, payload);
  assert.equal(unrecorded.statusCode, 503);
  assert.deepEqual(unrecorded.result, { error: AUDIT_UNWRITTEN });
  assert.equal(fetchMock.mock.callCount(), calls, "an unrecorded change reached the backend");
  audit.ok = true;

  delete process.env.FIATLESS_API_KEY;
  const unconfigured = await invoke(create, configurer, payload);
  assert.equal(unconfigured.statusCode, 503);
  assert.deepEqual(unconfigured.result, { error: "Backend API credential is not configured" });
  assert.equal(fetchMock.mock.callCount(), calls);
});

test("on mainnet, whose backend mounts none of them, adding a chain and changing a policy refuse before an audit row or a call", async (t) => {
  const events: string[] = [];
  const auditRows: Array<Record<string, unknown>> = [];
  const handlers = registerConsoleRoutes(events, auditRows, { ok: true });
  withMode(t, "mainnet");
  const priorKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "blockchains-proxy-test-key";
  t.after(() => {
    if (priorKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = priorKey;
  });
  const fetchMock = t.mock.method(globalThis, "fetch", async () => new Response("404 page not found\n", { status: 404 }));
  const admin = session("security_admin", ["*"]);

  for (const [route, req, said] of [
    ["POST /admin/api/blockchains", { adminUser: admin, body: payload }, /^On mainnet, networks and assets come from the server: .*fiatless admit-asset/],
    ["GET /admin/api/blockchains/evm/available", { adminUser: admin }, /^On mainnet, networks and assets come from the server: /],
    ["POST /admin/api/blockchains/:blockchainId/confirmation-policy", { adminUser: admin, params: { blockchainId: NETWORK }, body: policyChange },
      /^On mainnet, a confirmation policy changes only by a reviewed rotation on the server, as section 3 of the mainnet launch checklist says\.$/],
  ] as const) {
    let statusCode = 200;
    let result: unknown;
    const response = {
      setHeader() {},
      status(value: number) { statusCode = value; return response; },
      json(value: unknown) { result = value; },
      send() {},
      end() {},
    };
    await handlers.get(route)!(req as never, response as never);
    assert.equal(statusCode, 403, route);
    assert.match(String((result as { error?: unknown } | undefined)?.error), said, route);
  }
  assert.deepEqual(events, [], "a mainnet door wrote an audit row");
  assert.equal(fetchMock.mock.callCount(), 0, "a mainnet door called the backend");
});

test("off mainnet a policy change is still audited first, then forwarded to its network", async (t) => {
  const events: string[] = [];
  const auditRows: Array<Record<string, unknown>> = [];
  const handlers = registerConsoleRoutes(events, auditRows, { ok: true });
  withMode(t, "testnet");
  const priorKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "blockchains-proxy-test-key";
  t.after(() => {
    if (priorKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = priorKey;
  });
  t.mock.method(globalThis, "fetch", async (...[url, options]: Parameters<typeof fetch>) => {
    events.push("fetch");
    assert.equal(new URL(String(url)).pathname, `/api/v1/blockchains/${NETWORK}/confirmation-policy`);
    assert.equal(options?.method, "POST");
    assert.deepEqual(JSON.parse(String(options?.body)), policyChange);
    return Response.json({ version: 2 }, { status: 201 });
  });
  let statusCode = 200;
  const response = {
    setHeader() {},
    status(value: number) { statusCode = value; return response; },
    json() {},
    send() {},
    end() {},
  };
  await handlers.get("POST /admin/api/blockchains/:blockchainId/confirmation-policy")!(
    { adminUser: configurerOfPolicies, params: { blockchainId: NETWORK }, body: policyChange } as never, response as never);
  assert.equal(statusCode, 201);
  assert.deepEqual(events, ["audit", "fetch"]);
  assert.equal(auditRows[0].action, `${CONSOLE_AUDIT_ACTION_PREFIX}confirmation_policy.configure`);
  assert.deepEqual(auditRows[0].after_state, policyChange);
});

// Round 30 F10: Go reads member names whatever their case and keeps the last, so the audit said 30 while 1 applied.
test("a member the backend would read under another name, or of another type, is refused before an audit row or a call", async (t) => {
  const events: string[] = [];
  const auditRows: Array<Record<string, unknown>> = [];
  const handlers = registerConsoleRoutes(events, auditRows, { ok: true });
  withMode(t, "testnet");
  const priorKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "blockchains-proxy-test-key";
  t.after(() => {
    if (priorKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = priorKey;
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
      status(value: number) { statusCode = value; return response; },
      json(value: { error?: unknown }) { result = value; },
      send() {},
      end() {},
    };
    await handlers.get(route)!({ adminUser: wildcard, params: { blockchainId: NETWORK }, body } as never, response as never);
    return { statusCode, error: String(result?.error) };
  };
  const POLICY = "POST /admin/api/blockchains/:blockchainId/confirmation-policy";
  const CHAIN = "POST /admin/api/blockchains";
  const SOURCE = "POST /admin/api/rates/sources";

  for (const [route, body] of [
    [POLICY, JSON.parse('{"required_confirmation_count": 30, "change_reason": "raise Nile to 30", "REQUIRED_CONFIRMATION_COUNT": 1}')],
    [POLICY, { ...policyChange, Change_Reason: "another" }],
    // Go also folds Unicode: a long s (U+017F) reads as "s".
    [POLICY, { ...policyChange, ["change_reaſon"]: "another" }],
    [POLICY, { ...policyChange, required_confirmation_count: "30" }],
    [POLICY, { ...policyChange, required_confirmation_count: 30.5 }],
    [POLICY, [policyChange]],
    [POLICY, null],
    [CHAIN, { ...payload, CHAIN_ID: 1 }],
    [CHAIN, { ...payload, rpc_url: "https://rpc.example/KEY" }],
    [CHAIN, { ...payload, slip44: "60" }],
    [SOURCE, JSON.parse('{"coin_code":"btc","provider":"bitstamp","enabled":false,"Enabled":true,"reason":"r"}')],
    [SOURCE, { coin_code: "btc", provider: "kraken", enabled: "false", reason: "r" }],
  ] as const) {
    const answer = await send(route, body);
    assert.equal(answer.statusCode, 400, `${route} ${JSON.stringify(body)}`);
    assert.match(answer.error, /^This request takes a JSON object of /);
  }
  assert.deepEqual(events, [], "a refused body was recorded or forwarded");

  // A repeated member keeps its last value, as Go does, so the audit and the backend read the same one.
  const repeated = JSON.parse('{"required_confirmation_count": 1, "change_reason": "two epochs", "required_confirmation_count": 30}');
  assert.equal((await send(POLICY, repeated)).statusCode, 201);
  assert.deepEqual(forwarded, [{ required_confirmation_count: 30, change_reason: "two epochs" }]);
  assert.deepEqual(auditRows.map((row) => row.after_state), [{ required_confirmation_count: 30, change_reason: "two epochs" }]);
  // Null is a Go pointer field's absence: forwarded as sent, for the backend to refuse.
  assert.equal((await send(SOURCE, { coin_code: "btc", provider: "kraken", enabled: null, reason: "r" })).statusCode, 201);
  // The backend names the coin code; the console's own command keeps coin_code.
  assert.deepEqual(forwarded.at(-1), { code: "btc", provider: "kraken", enabled: null, reason: "r" });
});

test("on mainnet the confirmations page offers no Change and says how a policy changes there", () => {
  const page = readFileSync(new URL("../custom/ConfirmationPolicies.vue", import.meta.url), "utf8");
  assert.match(page, /const onMainnet = computed\(\(\) => resolveDeploymentMode\(runtimeModeMeta\(core\.config\)\) === "mainnet"\);/);
  assert.match(page, /const mayConfigure = computed\(\(\) => !onMainnet\.value && policy\.value !== null && can\(/);
  assert.match(page, /<Dialog v-if="mayConfigure"/);
  assert.match(page, /<p v-else-if="onMainnet"[^>]*>On mainnet, a confirmation policy changes only by a reviewed rotation on the server, as section 3 of the mainnet launch checklist says\.<\/p>/);
});

test("no network list is proxied: the backend answers GET /api/v1/blockchains with 405, and the console lists networks itself", () => {
  const handlers = registerConsoleRoutes([], [], { ok: true });
  assert.ok(handlers.has("POST /admin/api/blockchains"), "premise: the routes registered");
  assert.equal(handlers.has("GET /admin/api/blockchains"), false);
});

test("the registry list is gated on the same key as admitting a chain, and comes from the backend's registry route", async (t) => {
  const events: string[] = [];
  const handlers = registerConsoleRoutes(events, [], { ok: true });
  const available = handlers.get("GET /admin/api/blockchains/evm/available");
  assert.ok(available, "GET /admin/api/blockchains/evm/available was not registered");
  withMode(t, "testnet");

  const priorKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "blockchains-proxy-test-key";
  t.after(() => {
    if (priorKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = priorKey;
  });
  const chains = { chains: [{ name: "Base", chain: "ETH", chain_id: 8453, native_currency: { name: "Ether", symbol: "ETH", decimals: 18 }, slip44: 0, rpcs: null, explorers: ["https://basescan.org"] }] };
  const fetchMock = t.mock.method(globalThis, "fetch", async (...[url, options]: Parameters<typeof fetch>) => {
    assert.equal(new URL(String(url)).pathname, "/api/v1/blockchains/evm/available");
    assert.equal(options?.method, "GET");
    assert.equal(new Headers(options?.headers).get("Authorization"), "Bearer blockchains-proxy-test-key");
    return new Response(JSON.stringify(chains), { status: 200, headers: { "content-type": "application/json" } });
  });

  // The chain registry is gated on configure, not reference.read: only someone who may admit a chain needs it.
  for (const refused of refusedSessions) {
    assert.equal((await invoke(available, refused)).statusCode, 403, String(refused.dbUser.role));
  }
  assert.equal(fetchMock.mock.callCount(), 0);
  for (const permitted of [configurer, wildcard]) {
    const listed = await invoke(available, permitted);
    assert.equal(listed.statusCode, 200, JSON.stringify(permitted.permissions));
    assert.deepEqual(listed.result, chains);
  }
  assert.deepEqual(events, [], "reading the registry is not a change and writes no audit row");
});
