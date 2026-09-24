import test from "node:test";
import assert from "node:assert/strict";
import { initOverviewApi } from "./overview.js";
import { CONSOLE_API_BASE } from "./fiatless.js";

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

function harness(query: (sql: string) => Promise<{ rows: Row[] }> = async () => ({ rows: [] })) {
  const routes = new Map<string, Handler>();
  const queried: string[] = [];
  const params = new Map<string, unknown[] | undefined>();
  const app = { get: (path: string, handler: Handler) => routes.set(path, handler) };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    resource: () => ({ dataConnector: { client: { query: async (sql: string, values?: unknown[]) => {
      queried.push(sql);
      params.set(sql, values);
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
  return { get, queried, params };
}

async function quietly<T>(run: () => Promise<T>): Promise<T> {
  const realError = console.error;
  console.error = () => {};
  try {
    return await run();
  } finally {
    console.error = realError;
  }
}

test("each overview route refuses before any query without its key", async () => {
  const h = harness();
  const gates = [
    ["treasury", "custom:balances.read"],
    ["ledger", "custom:balances.read"],
    ["attention", "withdrawals:list"],
  ] as const;
  for (const [route, key] of gates) {
    const others = gates.map(([, other]) => other).filter((other) => other !== key);
    const reply = await h.get(route, [...others, "wallets:show", "payments:list"]);
    assert.equal(reply.status, 403);
    assert.equal(reply.body.error, `Your role does not hold ${key}`);
  }
  assert.deepEqual(h.queried, []);
});

test("the treasury keeps exact money and unresolved wallets, and never sends an address", async () => {
  const amount = "12345678901234567890.123456789012345678";
  const h = harness(async (sql) => ({ rows: sql.includes("FROM public.wallet_meta") ? [{
    blockchain_id: "network", wallet_id: null, confirmed_amount: amount, treasury_history_sync_status: "failed",
  }] : [{ blockchain_id: "network", scanner_lag: "0" }] }));
  const reply = await h.get("treasury", ["custom:balances.read"]);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.equal(reply.body.treasuries[0].wallet_id, null);
  assert.equal(reply.body.treasuries[0].confirmed_amount, amount);
  assert.equal(reply.body.checkpoints[0].scanner_lag, "0");
  const treasury = h.queried.find((sql) => sql.includes("FROM public.wallet_meta"))!;
  assert.match(treasury, /LEFT JOIN public\.wallets/);
  assert.match(treasury, /confirmed_amount::text/);
  assert.doesNotMatch(treasury, /AS address/);
  assert.ok(h.queried.some((sql) => /stream ~ '\^live:/.test(sql)));
});

test("arriving sums unconfirmed customer payments exactly, and its failure leaves balances readable", async () => {
  const sum = { blockchain_id: "n", chain_asset_id: "a", symbol: "ETH", amount: "1.000000000000000001" };
  const h = harness(async (sql) => ({ rows: sql.includes("customer_payments") ? [sum] : [] }));
  const reply = await h.get("treasury", ["custom:balances.read"]);
  assert.deepEqual(reply.body.arriving, [sum]);
  const arriving = h.queried.find((sql) => sql.includes("FROM public.customer_payments"))!;
  assert.match(arriving, /sum\(amount\)::text/);
  assert.match(arriving, /state IN \('detected', 'confirming'\)/);

  const broken = harness(async (sql) => {
    if (sql.includes("customer_payments")) throw new Error("private column detail");
    return { rows: [] };
  });
  const partial = await quietly(() => broken.get("treasury", ["custom:balances.read"]));
  assert.equal(partial.status, 200);
  assert.equal(partial.body.arriving, null);
  assert.deepEqual(partial.body.treasuries, []);
});

test("the treasury read carries each XRPL treasury's reserve and every asset whose top-ups are not counted", async () => {
  const reserve = { blockchain_id: "xrpl", reserve: "10.000000" };
  const uncounted = { blockchain_id: "n", chain_asset_id: "a", reason: "family_off" };
  const h = harness(async (sql) => ({
    rows: sql.includes("xrpl_account_reserves") ? [reserve] : sql.includes("treasury_funding_status") ? [uncounted] : [],
  }));
  const reply = await h.get("treasury", ["custom:balances.read"]);
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body.reserves, [reserve]);
  assert.deepEqual(reply.body.funding, [uncounted]);

  const treasury = h.queried.find((sql) => sql.includes("public.wallet_asset_balances"))!;
  assert.match(treasury, /family\.code\s+AS chain_code/);
  assert.match(treasury, /b\.standard,/);
  // The reserve is the one the XRPL gate keeps: base plus owner count times increment, of the treasury's own account.
  const reserves = h.queried.find((sql) => sql.includes("xrpl_account_reserves"))!;
  assert.match(reserves, /\(r\.reserve_base_drops \+ r\.owner_count::numeric \* r\.reserve_increment_drops\) \* 0\.000001/);
  assert.match(reserves, /r\.account_address = m\.main_wallet/);
  assert.match(reserves, /r\.blockchain_id = m\.blockchain_id/);
  const funding = h.queried.find((sql) => sql.includes("treasury_funding_status"))!;
  assert.match(funding, /WHERE NOT counted/);
  assert.deepEqual(h.params.get(funding), [null], "every network");
});

test("an unreadable reserve or funding status leaves balances readable, and says unknown", async () => {
  // Before the console may read xrpl_account_reserves, that query is refused.
  const h = harness(async (sql) => {
    if (sql.includes("xrpl_account_reserves") || sql.includes("treasury_funding_status")) throw new Error("permission denied for table xrpl_account_reserves");
    return { rows: sql.includes("public.wallet_asset_balances") ? [{ blockchain_id: "n" }] : [] };
  });
  const reply = await quietly(() => h.get("treasury", ["custom:balances.read"]));
  assert.equal(reply.status, 200);
  assert.equal(reply.body.reserves, null);
  assert.equal(reply.body.funding, null);
  assert.deepEqual(reply.body.treasuries, [{ blockchain_id: "n" }]);
  assert.doesNotMatch(JSON.stringify(reply.body), /permission denied/);
});

test("attention lists payouts stuck 30 minutes or failed this week", async () => {
  const h = harness(async () => ({ rows: [{ id: "w", status: "failed", amount: "0.1" }] }));
  const reply = await h.get("attention", ["withdrawals:list"]);
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body.withdrawals, [{ id: "w", status: "failed", amount: "0.1" }]);
  assert.equal(h.queried.length, 1);
  assert.match(h.queried[0], /FROM public\.withdrawals/);
  assert.match(h.queried[0], /amount::text/);
  assert.match(h.queried[0], /pending\.status <> 'failed' AND pending\.waiting_since <= now\(\) - interval '30 minutes'/);
  assert.match(h.queried[0], /pending\.status = 'failed' AND pending\.waiting_since > now\(\) - interval '7 days'/);
});

test("a failed query is a state, never the database's words", async () => {
  const h = harness(async () => { throw new Error("private column detail"); });
  for (const [route, key] of [["treasury", "custom:balances.read"], ["attention", "*"]]) {
    const reply = await quietly(() => h.get(route, [key]));
    assert.equal(reply.status, 503);
    assert.doesNotMatch(JSON.stringify(reply.body), /private column/);
  }
});

test("invalid ledger network ids fail before the backend is contacted", async () => {
  const reply = await harness().get("ledger", ["custom:balances.read"], { network_id: "not-a-uuid" });
  assert.equal(reply.status, 400);
});
