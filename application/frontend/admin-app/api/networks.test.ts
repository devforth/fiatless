import test from "node:test";
import assert from "node:assert/strict";
import { initNetworksApi } from "./networks.js";
import { CONSOLE_API_BASE } from "./fiatless.js";

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";

function harness(query: (sql: string) => Promise<{ rows: Row[] }> = async () => ({ rows: [] })) {
  const routes = new Map<string, Handler>();
  const queried: Array<{ sql: string; params?: unknown[] }> = [];
  const authorized = new Set<Handler>();
  const app = {
    get: (path: string, handler: Handler) => {
      assert.ok(authorized.has(handler), `${path} bypassed AdminForth authorization`);
      routes.set(path, handler);
    },
  };
  const admin = {
    express: { authorize: (handler: Handler) => { authorized.add(handler); return handler; } },
    resource: () => ({ dataConnector: { client: { query: async (sql: string, params?: unknown[]) => {
      queried.push({ sql, params });
      return query(sql);
    } } } }),
  };
  initNetworksApi(app as never, admin as never);
  async function get(route: string, permissions: string[], params: Record<string, string> = {}) {
    const captured = { status: 200, body: {} as any, headers: {} as Record<string, string> };
    const res = {
      status(code: number) { captured.status = code; return res; },
      json(body: unknown) { captured.body = body; return res; },
      setHeader(key: string, value: string) { captured.headers[key] = value; return res; },
    };
    await routes.get(`${CONSOLE_API_BASE}/networks/${route}`)!({ adminUser: { permissions }, params }, res);
    return captured;
  }
  return { get, queried };
}

test("network status needs blockchains:list before any query", async () => {
  const h = harness();
  const reply = await h.get("status", ["blockchains:show", "chain_sync_checkpoints:list", "custom:balances.read"]);
  assert.equal(reply.status, 403);
  assert.match(reply.body.error, /blockchains:list/);
  assert.equal(h.queried.length, 0);
});

test("network status reads the live checkpoint, the treasury history, and workers only with the checkpoint list key", async () => {
  const h = harness(async (sql) => ({ rows: sql.includes("task_health") ? [{ task_name: "t" }] : [{ blockchain_id: NETWORK }] }));
  const plain = await h.get("status", ["blockchains:list"]);
  assert.equal(plain.status, 200);
  assert.equal(plain.headers["Cache-Control"], "no-store");
  assert.equal(plain.body.lanes, null);
  assert.equal(plain.body.checkpoints.length, 1);
  assert.equal(plain.body.history.length, 1);
  assert.ok(h.queried.every(({ sql }) => !sql.includes("task_health")));
  const checkpoint = h.queried.find(({ sql }) => sql.includes("chain_sync_checkpoints"))!.sql;
  assert.match(checkpoint, /\^live:\[a-z0-9-\]\+:canonical:v1\$/);
  for (const column of ["scanner_lag", "next_position", "observed_position", "safe_position", "finalized_position"]) {
    assert.match(checkpoint, new RegExp(`${column}::text AS ${column}`));
  }
  assert.ok(h.queried.some(({ sql }) => /FROM public\.wallet_meta/.test(sql)));

  const withLanes = await h.get("status", ["blockchains:list", "chain_sync_checkpoints:list"]);
  assert.deepEqual(withLanes.body.lanes, [{ task_name: "t" }]);
  const lanes = h.queried.find(({ sql }) => sql.includes("task_health"))!.sql;
  assert.match(lanes, /timeout_seconds \+ 60/);
  assert.match(lanes, /greatest\(3 \* cycle_delay_seconds \+ timeout_seconds, 60\)/);
});

test("a failed status query answers a state, never the database's words", async () => {
  const realError = console.error;
  console.error = () => {};
  try {
    const reply = await harness(async () => { throw new Error("permission denied for column secret"); }).get("status", ["*"]);
    assert.equal(reply.status, 503);
    assert.doesNotMatch(JSON.stringify(reply.body), /secret/);
  } finally {
    console.error = realError;
  }
});

test("the treasury needs wallets:show, a uuid, and withholds the address without its field key", async () => {
  const amount = "12345678901234567890.123456789012345678";
  const h = harness(async () => ({ rows: [
    { wallet_id: "w", address: "protected-address", explorer_url: "https://etherscan.io/tx/{{tx_id}}", chain_code: "ethereum", chain_asset_id: "a", symbol: "ETH", standard: "native", confirmed_amount: amount },
    { wallet_id: "w", address: "protected-address", explorer_url: null, chain_code: "ethereum", chain_asset_id: null, symbol: null, standard: null, confirmed_amount: null },
  ] }));
  const route = ":networkId/treasury";
  const refused = await h.get(route, ["blockchains:show", "field:wallets.address"], { networkId: NETWORK });
  assert.equal(refused.status, 403);
  assert.match(refused.body.error, /wallets:show/);
  assert.equal(h.queried.length, 0);

  const invalid = await h.get(route, ["wallets:show"], { networkId: "not-a-uuid" });
  assert.equal(invalid.status, 400);
  assert.equal(h.queried.length, 0);

  const hidden = await h.get(route, ["wallets:show"], { networkId: NETWORK });
  assert.equal(hidden.status, 200);
  assert.equal(hidden.headers["Cache-Control"], "no-store");
  assert.equal(hidden.body.address, null);
  assert.equal(hidden.body.wallet_id, "w");
  assert.deepEqual(hidden.body.balances, [{ chain_asset_id: "a", symbol: "ETH", standard: "native", confirmed_amount: amount }]);
  assert.deepEqual(h.queried[0].params, [NETWORK]);
  assert.match(h.queried[0].sql, /confirmed_amount::text/);
  assert.match(h.queried[0].sql, /WHERE m\.blockchain_id = \$1/);

  const visible = await h.get(route, ["wallets:show", "field:wallets.address"], { networkId: NETWORK });
  assert.equal(visible.body.address, "protected-address");
});

test("a network with no treasury answers empty, not an error", async () => {
  const reply = await harness().get(":networkId/treasury", ["*"], { networkId: NETWORK });
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body, { wallet_id: null, address: null, explorer_url: null, chain_code: null, balances: [], funding: [] });
});

test("the treasury names the assets whose top-ups are not counted, and says unknown when it cannot read them", async () => {
  const uncounted = { blockchain_id: NETWORK, chain_asset_id: "a", reason: "history_unproven" };
  const h = harness(async (sql) => ({ rows: sql.includes("treasury_funding_status") ? [uncounted] : [] }));
  const reply = await h.get(":networkId/treasury", ["wallets:show"], { networkId: NETWORK });
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body.funding, [uncounted]);
  const funding = h.queried.find(({ sql }) => sql.includes("treasury_funding_status"))!;
  assert.deepEqual(funding.params, [NETWORK]);
  assert.match(funding.sql, /WHERE NOT counted/);

  const realError = console.error;
  console.error = () => {};
  try {
    const broken = harness(async (sql) => {
      if (sql.includes("treasury_funding_status")) throw new Error("permission denied for view secret");
      return { rows: [] };
    });
    const unknown = await broken.get(":networkId/treasury", ["wallets:show"], { networkId: NETWORK });
    assert.equal(unknown.status, 200);
    assert.equal(unknown.body.funding, null);
    assert.deepEqual(unknown.body.balances, []);
    assert.doesNotMatch(JSON.stringify(unknown.body), /secret/);
  } finally {
    console.error = realError;
  }
});
