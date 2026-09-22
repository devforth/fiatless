import test from "node:test";
import assert from "node:assert/strict";
import { initOverviewApi } from "./overview.js";
import { CONSOLE_API_BASE } from "./fiatless.js";

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

function harness(query: (sql: string) => Promise<{ rows: Row[] }> = async () => ({ rows: [] })) {
  const routes = new Map<string, Handler>();
  const queried: string[] = [];
  const app = { get: (path: string, handler: Handler) => routes.set(path, handler) };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    resource: () => ({ dataConnector: { client: { query: async (sql: string) => {
      queried.push(sql);
      return query(sql);
    } } } }),
  };
  initOverviewApi(app as never, admin as never);
  async function get(route: string, permissions: string[], params = {}) {
    const captured = { status: 200, body: {} as any, headers: {} as Record<string, string> };
    const res = {
      status(code: number) { captured.status = code; return res; },
      json(body: unknown) { captured.body = body; return res; },
      setHeader(key: string, value: string) { captured.headers[key] = value; return res; },
    };
    await routes.get(`${CONSOLE_API_BASE}/overview/${route}`)!(
      { adminUser: { permissions }, query: params }, res,
    );
    return captured;
  }
  return { get, queried };
}

test("every overview source requires balance access before any query", async () => {
  const h = harness();
  for (const route of ["treasury", "ledger", "operations"]) {
    const reply = await h.get(route, ["withdrawals:list", "deposit_wallets:list"]);
    assert.equal(reply.status, 403);
    assert.match(reply.body.error, /custom:balances\.read/);
  }
  assert.deepEqual(h.queried, []);
});

test("the treasury preserves exact money and unresolved wallets, but gates the address", async () => {
  const amount = "12345678901234567890.123456789012345678";
  const h = harness(async (sql) => ({ rows: sql.includes("FROM public.wallet_meta") ? [{
    blockchain_id: "network", wallet_id: null, address: "protected-address",
    confirmed_amount: amount, pending_amount: "0.000000000000000001",
    treasury_history_sync_status: "failed",
  }] : [] }));
  const hidden = await h.get("treasury", ["custom:balances.read"]);
  assert.equal(hidden.headers["Cache-Control"], "no-store");
  assert.equal(hidden.body.treasuries[0].address, null);
  assert.equal(hidden.body.treasuries[0].wallet_id, null);
  assert.equal(hidden.body.treasuries[0].confirmed_amount, amount);
  assert.equal(hidden.body.treasuries[0].treasury_history_sync_status, "failed");
  assert.equal(hidden.body.treasuries[0].sweep_enabled, null);
  const visible = await h.get("treasury", ["custom:balances.read", "field:wallets.address"]);
  assert.equal(visible.body.treasuries[0].address, "protected-address");
  assert.match(h.queried[0], /LEFT JOIN public\.wallets/);
  assert.match(h.queried[0], /confirmed_amount::text/);
  assert.match(h.queried[0], /pending_amount::text/);
});

test("balance-only sessions cannot read other queues or infer deposit counts", async () => {
  const h = harness();
  const reply = await h.get("operations", ["custom:balances.read"]);
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  for (const source of ["deposits", "withdrawals", "reconciliation"]) {
    assert.equal(reply.body[source].status, "not_permitted");
    assert.deepEqual(reply.body[source].rows, []);
  }
  assert.equal(reply.body.deposits.counts, null);
  assert.equal(reply.body.history.status, "ok");
  assert.equal(reply.body.lanes.status, "not_permitted");
  assert.equal(reply.body.sweeps.status, "unavailable");
  assert.equal(h.queried.length, 1);
  assert.match(h.queried[0], /FROM public\.wallet_meta/);
});

test("list grants independently admit each queue, including wildcard administrators", async () => {
  const allowed = [
    ["deposit_wallets:list", "deposits", /FROM public\.deposit_wallets/],
    ["withdrawals:list", "withdrawals", /FROM public\.withdrawals/],
    ["outbound_reconciliation_cases:list", "reconciliation", /FROM public\.outbound_reconciliation_cases/],
    ["chain_sync_checkpoints:list", "lanes", /FROM public\.task_health/],
  ] as const;
  for (const [permission, source, table] of allowed) {
    const h = harness();
    const reply = await h.get("operations", ["custom:balances.read", permission]);
    assert.equal(reply.body[source].status, "ok");
    assert.ok(h.queried.some((sql) => table.test(sql)));
    for (const [otherPermission, otherSource] of allowed) {
      if (permission !== otherPermission) assert.equal(reply.body[otherSource].status, "not_permitted");
    }
  }
  const h = harness();
  const reply = await h.get("operations", ["*"]);
  for (const [, source] of allowed) assert.equal(reply.body[source].status, "ok");
  assert.equal(h.queried.length, 6);
  const unswept = h.queried.find((sql) => sql.includes("sum(balance.confirmed_amount)"))!;
  assert.match(unswept, /sum\(balance\.confirmed_amount\)::text/);
  assert.match(unswept, /deposit\.status = 'active'/);
  assert.match(unswept, /deposit\.history_sync_status = 'completed'/);
  assert.ok(h.queried.some((sql) => sql.includes("interval '30 minutes'")));
  assert.ok(h.queried.some((sql) => sql.includes("interval '5 minutes'")));
  const lanes = h.queried.find((sql) => sql.includes("FROM public.task_health"))!;
  assert.match(lanes, /timeout_seconds \+ 60/);
  assert.match(lanes, /greatest\(3 \* cycle_delay_seconds \+ timeout_seconds, 60\)/);
});

test("one unavailable queue does not hide the others or turn an unread count into zero", async () => {
  const realError = console.error;
  console.error = () => {};
  try {
    const h = harness(async (sql) => {
      if (sql.includes("FROM public.withdrawals") || sql.includes("count(*)::text")) {
        throw new Error("private column detail");
      }
      return { rows: sql.includes("sum(balance.confirmed_amount)") ? [{ unswept_amount: "1.000000000000000001" }] : [] };
    });
    const reply = await h.get("operations", ["*"]);
    assert.equal(reply.body.withdrawals.status, "unavailable");
    assert.equal(reply.body.reconciliation.status, "ok");
    assert.equal(reply.body.deposits.status, "ok");
    assert.equal(reply.body.deposits.rows[0].unswept_amount, "1.000000000000000001");
    assert.equal(reply.body.deposits.counts, null);
    assert.equal(reply.body.deposits.counts_status, "unavailable");
    assert.doesNotMatch(JSON.stringify(reply.body), /private column/);
  } finally {
    console.error = realError;
  }
});

test("invalid ledger network ids fail before the backend is contacted", async () => {
  const reply = await harness().get("ledger", ["custom:balances.read"], { network_id: "not-a-uuid" });
  assert.equal(reply.status, 400);
});
