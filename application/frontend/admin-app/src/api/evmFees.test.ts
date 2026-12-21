import test from "node:test";
import assert from "node:assert/strict";

import { FEE_POLICY_DOOR, FEE_POLICY_SQL, initEvmFeesApi } from "./evmFees.js";
import { CONSOLE_API_BASE, useBackend } from "./fiatless.js";
import { FEE_POLICY_DOOR as DIALOG_DOOR } from "../../custom/lib/feeLimits.js";
import { CONSOLE_AUDIT_ACTION_PREFIX } from "../consoleAudit.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const ROUTE = `${CONSOLE_API_BASE}/networks/:networkId/fee-policy`;
const limits = {
  maximum_gas_limit: 200000,
  maximum_fee_per_gas_atomic: "50000000000",
  maximum_total_fee_atomic: "5000000000000000",
  change_reason: "fees on Ethereum rose",
};

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

const session = (permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role: "operator" },
  permissions,
});

// Routes are captured, not served; `order` records whether the audit row or the backend call came first.
function harness(rows: Row[] = []) {
  const routes = new Map<string, Handler>();
  const order: string[] = [];
  const audited: Row[] = [];
  const fetched: { url: string; body?: string }[] = [];
  const queries: { sql: string; params: unknown[] }[] = [];
  const app = {
    get: (path: string, handler: Handler) => routes.set(`GET ${path}`, handler),
    post: (path: string, handler: Handler) => routes.set(`POST ${path}`, handler),
  };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    // A money door asks for a fresh second factor: this plugin takes the request as confirmed.
    getPluginByClassName: () => ({ verify: async () => ({ ok: true }) }),
    resource: (id: string) =>
      id === "audit_events"
        ? {
            create: async (row: Row) => {
              order.push("audit");
              audited.push(row);
              return { ok: true };
            },
          }
        : {
            dataConnector: {
              client: {
                query: async (sql: string, params: unknown[]) => {
                  queries.push({ sql, params });
                  return { rows };
                },
              },
            },
          },
  };
  initEvmFeesApi(app as never, admin as never);
  async function call(method: string, req: Row) {
    const captured = { status: 200, body: undefined as unknown };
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
        captured.body = JSON.parse(body.toString());
        return res;
      },
      end() {
        return res;
      },
    };
    const realFetch = globalThis.fetch;
    globalThis.fetch = (async (url: string, init?: { body?: string }) => {
      order.push("proxy");
      fetched.push({ url, body: init?.body });
      return new Response(JSON.stringify({ revision: 2, status: "pending_restart" }), {
        status: 200,
        headers: { "content-type": "application/json" },
      });
    }) as never;
    useBackend({ url: "http://localhost:8080", key: "console-service-key" });
    try {
      await routes.get(`${method} ${ROUTE}`)!({ query: {}, params: { networkId: NETWORK }, body: {}, ...req }, res);
    } finally {
      globalThis.fetch = realFetch;
      useBackend(null);
    }
    return captured;
  }
  return { routes, order, audited, fetched, queries, call };
}

test("the door reads and sets one network's limits under the console prefix, with the dialog's key", () => {
  assert.deepEqual([...harness().routes.keys()].sort(), [`GET ${ROUTE}`, `POST ${ROUTE}`]);
  assert.equal(FEE_POLICY_DOOR, DIALOG_DOOR);
  assert.match(FEE_POLICY_SQL, /FROM public\.evm_fee_policies/);
  assert.match(FEE_POLICY_SQL, /ORDER BY revision DESC/);
  // The form starts from the estimation the newest revision holds.
  for (const column of [
    "gas_headroom",
    "base_fee_headroom",
    "slow_fee_multiplier",
    "normal_fee_multiplier",
    "fast_fee_multiplier",
  ]) {
    assert.match(FEE_POLICY_SQL, new RegExp(`\\b${column}_bps\\b`), column);
  }
});

