import test from "node:test";
import assert from "node:assert/strict";
import { ATTENTION_SQL, QUEUED_SQL, TREASURY_FUNDS_CODES, initOverviewApi } from "./overview.js";
import { CONSOLE_API_BASE } from "./fiatless.js";
import { ASK_TO_TOP_UP, TOP_UP, shortfallLine } from "../custom/treasuryReceive.js";
import { PAYOUT_WAITING_CODES, withdrawalView } from "../custom/withdrawalState.js";

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

function harness(
  query: (sql: string) => Promise<{ rows: Row[] }> = async () => ({ rows: [] }),
  backend: () => Response = () => Response.json({ networks: [] }),
) {
  const routes = new Map<string, Handler>();
  const queried: string[] = [];
  const params = new Map<string, unknown>();
  const fetched: string[] = [];
  const app = { get: (path: string, handler: Handler) => routes.set(path, handler) };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    resource: () => ({ dataConnector: { client: { query: async (sql: string, values?: unknown) => {
      queried.push(sql);
      params.set(sql, values);
      return query(sql);
    } } } }),
  };
  initOverviewApi(app as never, admin as never);
  async function get(route: string, permissions: string[], query = {}) {
    const captured = { status: 200, body: {} as any, headers: {} as Record<string, string> };
    const res = {
      status(code: number) { captured.status = code; return res; },
      json(body: unknown) { captured.body = body; return res; },
      setHeader(key: string, value: string) { captured.headers[key] = value; return res; },
    };
    const realFetch = globalThis.fetch;
    const realKey = process.env.FIATLESS_API_KEY;
    globalThis.fetch = (async (url: string) => { fetched.push(String(url)); return backend(); }) as never;
    process.env.FIATLESS_API_KEY = "console-service-key";
    try {
      await routes.get(`${CONSOLE_API_BASE}/overview/${route}`)!(
        { adminUser: { permissions }, query }, res,
      );
    } finally {
      globalThis.fetch = realFetch;
      if (realKey === undefined) delete process.env.FIATLESS_API_KEY;
      else process.env.FIATLESS_API_KEY = realKey;
    }
    return captured;
  }
  return { get, queried, params, fetched };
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
  // The payout guard refuses a failing scanner; Home reads that it fails, not the error's text.
  assert.ok(h.queried.some((sql) => /last_error IS NOT NULL AS failing/.test(sql)));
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

test("the treasury read carries each XRPL treasury's reserve, and no longer the funding status", async () => {
  const reserve = { blockchain_id: "xrpl", reserve: "10.000000" };
  const h = harness(async (sql) => ({ rows: sql.includes("xrpl_account_reserves") ? [reserve] : [] }));
  const reply = await h.get("treasury", ["custom:balances.read"]);
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body.reserves, [reserve]);
  // Home reads each asset's funding from GET /admin/api/treasury.
  assert.equal("funding" in reply.body, false);
  assert.ok(!h.queried.some((sql) => sql.includes("treasury_funding_status")));

  const treasury = h.queried.find((sql) => sql.includes("public.wallet_asset_balances"))!;
  assert.match(treasury, /family\.code\s+AS chain_code/);
  assert.match(treasury, /b\.standard,/);
  // The reserve is the one the XRPL gate keeps: base plus owner count times increment, of the treasury's own account.
  const reserves = h.queried.find((sql) => sql.includes("xrpl_account_reserves"))!;
  assert.match(reserves, /\(r\.reserve_base_drops \+ r\.owner_count::numeric \* r\.reserve_increment_drops\) \* 0\.000001/);
  assert.match(reserves, /r\.account_address = m\.main_wallet/);
  assert.match(reserves, /r\.blockchain_id = m\.blockchain_id/);
});

test("an unreadable reserve leaves balances readable, and says unknown", async () => {
  // Before the console may read xrpl_account_reserves, that query is refused.
  const h = harness(async (sql) => {
    if (sql.includes("xrpl_account_reserves")) throw new Error("permission denied for table xrpl_account_reserves");
    return { rows: sql.includes("public.wallet_asset_balances") ? [{ blockchain_id: "n" }] : [] };
  });
  const reply = await quietly(() => h.get("treasury", ["custom:balances.read"]));
  assert.equal(reply.status, 200);
  assert.equal(reply.body.reserves, null);
  assert.deepEqual(reply.body.treasuries, [{ blockchain_id: "n" }]);
  assert.doesNotMatch(JSON.stringify(reply.body), /permission denied/);
});

