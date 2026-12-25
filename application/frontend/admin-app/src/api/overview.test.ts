import test from "node:test";
import assert from "node:assert/strict";
import {
  APPROVAL_SQL,
  ARRIVING_SQL,
  ATTENTION_SQL,
  LATEST_LIMIT,
  LATEST_NETWORKS_SQL,
  LATEST_PAYMENTS_SQL,
  LATEST_PAYOUTS_SQL,
  QUEUED_SQL,
  TREASURY_FUNDS_CODES,
  initOverviewApi,
} from "./overview.js";
import { READ_MODES_SQL } from "./networks.js";
import { harness, quietly, session, type Fakes, type Row } from "./testHarness.js";
import { ASK_TO_TOP_UP, TOP_UP } from "../../custom/shared/treasuryReceive.js";
import { PAYOUT_WAITING_CODES, withdrawalView } from "../../custom/shared/withdrawalState.js";

function overview(query?: Fakes["query"], backend?: Fakes["backend"]) {
  const h = harness((app, admin) => initOverviewApi(app, admin, "testnet"), { query, backend });
  const get = (route: string, permissions: string[], query: Row = {}) =>
    h.call(`GET /overview/${route}`, { adminUser: session(permissions), query });
  const paramsOf = (sql: string) => h.queries.findLast((asked) => asked.sql === sql)?.params;
  return Object.assign(h, { get, paramsOf });
}

const asked = (h: ReturnType<typeof overview>) => h.queries.map(({ sql }) => sql);

