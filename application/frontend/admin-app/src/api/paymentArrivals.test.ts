import test from "node:test";
import assert from "node:assert/strict";

import { ARRIVALS_SQL, initPaymentArrivalsApi } from "./paymentArrivals.js";
import { CONSOLE_API_BASE, useBackend } from "./fiatless.js";
import { arrivalsOf, PAYMENT_ARRIVALS_DOOR, paymentArrivalsRefusal } from "../../custom/shared/paymentArrivals.js";

const PAYMENT = "7c1e2d3f-4a5b-4c6d-8e7f-0a1b2c3d4e5f";
const ASSET = "3e2d1c0b-9a8f-4e7d-8c6b-5a4f3e2d1c0b";
const NETWORK = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";
const DOOR = "custom:unrequested_arrivals.decide";
const READ = "chain_transactions:list";
const LIST = `GET ${CONSOLE_API_BASE}/unrequested-arrivals`;
const GET = `GET ${CONSOLE_API_BASE}/transactions/:transactionId/unrequested-arrivals`;
const POST = `POST ${CONSOLE_API_BASE}/transactions/:transactionId/unrequested-arrivals`;

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

const session = (permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role: "security_admin" },
  permissions,
});
const valid = {
  chain_asset_id: ASSET,
  decision: "accept",
  incidents: 4,
  amount: "10",
  review: "0123456789abcdef",
  reason: "The merchant confirmed the airdrop",
};
const calling = (body: unknown, permissions = [DOOR], id = PAYMENT) => ({
  adminUser: session(permissions),
  params: { transactionId: id },
  body,
});

// Routes are captured, not served; `order` records whether the audit row, a query or the backend call came first.
function harness(
  audit: { ok: boolean; error?: string } = { ok: true },
  query: (sql: string, params: unknown[]) => Promise<{ rows: Row[] }> = async () => ({ rows: [] }),
) {
  const routes = new Map<string, Handler>();
  const order: string[] = [];
  const audited: Row[] = [];
  const queries: { sql: string; params: unknown[] }[] = [];
  const fetched: { url: string; method?: string; body?: string }[] = [];
  const app = {
    get: (path: string, handler: Handler) => routes.set(`GET ${path}`, handler),
    post: (path: string, handler: Handler) => routes.set(`POST ${path}`, handler),
  };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    resource: (id: string) => {
      if (id === "chain_transactions") {
        return {
          dataConnector: {
            client: {
              query: async (sql: string, params: unknown[]) => {
                order.push("query");
                queries.push({ sql, params });
                return query(sql, params);
              },
            },
          },
        };
      }
      assert.equal(id, "audit_events");
      return {
        create: async (row: Row) => {
          order.push("audit");
          audited.push(row);
          return audit;
        },
      };
    },
  };
  initPaymentArrivalsApi(app as never, admin as never);
  const fetchStub = async (url: string, init?: { method?: string; body?: string }) => {
    order.push("proxy");
    fetched.push({ url, method: init?.method, body: init?.body });
    return new Response(JSON.stringify({ status: "accepted" }), {
      status: 201,
      headers: { "content-type": "application/json" },
    });
  };
  async function call(route: string, req: Row) {
    const captured = { status: 200, body: undefined as unknown, headers: {} as Record<string, string> };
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
      send() {
        return res;
      },
      end() {
        return res;
      },
    };
    const realFetch = globalThis.fetch;
    globalThis.fetch = fetchStub as never;
    useBackend({ url: "http://localhost:8080", key: "console-service-key" });
    try {
      await routes.get(route)!({ query: {}, params: {}, body: {}, ...req }, res);
    } finally {
      globalThis.fetch = realFetch;
      useBackend(null);
    }
    return captured;
  }
  return { routes, order, audited, queries, fetched, call };
}

test("the list, the review and the decision are three routes under the console prefix", () => {
  assert.deepEqual([...harness().routes.keys()], [LIST, GET, POST]);
  assert.equal(PAYMENT_ARRIVALS_DOOR, DOOR);
});

test("the list needs chain_transactions:list before any query, and the decide key alone does not open it", async () => {
  const h = harness();
  for (const permissions of [[DOOR, "chain_transactions:show", "custom:balances.read", "audit_events:list"], []]) {
    const reply = await h.call(LIST, { adminUser: session(permissions) });
    assert.equal(reply.status, 403);
    assert.deepEqual(reply.body, { error: `Your role does not hold ${READ}` });
  }
  assert.deepEqual(h.order, []);

  // Positive half: refusing everybody would satisfy the assertions above.
  assert.equal((await h.call(LIST, { adminUser: session([READ]) })).status, 200);
  assert.equal((await h.call(LIST, { adminUser: session(["*"]) })).status, 200);
});