test("the newest revision is read in wei as text, and a role without the network page reads nothing", async () => {
  const newest = {
    revision: "2",
    maximum_gas_limit: "200000",
    maximum_fee_per_gas_atomic: "50000000000",
    maximum_total_fee_atomic: "5000000000000000",
    created_at: "2026-11-25T00:00:00Z",
  };
  const h = harness([newest]);
  const read = await h.call("GET", { adminUser: session(["blockchains:show"]) });
  assert.equal(read.status, 200);
  assert.deepEqual(read.body, { policy: newest });
  assert.deepEqual(h.queries[0].params, [NETWORK]);
  const refused = await h.call("GET", { adminUser: session(["custom:reference.read", FEE_POLICY_DOOR]) });
  assert.equal(refused.status, 403);
  assert.equal(h.queries.length, 1, "a refused read reached the database");
  const none = harness([]);
  assert.deepEqual((await none.call("GET", { adminUser: session(["blockchains:show"]) })).body, { policy: null });
});

test("without its own key the change is refused before any audit row or backend call", async () => {
  const h = harness();
  // Every neighbouring key: adding networks, confirmations and the network page itself.
  for (const permissions of [
    ["blockchains:show"],
    ["custom:blockchains.configure"],
    ["custom:confirmation_policy.configure"],
  ]) {
    const answer = await h.call("POST", { adminUser: session(permissions), body: limits });
    assert.equal(answer.status, 403, permissions.join());
    assert.deepEqual(answer.body, { error: `Your role does not hold ${FEE_POLICY_DOOR}` });
  }
  assert.deepEqual(h.order, []);
});

test("the person is on record before the service key asks the backend, with what they asked for", async () => {
  const h = harness();
  const answer = await h.call("POST", { adminUser: session([FEE_POLICY_DOOR]), body: limits });
  assert.equal(answer.status, 200);
  assert.deepEqual(h.order, ["audit", "proxy"]);
  assert.equal(h.audited[0].action, `${CONSOLE_AUDIT_ACTION_PREFIX}fee_policy.configure`);
  assert.equal(h.audited[0].target_id, NETWORK);
  assert.deepEqual(h.audited[0].after_state, limits);
  assert.match(h.fetched[0].url, new RegExp(`/api/v1/networks/${NETWORK}/fee-policy$`));
  assert.deepEqual(JSON.parse(h.fetched[0].body!), { ...limits, console_audit_event_id: h.audited[0].id });
});

// The backend takes the estimation's settings only with the console's row, so this door is the only way to them.
test("the estimation's settings go to the backend as sent, recorded with the ceilings", async () => {
  const h = harness();
  const estimation = { ...limits, base_fee_headroom_bps: 15000, fast_fee_multiplier_bps: 13000 };
  const answer = await h.call("POST", { adminUser: session([FEE_POLICY_DOOR]), body: estimation });
  assert.equal(answer.status, 200);
  assert.deepEqual(h.audited[0].after_state, estimation);
  assert.deepEqual(JSON.parse(h.fetched[0].body!), { ...estimation, console_audit_event_id: h.audited[0].id });
});

test("a body the backend would read differently, or a network id that is no uuid, never leaves the console", async () => {
  const h = harness();
  for (const body of [
    { ...limits, maximum_gas_limit: "200000" },
    { ...limits, maximum_fee_per_gas_atomic: 50000000000 },
    { ...limits, gas_headroom_bps: "15000" },
    { ...limits, base_fee_headroom_bps: null },
    { ...limits, MAXIMUM_TOTAL_FEE_ATOMIC: "1" },
  ]) {
    const answer = await h.call("POST", { adminUser: session([FEE_POLICY_DOOR]), body });
    assert.equal(answer.status, 400, JSON.stringify(body));
  }
  const id = await h.call("POST", {
    adminUser: session([FEE_POLICY_DOOR]),
    params: { networkId: "x OR 1=1" },
    body: limits,
  });
  assert.equal(id.status, 400);
  assert.deepEqual(h.order, []);
});