test("attention lists payouts stuck 30 minutes or failed this week", async () => {
  const h = harness(async () => ({ rows: [
    { id: "w", status: "failed", amount: "0.1", last_error: "Post \"https://node.example/v3/projectkey\": dial tcp: refused" },
    { id: "q", status: "queued", amount: "2", last_error: "rpc_estimate_failed" },
  ] }));
  const reply = await h.get("attention", ["withdrawals:list"]);
  assert.equal(reply.status, 200);
  // Why each one waits, by its code; an error's own text can quote a node's URL, so it stays on the payout's page.
  assert.deepEqual(reply.body.withdrawals, [
    { id: "w", status: "failed", amount: "0.1", last_error: null },
    { id: "q", status: "queued", amount: "2", last_error: "rpc_estimate_failed" },
  ]);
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

const SHORT = "a1000000-0000-4000-8000-000000000001";
const COVERED = "a1000000-0000-4000-8000-000000000002";
const REFUSED = "a1000000-0000-4000-8000-000000000003";
const UNLISTED = "a1000000-0000-4000-8000-000000000004";
const NETWORK = "b2000000-0000-4000-8000-000000000001";

// The backend's payable per asset; the queue's sums as QUEUED_SQL returns them.
const overview = () => Response.json({ networks: [{ network_id: NETWORK, name: "Sepolia", namespace: "eip155", assets: [
  { asset_id: SHORT, symbol: "ETH", payable: "3.99" },
  { asset_id: COVERED, symbol: "USDC", payable: "500" },
  { asset_id: REFUSED, symbol: "USDT", payable: "0", transfer_refusal: { code: "token_refuses_the_treasury", since: "2026-11-20T00:00:00Z" } },
] }] });
const queue = async (sql: string) => ({ rows: sql === QUEUED_SQL ? [
  { blockchain_id: NETWORK, chain_asset_id: SHORT, queued_count: 2, queued: "10.000000000000000001" },
  { blockchain_id: NETWORK, chain_asset_id: COVERED, queued_count: 1, queued: "500" },
  { blockchain_id: NETWORK, chain_asset_id: REFUSED, queued_count: 1, queued: "20" },
  { blockchain_id: NETWORK, chain_asset_id: UNLISTED, queued_count: 1, queued: "7" },
] : [{ id: "w", status: "queued", amount: "5", last_error: "treasury_funds_insufficient" }] });

test("a short treasury names the exact shortfall per network and asset, and who may top it up", async () => {
  const h = harness(queue, overview);
  const reply = await h.get("attention", ["withdrawals:list", "custom:balances.read"]);
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body.withdrawals, [{ id: "w", status: "queued", amount: "5", last_error: "treasury_funds_insufficient" }]);
  // What a payout can take is not covered by the queue, and a token refusing the treasury is held by the refusal.
  assert.deepEqual(reply.body.shortfalls, [{
    network_id: NETWORK, asset_id: SHORT, symbol: "ETH", queued: "10.000000000000000001", queued_count: 2, payable: "3.99",
    shortfall: "6.010000000000000001",
  }]);
  assert.equal(reply.body.can_top_up, false);
  assert.deepEqual(h.params.get(QUEUED_SQL), [TREASURY_FUNDS_CODES]);
  assert.deepEqual(h.fetched.map((url) => new URL(url).pathname), ["/api/v1/admin/treasury"]);
  assert.match(ATTENTION_SQL, /failure_code, last_error, tx_hash/);

  const holder = await harness(queue, overview).get("attention", ["withdrawals:list", "custom:balances.read", "custom:treasury.receive"]);
  assert.equal(holder.body.can_top_up, true);
  assert.equal((await harness(queue, overview).get("attention", ["*"])).body.can_top_up, true);

  // Nothing waits for funds: none, and the treasury overview is not asked.
  const calm = harness(async () => ({ rows: [] }), overview);
  assert.deepEqual((await calm.get("attention", ["withdrawals:list", "custom:balances.read"])).body.shortfalls, []);
  assert.deepEqual(calm.fetched, []);
});

test("the shortfall is unknown, never none, without the balances key or when the treasury cannot be read", async () => {
  const blind = harness(queue, overview);
  const reply = await blind.get("attention", ["withdrawals:list", "custom:treasury.receive"]);
  assert.equal(reply.body.shortfalls, null);
  assert.equal(reply.body.can_top_up, true);
  assert.deepEqual([blind.queried, blind.fetched], [[ATTENTION_SQL], []], "a session without the balances key read a balance");

  const realError = console.error;
  console.error = () => {};
  try {
    const down = await harness(queue, () => new Response("treasury host 10.0.0.7 refused", { status: 500 }))
      .get("attention", ["withdrawals:list", "custom:balances.read"]);
    assert.equal(down.status, 200, "payouts stay listed when the shortfall cannot be read");
    assert.equal(down.body.shortfalls, null);
    assert.equal(down.body.withdrawals.length, 1);
    assert.doesNotMatch(JSON.stringify(down.body), /10\.0\.0\.7/);
  } finally {
    console.error = realError;
  }
});

test("the funds codes are exactly the queue's waits for treasury funds", () => {
  const funds = PAYOUT_WAITING_CODES.filter((code) =>
    withdrawalView({ status: "queued", last_error: code }).reason === "Waiting for treasury funds");
  assert.deepEqual([...TREASURY_FUNDS_CODES].sort(), funds.sort());
  assert.match(QUEUED_SQL, /status = 'queued'/);
  assert.match(QUEUED_SQL, /HAVING bool_or\(last_error = ANY \(\$1::text\[\]\)\)/);
  assert.match(QUEUED_SQL, /sum\(amount\)::text/);
});

test("the shortfall sentence offers Top up to a holder of the key and names who to ask otherwise", () => {
  const item = { network_id: NETWORK, asset_id: SHORT, symbol: "ETH", queued: "10", queued_count: 1, payable: "4", shortfall: "6" };
  assert.deepEqual(shortfallLine(item, true), { text: "Treasury short by 6 ETH.", action: TOP_UP });
  assert.deepEqual(shortfallLine(item, false), { text: "Treasury short by 6 ETH.", action: ASK_TO_TOP_UP });
  assert.equal(ASK_TO_TOP_UP, "Ask someone who can top up the treasury.");
  // Several payouts each pay a fee beyond the one payable already holds back.
  assert.equal(shortfallLine({ ...item, queued_count: 3, shortfall: "6.123456789" }, true).text,
    "Treasury short by 6.12345678… ETH plus fees.");
});
