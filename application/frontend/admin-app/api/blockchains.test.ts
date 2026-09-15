import assert from "node:assert/strict";
import test from "node:test";

import { AUDITED_BLOCKCHAIN_FIELDS, initInternalApi, type requireAction } from "./fiatless.js";
import { CONSOLE_AUDIT_ACTION_PREFIX } from "../consoleAudit.js";

// The two routes behind custom/AddEVMChain.vue. Both sit under the cookie's
// path (consoleRoutes.test.ts pins that); this proves what each does once the
// cookie arrives: who may call it, that the human is recorded BEFORE the
// service key goes out, and that the backend's answer reaches the dialog
// unchanged — the 400 text below is the one the Go handler test pins for a
// profile the catalog lacks.

type Handler = ReturnType<typeof requireAction>;

const CONFIGURE = "custom:blockchains.configure";
const REFERENCE_READ = "custom:reference.read";

/**
 * A session the way the authorize hook hands it to a gate: `permissions` is the
 * flat list of keys the gate reads, and `dbUser.role` is only what the audit
 * row records -- the metadata assertion below is the one thing still reading it.
 */
const session = (role: unknown, permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "operator@example.com", role },
  permissions,
});

/** Holds the network-configuration key, which is what both routes here ask for. */
const configurer = session("operator", [CONFIGURE, REFERENCE_READ]);
/** `*` is every key there is: the arm a fresh deployment's first account holds. */
const wildcard = session("security_admin", ["*"]);
/**
 * The two shapes that must be refused: a session that holds the reference feed
 * but not the configuration key, and one that never passed the authorize hook
 * and so carries no permissions array at all.
 */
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
};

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
    // Verbatim: the console adds nothing and drops nothing on the way through.
    assert.deepEqual(JSON.parse(String(options?.body)), payload);
    return new Response(JSON.stringify(upstream.body), { status: upstream.status, headers: { "content-type": "application/json" } });
  });

  // The refusal names the key, which is a thing an administrator can grant.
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
  // Only the allowlisted fields are kept forever; explorer_url and native_name
  // are not on the list and the row must not grow when the payload does.
  const kept = Object.fromEntries(AUDITED_BLOCKCHAIN_FIELDS.map((field) => [field, payload[field]]));
  assert.deepEqual(row.after_state, kept);
  assert.ok(!("explorer_url" in (row.after_state as object)));
  assert.deepEqual(row.metadata, { submitted_fields: Object.keys(payload), actor_role: "operator" });

  // A profile the catalog lacks: status and text pass through untouched.
  upstream = {
    status: 400,
    body: { error: 'Invalid dynamic EVM configuration: dynamic EVM signer profile "missing-signer" is unavailable for testnet', request_id: "r1" },
  };
  const refused = await invoke(create, configurer, payload);
  assert.equal(refused.statusCode, 400);
  assert.deepEqual(refused.result, upstream.body);

  // No evidence, no call: the attempt is refused in AdminForth's own shape.
  audit.ok = false;
  const calls = fetchMock.mock.callCount();
  const unrecorded = await invoke(create, configurer, payload);
  assert.equal(unrecorded.statusCode, 503);
  assert.deepEqual(unrecorded.result, { error: "Could not record console audit evidence: audit_events is read-only" });
  assert.equal(fetchMock.mock.callCount(), calls, "an unrecorded change reached the backend");
  audit.ok = true;

  delete process.env.FIATLESS_API_KEY;
  const unconfigured = await invoke(create, configurer, payload);
  assert.equal(unconfigured.statusCode, 503);
  assert.deepEqual(unconfigured.result, { error: "Backend API credential is not configured" });
  assert.equal(fetchMock.mock.callCount(), calls);
});

test("the registry list is gated on the same key as admitting a chain, and comes from the backend's registry route", async (t) => {
  const events: string[] = [];
  const handlers = registerConsoleRoutes(events, [], { ok: true });
  const available = handlers.get("GET /admin/api/blockchains/evm/available");
  assert.ok(available, "GET /admin/api/blockchains/evm/available was not registered");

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

  // The registry is only useful to whoever may admit a chain from it, so it
  // holds custom:blockchains.configure rather than the reference-feed key: a
  // session that can read the console but not configure it sees no registry.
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
