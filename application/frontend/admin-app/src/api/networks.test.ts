import test from "node:test";
import assert from "node:assert/strict";
import { FLOW_SQL, READ_MODES_SQL, flowWindow, initNetworksApi } from "./networks.js";
import { CONSOLE_API_BASE } from "./fiatless.js";

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";

function harness(query: (sql: string) => Promise<{ rows: Row[] }> = async () => ({ rows: [] })) {
  const routes = new Map<string, Handler>();
  const queried: Array<{ sql: string; params?: unknown[] }> = [];
  const authorized = new Set<Handler>();
  const order: string[] = [];
  const audited: Row[] = [];
  const app = {
    get: (path: string, handler: Handler) => {
      assert.ok(authorized.has(handler), `${path} bypassed AdminForth authorization`);
      routes.set(path, handler);
    },
    post: (path: string, handler: Handler) => {
      assert.ok(authorized.has(handler), `${path} bypassed AdminForth authorization`);
      routes.set(`POST ${path}`, handler);
    },
  };
  const admin = {
    express: {
      authorize: (handler: Handler) => {
        authorized.add(handler);
        return handler;
      },
    },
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
                query: async (sql: string, params?: unknown[]) => {
                  order.push("query");
                  queried.push({ sql, params });
                  return query(sql);
                },
              },
            },
          },
  };
  initNetworksApi(app as never, admin as never);
  const respond = () => {
    const captured = { status: 200, body: {} as any, headers: {} as Record<string, string> };
    const res = {
      status(code: number) {
        captured.status = code;
        return res;
      },
      json(body: unknown) {
        captured.body = body;
        return res;
      },
      setHeader(key: string, value: string) {
        captured.headers[key] = value;
        return res;
      },
    };
    return { captured, res };
  };
  async function get(route: string, permissions: string[], params: Record<string, string> = {}, query: Row = {}) {
    const { captured, res } = respond();
    await routes.get(`${CONSOLE_API_BASE}/networks/${route}`)!({ adminUser: { permissions }, params, query }, res);
    return captured;
  }
  async function post(route: string, permissions: string[], params: Record<string, string> = {}) {
    const { captured, res } = respond();
    const adminUser = {
      permissions,
      pk: "9f6c1d20-0000-4000-8000-000000000001",
      dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role: "operator" },
    };
    await routes.get(`POST ${CONSOLE_API_BASE}/networks/${route}`)!({ adminUser, params, query: {}, body: {} }, res);
    return captured;
  }
  return { get, post, queried, order, audited };
}

const READ = "custom:balances.read";

test("money in and out needs custom:balances.read before any query", async () => {
  const h = harness();
  const reply = await h.get(":networkId/flow", ["blockchains:list", "blockchains:show", "wallets:show"], {
    networkId: NETWORK,
  });
  assert.equal(reply.status, 403);
  assert.equal(reply.body.error, `Your role does not hold ${READ}`);
  assert.equal(h.queried.length, 0);
  // Positive half: refusing everybody would satisfy the assertions above.
  assert.equal((await h.get(":networkId/flow", [READ], { networkId: NETWORK })).status, 200);
});

test("money in and out reads the last 30 UTC days by default, and 1 to 90 on request", async () => {
  const day = {
    day: "2026-11-07",
    chain_asset_id: "a",
    symbol: "BTC",
    in_amount: "0.003",
    payments: 1,
    out_amount: "0",
    payouts: 0,
  };
  const h = harness(async () => ({ rows: [day] }));
  const reply = await h.get(":networkId/flow", [READ], { networkId: NETWORK });
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  const window = flowWindow(30);
  assert.deepEqual(reply.body, { ...window, flow: [day] });
  assert.equal(h.queried[0].sql, FLOW_SQL);
  assert.deepEqual(h.queried[0].params, [NETWORK, window.from, window.to]);

  for (const days of ["1", "90"]) {
    const asked = await h.get(":networkId/flow", [READ], { networkId: NETWORK }, { days });
    assert.equal(asked.status, 200, days);
    assert.deepEqual(asked.body.from, flowWindow(Number(days)).from);
  }
  for (const [params, query] of [
    [{ networkId: "not-a-uuid" }, {}],
    ...["0", "91", "100", "030", "1.5", "1e1", "-1", "", " 7", ["30", "30"]].map((days) => [
      { networkId: NETWORK },
      { days },
    ]),
  ] as const) {
    const refused = harness();
    const answer = await refused.get(":networkId/flow", [READ], params as Record<string, string>, query as Row);
    assert.equal(answer.status, 400, JSON.stringify(query));
    assert.equal(refused.queried.length, 0);
  }
});