test("the list reads open arrivals by default, closed or all on request, for every network or one", async () => {
  const row = { transaction_id: PAYMENT, amount: "30.000000000000000001", addresses: 3, asked_for: ["SOL"] };
  const h = harness(undefined, async () => ({ rows: [row] }));
  const reply = await h.call(LIST, { adminUser: session([READ]) });
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(reply.body, { arrivals: [row] });
  assert.equal(h.queries[0].sql, ARRIVALS_SQL);
  assert.deepEqual(h.queries[0].params, ["open", null, false]);
  assert.deepEqual(h.order, ["query"], "a read writes no audit row and calls no backend");

  for (const state of ["closed", "all"]) {
    await h.call(LIST, { adminUser: session([READ]), query: { state, network_id: NETWORK } });
    assert.deepEqual(h.queries.at(-1)!.params, [state, NETWORK, false]);
  }
  for (const query of [{ state: "undecided" }, { state: ["open"] }, { network_id: "sol" }, { network_id: "" }]) {
    const refused = harness();
    assert.equal((await refused.call(LIST, { adminUser: session([READ]), query })).status, 400, JSON.stringify(query));
    assert.deepEqual(refused.order, []);
  }
});

test("the list names no customer address, and its decider only to a role that reads the audit trail", async () => {
  const h = harness();
  for (const [permissions, sees] of [
    [[READ], false],
    [[READ, "audit_events:list"], true],
    [["*"], true],
  ] as const) {
    await h.call(LIST, { adminUser: session([...permissions]) });
    assert.equal(h.queries.at(-1)!.params[2], sees, JSON.stringify(permissions));
  }
  assert.match(ARRIVALS_SQL, /CASE WHEN \$3::boolean THEN incident\.decided_by END AS decided_by/);
  assert.equal(ARRIVALS_SQL.match(/decided_by/g)?.length, 4, "decided_by is read only through the CASE");
  assert.doesNotMatch(ARRIVALS_SQL, /\baddress\b|deposit_wallets\b|\btokens\b/);
  // The wallets a row covers find what they asked for and go no further.
  const answered = ARRIVALS_SQL.slice(0, ARRIVALS_SQL.indexOf("FROM (\n"));
  assert.deepEqual(answered.match(/listed\.wallets/g), ["listed.wallets"]);
  assert.match(answered, /ANY \(listed\.wallets\)/);
});

test("a failed list query is a state, never the database's words", async () => {
  const h = harness(undefined, async () => {
    throw new Error("permission denied for table unrequested_arrival_payments");
  });
  const realError = console.error;
  console.error = () => {};
  try {
    const reply = await h.call(LIST, { adminUser: session([READ]) });
    assert.equal(reply.status, 503);
    assert.deepEqual(reply.body, { error: "Arrivals are unavailable" });
  } finally {
    console.error = realError;
  }
});

test("without its own key neither route reaches the audit trail or the backend", async () => {
  const h = harness();
  const others = [
    "chain_transactions:show",
    "custom:deposit_gaps.credit",
    "custom:treasury.count",
    "custom:balances.read",
  ];
  for (const permissions of [others, []]) {
    for (const route of [GET, POST]) {
      const reply = await h.call(route, calling(valid, permissions));
      assert.equal(reply.status, 403);
      assert.deepEqual(reply.body, { error: `Your role does not hold ${DOOR}` });
    }
  }
  assert.deepEqual(h.order, []);

  // Positive half: refusing everybody would satisfy the assertions above.
  assert.equal((await h.call(POST, calling(valid))).status, 201);
  assert.equal((await h.call(POST, calling(valid, ["*"]))).status, 201, "security_admin holds it through the wildcard");
});

test("the review is read from the backend for one transaction, and a malformed id goes nowhere", async () => {
  const h = harness();
  const reply = await h.call(GET, calling(undefined, [DOOR], PAYMENT.toUpperCase()));
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.equal(new URL(h.fetched[0].url).pathname, `/api/v1/admin/transactions/${PAYMENT}/unrequested-arrivals`);
  assert.equal(h.fetched[0].method, "GET");
  assert.deepEqual(h.order, ["proxy"], "a read writes no audit row");
  for (const id of [`${PAYMENT}/../../deposit-gaps`, "", "not-a-uuid"]) {
    assert.equal((await h.call(GET, calling(undefined, [DOOR], id))).status, 400, id);
  }
  assert.equal(h.fetched.length, 1);
});

