import test from "node:test";
import assert from "node:assert/strict";

import { initSweepsApi, sweepPolicyAudit, sweepSessionAudit } from "./sweeps.js";
import { CONSOLE_API_BASE } from "./fiatless.js";
import { buildConsoleAuditRow } from "../consoleAudit.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const ASSET = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";

/** Reading a sweep screen is a read of the networks screen; running one is a door. */
const BLOCKCHAINS_SHOW = "blockchains:show";
const SWEEPS_RUN = "custom:sweeps.run";

/**
 * Sessions the way the authorize hook hands them to a gate: `permissions` is
 * the flat list of keys every gate reads, and `dbUser.role` is only what the
 * audit row records.
 */
const session = (role: unknown, permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role },
  permissions,
});

/** Holds both keys: may read the sweep screens and run a sweep from them. */
const operator = session("operator", [BLOCKCHAINS_SHOW, SWEEPS_RUN]);
/** Holds the read key only, which is what the two GETs ask for. */
const observer = session("observer", [BLOCKCHAINS_SHOW]);

type Handler = (req: unknown, res: unknown) => Promise<void>;

/**
 * A recording express: the routes are captured, not served, so the test can
 * drive one handler with a hand-built request and watch the order in which
 * the audit sink and the backend are reached.
 */
function harness(audit: { ok: boolean; error?: string } = { ok: true }) {
  const routes = new Map<string, Handler>();
  const order: string[] = [];
  const rows: Array<Record<string, unknown>> = [];
  const fetched: Array<{ url: string; method?: string; body?: string }> = [];
  const app = {
    get: (path: string, handler: Handler) => routes.set(`GET ${path}`, handler),
    post: (path: string, handler: Handler) => routes.set(`POST ${path}`, handler),
  };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    resource: () => ({
      async create(record: Record<string, unknown>) {
        order.push("audit");
        rows.push(record);
        return audit;
      },
    }),
  };
  initSweepsApi(app as never, admin as never);
  const fetchStub = async (url: string, init?: { method?: string; body?: string }) => {
    order.push("proxy");
    fetched.push({ url, method: init?.method, body: init?.body });
    return new Response(JSON.stringify({ network_id: NETWORK, sessions: [] }), {
      status: 200,
      headers: { "content-type": "application/json" },
    });
  };
  return { routes, order, rows, fetched, fetchStub };
}

function response() {
  const captured: { status?: number; body?: unknown; sent?: string } = {};
  const res = {
    status(code: number) {
      captured.status = code;
      return res;
    },
    json(body: unknown) {
      captured.body = body;
      return res;
    },
    setHeader() {
      return res;
    },
    send(body: Buffer) {
      captured.sent = body.toString();
      return res;
    },
    end() {
      return res;
    },
  };
  return { captured, res };
}

async function withProxy<T>(stub: typeof fetch, run: () => Promise<T>): Promise<T> {
  const realFetch = globalThis.fetch;
  const realKey = process.env.FIATLESS_API_KEY;
  globalThis.fetch = stub;
  process.env.FIATLESS_API_KEY = "console-service-key";
  try {
    return await run();
  } finally {
    globalThis.fetch = realFetch;
    if (realKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = realKey;
  }
}

test("the sweep routes are exactly four, all under the console prefix", () => {
  const { routes } = harness();
  assert.deepEqual(
    [...routes.keys()].sort(),
    [
      `GET ${CONSOLE_API_BASE}/sweeps/assets`,
      `GET ${CONSOLE_API_BASE}/sweeps/sessions`,
      `POST ${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`,
      `POST ${CONSOLE_API_BASE}/sweeps/sessions`,
    ].sort(),
  );
});

test("sweep now is audited against the human before the backend is called", async () => {
  const h = harness();
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/sessions`)!(
      { adminUser: operator, body: { network_id: NETWORK } },
      res,
    ),
  );
  assert.deepEqual(h.order, ["audit", "proxy"], "the audit row must land before the proxy call");
  assert.equal(h.rows.length, 1);
  assert.equal(h.rows[0].action, "admin_console.sweeps.run");
  assert.equal(h.rows[0].actor_id, "ops@example.com");
  assert.equal(h.rows[0].target_type, "blockchain");
  assert.equal(h.rows[0].target_id, NETWORK);
  assert.equal(h.fetched.length, 1);
  assert.ok(h.fetched[0].url.endsWith("/api/v1/sweeps/sessions"), h.fetched[0].url);
  assert.equal(h.fetched[0].method, "POST");
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), { network_id: NETWORK });
  assert.equal(captured.status, 200);
});

test("a sweep the audit trail cannot record is not attempted", async () => {
  const h = harness({ ok: false, error: "audit_events is full" });
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/sessions`)!(
      { adminUser: operator, body: { network_id: NETWORK } },
      res,
    ),
  );
  assert.deepEqual(h.order, ["audit"], "the proxy ran after the audit was refused");
  assert.equal(captured.status, 503);
  assert.match(String((captured.body as { error: string }).error), /audit_events is full/);
});