test("a failed money in and out query is a state, never the database's words", async () => {
  const realError = console.error;
  console.error = () => {};
  try {
    const failing = harness(async () => {
      throw new Error("permission denied for view chain_asset_symbols");
    });
    const reply = await failing.get(":networkId/flow", [READ], { networkId: NETWORK });
    assert.equal(reply.status, 503);
    assert.deepEqual(reply.body, { error: "Money in and out is unavailable" });
  } finally {
    console.error = realError;
  }
});

test("the flow window counts whole UTC days, today last", () => {
  assert.deepEqual(flowWindow(30, new Date("2026-11-21T23:59:59.999Z")), { from: "2026-10-23", to: "2026-11-21" });
  assert.deepEqual(flowWindow(30, new Date("2026-11-22T00:00:00.000Z")), { from: "2026-10-24", to: "2026-11-22" });
  assert.deepEqual(flowWindow(1, new Date("2026-11-22T12:00:00Z")), { from: "2026-11-22", to: "2026-11-22" });
  assert.deepEqual(flowWindow(2, new Date("2026-01-01T00:30:00+01:00")), { from: "2025-12-30", to: "2025-12-31" });
});

test("money in is confirmed payments and money out confirmed payouts, per UTC day, named by their coin", () => {
  assert.match(
    FLOW_SQL,
    /FROM public\.customer_payments AS payment\s+WHERE payment\.blockchain_id = \$1::uuid AND payment\.state = 'confirmed'/,
  );
  // A merchant's payouts alone: a sweep or a gas top-up moves no money out.
  assert.match(
    FLOW_SQL,
    /FROM public\.withdrawals AS payout\s+WHERE payout\.blockchain_id = \$1::uuid AND payout\.kind = 'payout' AND payout\.status = 'confirmed'/,
  );
  assert.equal(FLOW_SQL.match(/AT TIME ZONE 'UTC'/g)?.length, 6);
  assert.match(FLOW_SQL, /JOIN public\.chain_asset_symbols AS asset ON asset\.chain_asset_id = moved\.chain_asset_id/);
  assert.doesNotMatch(FLOW_SQL, /address|\btokens\b/);
  for (const column of ["in_amount", "out_amount"]) assert.match(FLOW_SQL, new RegExp(`, 0\\)::text AS ${column}`));
});

test("network status needs blockchains:list before any query", async () => {
  const h = harness();
  const reply = await h.get("status", ["blockchains:show", "chain_sync_checkpoints:list", "custom:balances.read"]);
  assert.equal(reply.status, 403);
  assert.match(reply.body.error, /blockchains:list/);
  assert.equal(h.queried.length, 0);
});

test("network status reads the live checkpoint, the treasury history, and workers only with the checkpoint list key", async () => {
  const h = harness(async (sql) => ({
    rows: sql.includes("task_health") ? [{ task_name: "t" }] : [{ blockchain_id: NETWORK }],
  }));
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
    const reply = await harness(async () => {
      throw new Error("permission denied for column secret");
    }).get("status", ["*"]);
    assert.equal(reply.status, 503);
    assert.doesNotMatch(JSON.stringify(reply.body), /secret/);
  } finally {
    console.error = realError;
  }
});