test("the audit row comes first, names the person, and records what the backend binds the decision to", async () => {
  const h = harness();
  const reply = await h.call(
    POST,
    calling(
      { ...valid, reason: `  ${valid.reason}  `, console_audit_event_id: "forged", operator: "someone else" },
      [DOOR],
      PAYMENT.toUpperCase(),
    ),
  );
  assert.equal(reply.status, 201);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(h.order, ["audit", "proxy"], "the audit row must land before the backend call");

  const row = h.audited[0];
  assert.equal(row.action, "admin_console.unrequested_arrivals.decide");
  assert.equal(row.actor_id, "ops@example.com");
  assert.equal(row.target_type, "chain_transaction");
  assert.equal(row.target_id, PAYMENT);
  const recorded = {
    chain_asset_id: ASSET,
    decision: "accept",
    incidents: 4,
    amount: "10",
    review: "0123456789abcdef",
    reason: valid.reason,
  };
  assert.deepEqual(row.after_state, recorded);

  assert.equal(new URL(h.fetched[0].url).pathname, `/api/v1/admin/transactions/${PAYMENT}/unrequested-arrivals`);
  assert.equal(h.fetched[0].method, "POST");
  // The backend refuses unknown fields: nothing else the browser sent rides along, and it names the asset asset_id.
  const { chain_asset_id: asset_id, ...decided } = recorded;
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), { asset_id, ...decided, console_audit_event_id: row.id });
});

test("a malformed decision reaches neither the audit trail nor the backend", async () => {
  const h = harness();
  for (const [id, body] of [
    [PAYMENT, { ...valid, decision: "credit" }],
    [PAYMENT, { ...valid, chain_asset_id: "usdt" }],
    [PAYMENT, { ...valid, incidents: 0 }],
    [PAYMENT, { ...valid, incidents: "4" }],
    [PAYMENT, { ...valid, incidents: 1.5 }],
    [PAYMENT, { ...valid, amount: "0" }],
    [PAYMENT, { ...valid, amount: 10 }],
    [PAYMENT, { ...valid, review: "0123456789ABCDEF" }],
    [PAYMENT, { ...valid, review: "0123" }],
    [PAYMENT, { ...valid, reason: "" }],
    [PAYMENT, { ...valid, reason: "line\nbreak" }],
    [PAYMENT, null],
    [`${PAYMENT}/../../deposit-gaps`, valid],
    ["", valid],
  ] as const) {
    const reply = await h.call(POST, calling(body, [DOOR], id));
    assert.equal(reply.status, 400, JSON.stringify([id, body]));
  }
  assert.deepEqual(h.order, []);
});

test("a failed audit write stops the decision", async () => {
  const h = harness({ ok: false, error: "disk full" });
  const reply = await h.call(POST, calling(valid));
  assert.equal(reply.status, 503);
  assert.deepEqual(h.order, ["audit"]);
});

test("the panel shows only a well-formed review, and a refusal as the backend worded it", () => {
  const row = {
    chain_asset_id: ASSET,
    symbol: "USDC",
    incidents: 2,
    amount: "12",
    review: "0123456789abcdef",
    shared: 1,
    shared_amount: "5",
  };
  assert.deepEqual(arrivalsOf({ arrivals: [row] }), [row]);
  assert.deepEqual(arrivalsOf({ arrivals: [] }), []);
  for (const broken of [
    { ...row, incidents: 0 },
    { ...row, review: "zz" },
    { ...row, amount: "-1" },
    { ...row, chain_asset_id: "x" },
  ]) {
    assert.equal(arrivalsOf({ arrivals: [broken] }), null, JSON.stringify(broken));
  }
  assert.equal(arrivalsOf(null), null);

  assert.equal(
    paymentArrivalsRefusal(409, {
      error: { code: "arrival_changed", message: "2 incidents hold 19 USDC undecided now" },
    }),
    "Nothing was decided: 2 incidents hold 19 USDC undecided now",
  );
  assert.equal(paymentArrivalsRefusal(400, { error: "bad" }), "bad");
  assert.equal(paymentArrivalsRefusal(500, null), "The request failed with status 500");
});