test("the treasury keeps exact money and unresolved wallets, and never sends an address", async () => {
  const amount = "12345678901234567890.123456789012345678";
  const h = overview((sql) =>
    sql.includes("FROM public.wallet_meta")
      ? [
          {
            blockchain_id: "network",
            wallet_id: null,
            confirmed_amount: amount,
            treasury_history_sync_status: "failed",
          },
        ]
      : [{ blockchain_id: "network", scanner_lag: "0" }],
  );
  const reply = await h.get("treasury", ["custom:balances.read"]);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.equal(reply.body.treasuries[0].wallet_id, null);
  assert.equal(reply.body.treasuries[0].confirmed_amount, amount);
  assert.equal(reply.body.checkpoints[0].scanner_lag, "0");
  const treasury = asked(h).find((sql) => sql.includes("FROM public.wallet_meta"))!;
  assert.match(treasury, /LEFT JOIN public\.wallets/);
  assert.match(treasury, /confirmed_amount::text/);
  assert.doesNotMatch(treasury, /AS address/);
  assert.ok(asked(h).some((sql) => /stream ~ '\^live:/.test(sql)));
  // The payout guard refuses a failing scanner; Home reads that it fails, not the error's text.
  assert.ok(asked(h).some((sql) => /last_error IS NOT NULL AS failing/.test(sql)));
});

test("the treasury read no longer sums what is arriving, and a failed reserve read leaves balances readable", async () => {
  // No page shows arriving (seconds of customer_payments at airdrop scale, console_views_scale_test.go);
  // the assistant's home tool reads ARRIVING_SQL itself, which still sums unconfirmed payments exactly.
  const h = overview(() => []);
  const reply = await h.get("treasury", ["custom:balances.read"]);
  assert.equal(reply.status, 200);
  assert.equal("arriving" in reply.body, false);
  assert.ok(
    !asked(h).some((sql) => sql.includes("customer_payments")),
    "the treasury read still sums arriving payments",
  );
  assert.match(ARRIVING_SQL, /sum\(amount\)::text/);
  assert.match(ARRIVING_SQL, /state IN \('detected', 'confirming'\)/);

  const broken = overview((sql) => {
    if (sql.includes("xrpl_account_reserves")) throw new Error("private column detail");
    return [];
  });
  const partial = await quietly(() => broken.get("treasury", ["custom:balances.read"]));
  assert.equal(partial.status, 200);
  assert.equal(partial.body.reserves, null);
  assert.deepEqual(partial.body.treasuries, []);
});

test("the treasury read carries each XRPL treasury's reserve, and no longer the funding status", async () => {
  const reserve = { blockchain_id: "xrpl", reserve: "10.000000" };
  const h = overview((sql) => (sql.includes("xrpl_account_reserves") ? [reserve] : []));
  const reply = await h.get("treasury", ["custom:balances.read"]);
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body.reserves, [reserve]);
  // Home reads each asset's funding from GET /admin/api/treasury.
  assert.equal("funding" in reply.body, false);
  assert.ok(!asked(h).some((sql) => sql.includes("treasury_funding_status")));

  const treasury = asked(h).find((sql) => sql.includes("public.wallet_asset_balances"))!;
  assert.match(treasury, /family\.code\s+AS chain_code/);
  assert.match(treasury, /b\.standard,/);
  // The reserve is the one the XRPL gate keeps: base plus owner count times increment, of the treasury's own account.
  const reserves = asked(h).find((sql) => sql.includes("xrpl_account_reserves"))!;
  assert.match(
    reserves,
    /\(r\.reserve_base_drops \+ r\.owner_count::numeric \* r\.reserve_increment_drops\) \* 0\.000001/,
  );
  assert.match(reserves, /r\.account_address = w\.address/);
  assert.match(reserves, /r\.blockchain_id = m\.blockchain_id/);
});

test("an unreadable reserve leaves balances readable, and says unknown", async () => {
  // Before the console may read xrpl_account_reserves, that query is refused.
  const h = overview((sql) => {
    if (sql.includes("xrpl_account_reserves")) throw new Error("permission denied for table xrpl_account_reserves");
    return sql.includes("public.wallet_asset_balances") ? [{ blockchain_id: "n" }] : [];
  });
  const reply = await quietly(() => h.get("treasury", ["custom:balances.read"]));
  assert.equal(reply.status, 200);
  assert.equal(reply.body.reserves, null);
  assert.deepEqual(reply.body.treasuries, [{ blockchain_id: "n" }]);
  assert.doesNotMatch(JSON.stringify(reply.body), /permission denied/);
});

test("attention lists payouts stuck 30 minutes or failed this week, and those waiting for approval", async () => {
  const mode = {
    blockchain_id: "n",
    network_name: "Tron",
    credits_per_second: 500,
    reason: "per_second_limit",
    check_requested_at: null,
  };
  const h = overview((sql) =>
    sql === APPROVAL_SQL
      ? [{ waiting: 2, oldest: "2026-12-03T08:00:00Z" }]
      : sql === READ_MODES_SQL
        ? [mode]
        : [
            {
              id: "w",
              status: "failed",
              amount: "0.1",
              last_error: 'Post "https://node.example/v3/projectkey": dial tcp: refused',
            },
            { id: "q", status: "queued", amount: "2", last_error: "rpc_estimate_failed" },
          ],
  );
  const reply = await h.get("attention", ["withdrawals:list"]);
  assert.equal(reply.status, 200);
  // Why each one waits, by its code; an error's own text can quote a node's URL, so it stays on the payout's page.
  assert.deepEqual(reply.body.withdrawals, [
    { id: "w", status: "failed", amount: "0.1", last_error: null },
    { id: "q", status: "queued", amount: "2", last_error: "rpc_estimate_failed" },
  ]);
  assert.deepEqual(reply.body.approval, { waiting: 2, oldest: "2026-12-03T08:00:00Z" });
  assert.deepEqual(asked(h), [ATTENTION_SQL, APPROVAL_SQL, READ_MODES_SQL]);
  // A network on a small node plan: Home's warning of it.
  assert.deepEqual(reply.body.read_modes, [mode]);
  assert.match(APPROVAL_SQL, /kind = 'payout' AND status = 'needs_approval'/);
  assert.match(h.queries[0].sql, /FROM public\.withdrawals/);
  assert.match(h.queries[0].sql, /amount::text/);
  assert.match(
    h.queries[0].sql,
    /pending\.status <> 'failed' AND pending\.waiting_since <= now\(\) - interval '30 minutes'/,
  );
  assert.match(h.queries[0].sql, /pending\.status = 'failed' AND pending\.waiting_since > now\(\) - interval '7 days'/);
});

test("a failed query is a state, never the database's words", async () => {
  const h = overview(() => {
    throw new Error("private column detail");
  });
  for (const [route, key] of [
    ["treasury", "custom:balances.read"],
    ["attention", "*"],
  ]) {
    const reply = await quietly(() => h.get(route, [key]));
    assert.equal(reply.status, 503);
    assert.doesNotMatch(JSON.stringify(reply.body), /private column/);
  }
});

test("invalid ledger network ids fail before the backend is contacted", async () => {
  const reply = await overview().get("ledger", ["custom:balances.read"], { network_id: "not-a-uuid" });
  assert.equal(reply.status, 400);
});

const SHORT = "a1000000-0000-4000-8000-000000000001";
const COVERED = "a1000000-0000-4000-8000-000000000002";
const REFUSED = "a1000000-0000-4000-8000-000000000003";
const UNLISTED = "a1000000-0000-4000-8000-000000000004";
const NETWORK = "b2000000-0000-4000-8000-000000000001";

// The backend's payable per asset; the queue's sums as QUEUED_SQL returns them.
const treasury = () =>
  Response.json({
    networks: [
      {
        network_id: NETWORK,
        name: "Sepolia",
        namespace: "eip155",
        assets: [
          { asset_id: SHORT, symbol: "ETH", payable: "3.99" },
          { asset_id: COVERED, symbol: "USDC", payable: "500" },
          {
            asset_id: REFUSED,
            symbol: "USDT",
            payable: "0",
            transfer_refusal: { code: "token_refuses_the_treasury", since: "2026-11-20T00:00:00Z" },
          },
        ],
      },
    ],
  });
const queue = (sql: string) =>
  sql === QUEUED_SQL
    ? [
        { blockchain_id: NETWORK, chain_asset_id: SHORT, queued_count: 2, queued: "10.000000000000000001" },
        { blockchain_id: NETWORK, chain_asset_id: COVERED, queued_count: 1, queued: "500" },
        { blockchain_id: NETWORK, chain_asset_id: REFUSED, queued_count: 1, queued: "20" },
        { blockchain_id: NETWORK, chain_asset_id: UNLISTED, queued_count: 1, queued: "7" },
      ]
    : [{ id: "w", status: "queued", amount: "5", last_error: "treasury_funds_insufficient" }];

test("a short treasury names the exact shortfall per network and asset, and who may top it up", async () => {
  const h = overview(queue, treasury);
  const reply = await h.get("attention", ["withdrawals:list", "custom:balances.read"]);
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body.withdrawals, [
    { id: "w", status: "queued", amount: "5", last_error: "treasury_funds_insufficient" },
  ]);
  // What a payout can take is not covered by the queue, and a token refusing the treasury is held by the refusal.
  assert.deepEqual(reply.body.shortfalls, [
    {
      network_id: NETWORK,
      asset_id: SHORT,
      symbol: "ETH",
      queued: "10.000000000000000001",
      queued_count: 2,
      payable: "3.99",
      shortfall: "6.010000000000000001",
    },
  ]);
  assert.equal(reply.body.can_top_up, false);
  assert.deepEqual(h.paramsOf(QUEUED_SQL), [TREASURY_FUNDS_CODES]);
  assert.deepEqual(
    h.fetched.map(({ url }) => url.pathname),
    ["/api/v1/admin/treasury"],
  );
  // A Tron or EVM payout the treasury cannot fund reads as the code the other lanes write on the payout.
  assert.match(ATTENTION_SQL, /THEN 'treasury_funds_insufficient' ELSE last_error END AS last_error,\s+tx_hash/);
  // Receive names the one waiting payout by its reference.
  assert.match(ATTENTION_SQL, /amount::text AS amount, external_id,/);

  const holder = await overview(queue, treasury).get("attention", [
    "withdrawals:list",
    "custom:balances.read",
    "custom:treasury.receive",
  ]);
  assert.equal(holder.body.can_top_up, true);
  assert.equal((await overview(queue, treasury).get("attention", ["*"])).body.can_top_up, true);

  // Nothing waits for funds: none, and the treasury overview is not asked.
  const calm = overview(() => [], treasury);
  assert.deepEqual((await calm.get("attention", ["withdrawals:list", "custom:balances.read"])).body.shortfalls, []);
  assert.deepEqual(calm.fetched, []);
});