test("a malformed network id reaches neither the audit trail nor the backend", async () => {
  const h = harness();
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/sessions`)!(
      { adminUser: operator, body: { network_id: "tron' OR 1=1" } },
      res,
    ),
  );
  assert.deepEqual(h.order, []);
  assert.equal(captured.status, 400);
});

// Reading the sweep screens does not imply running a sweep: the session below
// holds blockchains:show and not custom:sweeps.run.
test("only a session holding custom:sweeps.run may sweep; a reader is refused before anything is recorded", async () => {
  const h = harness();
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/sessions`)!(
      { adminUser: observer, body: { network_id: NETWORK } },
      res,
    ),
  );
  assert.deepEqual(h.order, []);
  assert.equal(captured.status, 403);
  assert.deepEqual(captured.body, { error: `Your role does not hold ${SWEEPS_RUN}` });
});

test("a sweep policy is audited with its thresholds and reason, then forwarded to that asset", async () => {
  const h = harness();
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`)!(
      {
        adminUser: operator,
        params: { chainAssetId: ASSET },
        body: { sweep_enabled: true, minimum_sweep_amount: "10", retain_amount: "0.5", reason: "consolidate above 10" },
      },
      res,
    ),
  );
  assert.deepEqual(h.order, ["audit", "proxy"]);
  assert.equal(h.rows[0].action, "admin_console.sweeps.policy");
  assert.equal(h.rows[0].target_type, "chain_asset");
  assert.equal(h.rows[0].target_id, ASSET);
  assert.deepEqual(h.rows[0].after_state, {
    sweep_enabled: true, minimum_sweep_amount: "10", retain_amount: "0.5", reason: "consolidate above 10",
  });
  assert.ok(h.fetched[0].url.endsWith(`/api/v1/sweeps/assets/${ASSET}`), h.fetched[0].url);
  assert.equal(captured.status, 200);

  const bad = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`)!(
      { adminUser: operator, params: { chainAssetId: "../wallets" }, body: { sweep_enabled: true, reason: "x" } },
      bad.res,
    ),
  );
  assert.equal(bad.captured.status, 400);
  assert.equal(h.rows.length, 1, "a malformed asset id was audited");
});

test("the reads forward the network id and need only blockchains:show", async () => {
  const h = harness();
  for (const path of ["sessions", "assets"]) {
    const { captured, res } = response();
    await withProxy(h.fetchStub as never, () =>
      h.routes.get(`GET ${CONSOLE_API_BASE}/sweeps/${path}`)!(
        { adminUser: observer, query: { network_id: NETWORK } },
        res,
      ),
    );
    assert.equal(captured.status, 200, path);
    assert.ok(h.fetched.at(-1)!.url.endsWith(`/api/v1/sweeps/${path}?network_id=${NETWORK}`), h.fetched.at(-1)!.url);

    const refused = response();
    await withProxy(h.fetchStub as never, () =>
      h.routes.get(`GET ${CONSOLE_API_BASE}/sweeps/${path}`)!(
        { adminUser: observer, query: { network_id: "1 OR 1=1" } },
        refused.res,
      ),
    );
    assert.equal(refused.captured.status, 400, path);
  }
  assert.equal(h.rows.length, 0, "a read wrote an audit row");
});

test("the audit builders name the target and never the service key", () => {
  const session = sweepSessionAudit(operator as never, { network_id: NETWORK, extra: "ignored" });
  assert.equal(session.targetId, NETWORK);
  assert.deepEqual(session.metadata.submitted_fields, ["network_id", "extra"]);
  assert.equal(sweepSessionAudit(operator as never, {}).targetId, "unspecified");
  const row = buildConsoleAuditRow(session as never);
  assert.equal(row.action, "admin_console.sweeps.run");

  const policy = sweepPolicyAudit(operator as never, ASSET, { sweep_enabled: false, reason: "fee spike" });
  assert.equal(policy.targetType, "chain_asset");
  assert.deepEqual(policy.after, { sweep_enabled: false, minimum_sweep_amount: null, retain_amount: null, reason: "fee spike" });
  assert.equal(sweepPolicyAudit(operator as never, ASSET, { sweep_enabled: false }).after.reason, null);
});