test("the treasury needs wallets:show, a uuid, and withholds the address without its field key", async () => {
  const h = harness(async () => ({
    rows: [
      {
        wallet_id: "w",
        address: "protected-address",
        explorer_url: "https://etherscan.io/tx/{{tx_id}}",
        chain_code: "ethereum",
      },
    ],
  }));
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
  assert.deepEqual(h.queried[0].params, [NETWORK]);
  assert.match(h.queried[0].sql, /WHERE m\.blockchain_id = \$1/);
  // Its money comes from the custody read; the ledger view is no treasury balance.
  assert.doesNotMatch(h.queried[0].sql, /wallet_asset_balances|confirmed_amount/);
  assert.deepEqual(Object.keys(hidden.body).sort(), ["address", "chain_code", "explorer_url", "wallet_id"]);

  const visible = await h.get(route, ["wallets:show", "field:wallets.address"], { networkId: NETWORK });
  assert.equal(visible.body.address, "protected-address");
});

test("a network with no treasury answers empty, not an error", async () => {
  const reply = await harness().get(":networkId/treasury", ["*"], { networkId: NETWORK });
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body, { wallet_id: null, address: null, explorer_url: null, chain_code: null });
});

// A network its node's plan reads cheaply: the status read carries it, named, for the network page's warning.
test("network status carries each network read on a small node plan", async () => {
  const mode = {
    blockchain_id: NETWORK,
    network_name: "Tron",
    credits_per_second: 500,
    reason: "per_second_limit",
    check_requested_at: null,
  };
  const h = harness(async (sql) => ({ rows: sql === READ_MODES_SQL ? [mode] : [] }));
  const reply = await h.get("status", ["blockchains:list"]);
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body.read_modes, [mode]);
  assert.match(READ_MODES_SQL, /FROM public\.node_read_modes AS mode\s+JOIN public\.blockchains AS chain/);
  assert.doesNotMatch(READ_MODES_SQL, /check_requested_by/);
});

const CHECK = ":networkId/check-plan";

test("Check again takes the network door's key, writes its audit row first, then asks the api on the network's row", async () => {
  const h = harness(async () => ({ rows: [{ blockchain_id: NETWORK }] }));
  for (const permissions of [["blockchains:list", "blockchains:show", "custom:scanners.clear_halt"], []]) {
    const refused = await h.post(CHECK, permissions, { networkId: NETWORK });
    assert.equal(refused.status, 403);
    assert.deepEqual(refused.body, { error: "Your role does not hold custom:blockchains.configure" });
  }
  assert.deepEqual(h.order, []);
  assert.equal((await h.post(CHECK, ["custom:blockchains.configure"], { networkId: "not-a-uuid" })).status, 400);
  assert.deepEqual(h.order, []);

  const asked = await h.post(CHECK, ["custom:blockchains.configure"], { networkId: NETWORK });
  assert.equal(asked.status, 200);
  assert.deepEqual(asked.body, { requested: true });
  assert.deepEqual(h.order, ["audit", "query"]);
  const [row] = h.audited;
  assert.deepEqual(
    [row.action, row.actor_id, row.target_type, row.target_id],
    ["admin_console.blockchains.check_plan", "ops@example.com", "blockchain", NETWORK],
  );
  assert.match(
    h.queried[0].sql,
    /UPDATE public\.node_read_modes SET check_requested_at = clock_timestamp\(\), check_requested_by = \$2\s+WHERE blockchain_id = \$1/,
  );
  assert.deepEqual(h.queried[0].params, [NETWORK, "ops@example.com"]);
});

test("Check again on a network that reads in full has nothing to ask", async () => {
  const reply = await harness().post(CHECK, ["*"], { networkId: NETWORK });
  assert.equal(reply.status, 409);
  assert.match(reply.body.error, /reads in full/);
});