test("the shortfall is unknown, never none, without the balances key or when the treasury cannot be read", async () => {
  const blind = overview(queue, treasury);
  const reply = await blind.get("attention", ["withdrawals:list", "custom:treasury.receive"]);
  assert.equal(reply.body.shortfalls, null);
  assert.equal(reply.body.can_top_up, true);
  assert.deepEqual(
    [asked(blind), blind.fetched],
    [[ATTENTION_SQL, APPROVAL_SQL, READ_MODES_SQL], []],
    "a session without the balances key read a balance",
  );

  const broken = overview(queue, () => new Response("treasury host 10.0.0.7 refused", { status: 500 }));
  const down = await quietly(() => broken.get("attention", ["withdrawals:list", "custom:balances.read"]));
  assert.equal(down.status, 200, "payouts stay listed when the shortfall cannot be read");
  assert.equal(down.body.shortfalls, null);
  assert.equal(down.body.withdrawals.length, 1);
  assert.doesNotMatch(JSON.stringify(down.body), /10\.0\.0\.7/);
});

test("the funds codes are exactly the queue's waits for treasury funds", () => {
  const funds = PAYOUT_WAITING_CODES.filter(
    (code) => withdrawalView({ status: "queued", last_error: code }).reason === "Waiting for treasury funds",
  );
  assert.deepEqual([...TREASURY_FUNDS_CODES].sort(), funds.sort());
  assert.match(QUEUED_SQL, /status = 'queued'/);
  assert.match(
    QUEUED_SQL,
    /HAVING bool_or\(payout\.last_error = ANY \(\$1::text\[\]\)\s+OR \(payout\.amount > headroom\.fundable AND payout\.amount <= headroom\.covered\)\)/,
  );
  assert.match(QUEUED_SQL, /sum\(payout\.amount\)::text/);
});

test("a shortfall offers Top up to a holder of the key and names who to ask otherwise", () => {
  assert.equal(TOP_UP, "Top up");
  assert.equal(ASK_TO_TOP_UP, "Ask an admin to top up");
});

test("Latest answers each kind to its own list key, newest six, on this mode's networks, with no address", async () => {
  const net = "11111111-1111-4111-8111-111111111111";
  const h = overview((sql) => {
    if (sql === LATEST_NETWORKS_SQL) return [{ id: net, chain_name: "Bitcoin", network: "SIGNET" }];
    if (sql === LATEST_PAYMENTS_SQL) {
      return Array.from({ length: 8 }, (_, k) => ({
        id: `p${k}`,
        blockchain_id: net,
        symbol: "BTC",
        amount: "0.0012",
        state: "confirming",
        at: "2026-11-21T12:00:00Z",
        sender_address: "tb1qleak",
      }));
    }
    if (sql === LATEST_PAYOUTS_SQL) {
      return [
        {
          id: "w1",
          blockchain_id: net,
          chain_asset_id: "a1",
          status: "queued",
          amount: "0.0085",
          last_error: "treasury_funds_insufficient",
          at: "x",
        },
        {
          id: "w2",
          blockchain_id: net,
          chain_asset_id: "a1",
          status: "queued",
          amount: "1",
          last_error: "node_not_ready",
          at: "x",
        },
        {
          id: "w3",
          blockchain_id: net,
          chain_asset_id: "a1",
          status: "signing",
          amount: "1",
          last_error: "treasury_funds_insufficient",
          at: "x",
        },
      ];
    }
    return [{ id: "a1", symbol: "BTC" }];
  });
  for (const [route, key] of [
    ["latest/payments", "payments:list"],
    ["latest/payouts", "withdrawals:list"],
  ]) {
    const refused = await h.get(route, ["custom:balances.read", "payments:show", "withdrawals:show"]);
    assert.equal(refused.status, 403, route);
    assert.deepEqual(refused.body, { error: `Your role does not hold ${key}` });
  }
  assert.deepEqual(h.queries, [], "a refused caller reached the database");

  const payments = await h.get("latest/payments", ["payments:list"]);
  assert.equal(payments.status, 200);
  assert.equal(payments.headers["Cache-Control"], "no-store");
  assert.equal(payments.body.payments.length, LATEST_LIMIT);
  assert.deepEqual(Object.keys(payments.body.payments[0]).sort(), [
    "amount",
    "at",
    "chain_name",
    "id",
    "network",
    "network_id",
    "state",
    "symbol",
    "waiting_for_funds",
  ]);
  assert.doesNotMatch(JSON.stringify(payments.body), /tb1qleak/);
  assert.deepEqual(h.paramsOf(LATEST_NETWORKS_SQL), [false], "a testnet console reads testnet's networks");
  assert.deepEqual(h.paramsOf(LATEST_PAYMENTS_SQL), [[net]]);

  const payouts = await h.get("latest/payouts", ["withdrawals:list"]);
  assert.deepEqual(
    payouts.body.payouts.map((row: Row) => [row.id, row.symbol, row.waiting_for_funds]),
    [
      ["w1", "BTC", true],
      ["w2", "BTC", false],
      ["w3", "BTC", false],
    ],
  );
  for (const sql of [LATEST_PAYMENTS_SQL, LATEST_PAYOUTS_SQL]) {
    const select = sql.slice(0, sql.lastIndexOf("FROM"));
    assert.doesNotMatch(select, /address|hash|destination|sender|recipient|memo|tag/);
    assert.match(sql, /LIMIT 6/);
  }
});
