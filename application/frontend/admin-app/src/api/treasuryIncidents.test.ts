import test from "node:test";
import assert from "node:assert/strict";
import { acknowledgementReason, INCIDENTS_SQL, initTreasuryIncidentsApi } from "./treasuryIncidents.js";
import { CONSOLE_API_BASE } from "./fiatless.js";

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

const INCIDENT = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const NETWORK = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";
const READ = "custom:balances.read";
const ACKNOWLEDGE = "custom:treasury_incidents.acknowledge";
const LIST = `GET ${CONSOLE_API_BASE}/treasury-incidents`;
const ACK = `POST ${CONSOLE_API_BASE}/treasury-incidents/:id/acknowledge`;

const session = (permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role: "operator" },
  permissions,
});

// The pg client and the audit trail are fakes; `order` records which of them ran, and when.
function harness(
  query: (sql: string, params: unknown[]) => Promise<{ rows: Row[] }> = async () => ({ rows: [] }),
  audit: { ok: boolean; error?: string } = { ok: true },
) {
  const routes = new Map<string, Handler>();
  const order: string[] = [];
  const queries: { sql: string; params: unknown[] }[] = [];
  const audited: Row[] = [];
  const app = {
    get: (path: string, handler: Handler) => routes.set(`GET ${path}`, handler),
    post: (path: string, handler: Handler) => routes.set(`POST ${path}`, handler),
  };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    resource: (id: string) =>
      id === "audit_events"
        ? {
            create: async (row: Row) => {
              order.push("audit");
              audited.push(row);
              return audit;
            },
          }
        : {
            dataConnector: {
              client: {
                query: async (sql: string, params: unknown[] = []) => {
                  order.push("query");
                  queries.push({ sql, params });
                  return query(sql, params);
                },
              },
            },
          },
  };
  initTreasuryIncidentsApi(app as never, admin as never);
  async function call(route: string, req: Row) {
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
    await routes.get(route)!({ query: {}, params: {}, body: {}, ...req }, res);
    return captured;
  }
  return { routes, order, queries, audited, call };
}

const acknowledging = (reason: unknown, adminUser: unknown = session([ACKNOWLEDGE]), id = INCIDENT) => ({
  adminUser,
  params: { id },
  body: { reason },
});

const opened = async () => ({ rows: [{ id: INCIDENT, acknowledged_by: "ops@example.com" }] });

async function quietly<T>(run: () => Promise<T>): Promise<T> {
  const realError = console.error;
  console.error = () => {};
  try {
    return await run();
  } finally {
    console.error = realError;
  }
}

test("the incident routes are exactly two, under the console prefix", () => {
  assert.deepEqual([...harness().routes.keys()].sort(), [LIST, ACK].sort());
});

test("each route refuses before any audit or query without its own key", async () => {
  const h = harness(opened);
  const list = await h.call(LIST, { adminUser: session([ACKNOWLEDGE, "wallets:show", "wallet_transactions:show"]) });
  assert.equal(list.status, 403);
  assert.equal(list.body.error, `Your role does not hold ${READ}`);
  // Reading incidents is not acknowledging them: the observer's and merchant's key opens only the list.
  const ack = await h.call(
    ACK,
    acknowledging("seen", session([READ, "withdrawals:list", "custom:withdrawals.create"])),
  );
  assert.equal(ack.status, 403);
  assert.equal(ack.body.error, `Your role does not hold ${ACKNOWLEDGE}`);
  assert.deepEqual(h.order, []);

  // Positive half: refusing everybody would satisfy the assertions above.
  assert.equal((await h.call(LIST, { adminUser: session([READ]) })).status, 200);
  assert.equal((await h.call(ACK, acknowledging("seen"))).status, 200);
});

test("open incidents are read with exact amounts, newest first, for every network or one", async () => {
  const row = { id: INCIDENT, amount: "-100.000000000000000001", symbol: "TRX", tx_hash: "ab".repeat(32) };
  const h = harness(async () => ({ rows: [row] }));
  const all = await h.call(LIST, { adminUser: session([READ]) });
  assert.equal(all.status, 200);
  assert.equal(all.headers["Cache-Control"], "no-store");
  assert.deepEqual(all.body, { incidents: [row] });
  // Open by default, and no acknowledger for a role that cannot read the audit trail.
  assert.deepEqual(h.queries[0].params, [null, "open", false]);

  const sql = h.queries[0].sql;
  assert.equal(sql, INCIDENTS_SQL);
  assert.match(sql, /FROM public\.treasury_incidents/);
  assert.match(sql, /\(\$2::text = 'open'\) = \(i\.acknowledged_at IS NULL\)/);
  assert.match(sql, /i\.amount::text/);
  assert.match(sql, /FROM public\.wallet_transactions AS movement/);
  assert.match(sql, /movement\.chain_transaction_id = i\.chain_transaction_id/);
  assert.match(sql, /ORDER BY i\.detected_at DESC, i\.id\s+LIMIT 100/);

  const one = await h.call(LIST, { adminUser: session([READ]), query: { network_id: NETWORK } });
  assert.equal(one.status, 200);
  assert.deepEqual(h.queries[1].params, [NETWORK, "open", false]);
  assert.match(sql, /\$1::uuid IS NULL OR i\.blockchain_id = \$1::uuid/);
});

test("closed and all incidents are read on request, each with its block, reason and acknowledgement", async () => {
  const h = harness();
  for (const [state, want] of [
    ["closed", "closed"],
    ["all", "all"],
    ["open", "open"],
  ] as const) {
    const reply = await h.call(LIST, { adminUser: session([READ]), query: { state } });
    assert.equal(reply.status, 200, state);
    assert.equal(h.queries.at(-1)!.params[1], want);
  }
  for (const column of [
    "tx.inclusion_position::text AS block",
    "i.acknowledged_at",
    "i.acknowledgement_reason AS reason",
  ]) {
    assert.ok(INCIDENTS_SQL.includes(column), column);
  }
  assert.match(INCIDENTS_SQL, /\$2::text = 'all' OR/);

  for (const state of ["OPEN", "", "acknowledged", ["open", "all"], "open' OR 1=1"]) {
    const refused = harness();
    const reply = await refused.call(LIST, { adminUser: session([READ]), query: { state } });
    assert.equal(reply.status, 400, JSON.stringify(state));
    assert.equal(reply.body.error, "State must be open, closed or all");
    assert.deepEqual(refused.order, []);
  }
});

test("the acknowledger's email reaches only a role that reads the audit trail", async () => {
  const h = harness();
  for (const [permissions, sees] of [
    [[READ], false],
    [[READ, "audit_events:show", "admin_users:list"], false],
    [[READ, "audit_events:list"], true],
    [["*"], true],
  ] as const) {
    await h.call(LIST, { adminUser: session([...permissions]) });
    assert.equal(h.queries.at(-1)!.params[2], sees, JSON.stringify(permissions));
  }
  // Withheld in the query itself, so the value never leaves the database.
  assert.match(INCIDENTS_SQL, /CASE WHEN \$3::boolean THEN i\.acknowledged_by END AS acknowledged_by/);
  assert.equal(INCIDENTS_SQL.match(/acknowledged_by/g)?.length, 2);
});

test("a malformed network id is refused before the database", async () => {
  const h = harness();
  for (const network_id of ["tron' OR 1=1", "", [NETWORK, NETWORK]]) {
    const reply = await h.call(LIST, { adminUser: session([READ]), query: { network_id } });
    assert.equal(reply.status, 400, JSON.stringify(network_id));
  }
  assert.deepEqual(h.order, []);
});

test("acknowledging records the person first, then updates that one open row", async () => {
  const h = harness(opened);
  const reply = await h.call(ACK, acknowledging("  Our old deployment paid this out  "));
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body, { incident: { id: INCIDENT, acknowledged_by: "ops@example.com" } });
  assert.deepEqual(h.order, ["audit", "query"], "the audit row must land before the update");

  assert.equal(h.audited.length, 1);
  const row = h.audited[0];
  assert.equal(row.action, "admin_console.treasury_incidents.acknowledge");
  assert.equal(row.actor_type, "admin_user");
  assert.equal(row.actor_id, "ops@example.com");
  assert.equal(row.target_type, "treasury_incident");
  assert.equal(row.target_id, INCIDENT);
  assert.deepEqual(row.after_state, {
    acknowledgement_reason: "Our old deployment paid this out",
    paid_no_payout: false,
  });

  const { sql, params } = h.queries[0];
  assert.deepEqual(params, [INCIDENT, "ops@example.com", "Our old deployment paid this out", false]);
  assert.match(sql, /UPDATE public\.treasury_incidents/);
  assert.match(sql, /WHERE id = \$1\s+AND acknowledged_at IS NULL/);
  // The console's grant covers these four columns and nothing else.
  const assigned = [...(sql.match(/SET([\s\S]*?)WHERE/)?.[1] ?? "").matchAll(/(\w+)\s*=/g)].map((match) => match[1]);
  assert.deepEqual(assigned, ["acknowledged_at", "acknowledged_by", "acknowledgement_reason", "paid_no_payout"]);
});

// "No, it paid no payout" sends the payouts the transfer paid exactly, as the release door does: that door's key too.
test("answering that a transfer paid no payout takes the release key, and is recorded with the acknowledgement", async () => {
  const no = (keys: string[]) => ({
    ...acknowledging("an invoice paid by hand"),
    adminUser: session(keys),
    body: { reason: "an invoice paid by hand", paid_no_payout: true },
  });
  const refused = harness(opened);
  const denied = await refused.call(ACK, no([ACKNOWLEDGE]));
  assert.equal(denied.status, 403);
  assert.deepEqual(refused.order, [], "a refused answer reached the audit trail or the database");

  const h = harness(opened);
  const reply = await h.call(ACK, no([ACKNOWLEDGE, "custom:payouts.release_repeated"]));
  assert.equal(reply.status, 200);
  assert.deepEqual(h.audited[0].after_state, {
    acknowledgement_reason: "an invoice paid by hand",
    paid_no_payout: true,
  });
  assert.deepEqual(h.queries[0].params, [INCIDENT, "ops@example.com", "an invoice paid by hand", true]);

  for (const answer of ["yes", 1, "true"]) {
    const odd = harness(opened);
    const malformed = await odd.call(ACK, { ...acknowledging("x"), body: { reason: "x", paid_no_payout: answer } });
    assert.equal(malformed.status, 400, JSON.stringify(answer));
    assert.deepEqual(odd.order, []);
  }
});

test("an incident that is no longer open is not rewritten, and the operator is told so", async () => {
  const h = harness(async () => ({ rows: [] }));
  const reply = await h.call(ACK, acknowledging("seen twice"));
  assert.equal(reply.status, 409);
  assert.equal(reply.body.error, "This incident is already acknowledged, or does not exist");
  // Written before the update, as at every door: an over-recorded attempt beats an unrecorded change.
  assert.deepEqual(h.order, ["audit", "query"]);
});

test("the reason is required, trimmed, and one printable line of at most 200 characters", async () => {
  const h = harness(opened);
  const refused = [
    undefined,
    null,
    42,
    "",
    "   ",
    "two\nlines",
    "a\ttab",
    "x".repeat(201),
    "я".repeat(201),
    // A bidi override, a zero-width space, a lone surrogate (not UTF-8): the backend's rule refuses each.
    "paid \u202etuo\u202c",
    "\u200bok\u200b",
    "half \ud83d a pair",
    // A line or paragraph separator, an unassigned code point, and reasons a reader sees as blank.
    "first\u2028second",
    "first\u2029second",
    "x\u0378y",
    "\u2800",
    "\u3164",
    "\ufe0f",
  ];
  for (const reason of refused) {
    const reply = await h.call(ACK, acknowledging(reason));
    assert.equal(reply.status, 400, JSON.stringify(reason));
    assert.equal(reply.body.error, "A reason is required: 1 to 200 printable characters");
  }
  const bodyless = await h.call(ACK, { adminUser: session([ACKNOWLEDGE]), params: { id: INCIDENT }, body: undefined });
  assert.equal(bodyless.status, 400);
  assert.deepEqual(h.order, [], "a refused reason reached the audit trail or the database");

  assert.equal(acknowledgementReason(`  ${"x".repeat(200)}  `), "x".repeat(200));
  assert.equal(acknowledgementReason("Nile faucet top-up, expected"), "Nile faucet top-up, expected");
  // Characters, as the backend counts them: 200 Cyrillic letters, and 200 emoji of two UTF-16 units each.
  assert.equal(acknowledgementReason("я".repeat(200)), "я".repeat(200));
  assert.equal(acknowledgementReason("💸".repeat(200)), "💸".repeat(200));
});

test("a malformed incident id reaches neither the audit trail nor the database", async () => {
  const h = harness(opened);
  for (const id of ["1 OR 1=1", "../audit_events", `${INCIDENT}'`, ""]) {
    const reply = await h.call(ACK, acknowledging("seen", session([ACKNOWLEDGE]), id));
    assert.equal(reply.status, 400, id);
    assert.equal(reply.body.error, "Not an incident id");
  }
  assert.deepEqual(h.order, []);
});

test("an acknowledgement the audit trail cannot record, or cannot attribute, is not made", async () => {
  const refused = harness(opened, { ok: false, error: "audit_events is full" });
  const reply = await refused.call(ACK, acknowledging("seen"));
  assert.equal(reply.status, 503);
  assert.match(reply.body.error, /^This change could not be recorded/);
  assert.deepEqual(refused.order, ["audit"]);

  const nameless = harness(opened);
  const anonymous = await nameless.call(ACK, acknowledging("seen", { permissions: [ACKNOWLEDGE] }));
  assert.equal(anonymous.status, 503);
  assert.match(anonymous.body.error, /unattributed/);
  assert.deepEqual(nameless.order, []);
});

test("a failed query is a state, never the database's words", async () => {
  const h = harness(async () => {
    throw new Error("permission denied for column kind");
  });
  const list = await quietly(() => h.call(LIST, { adminUser: session([READ]) }));
  const ack = await quietly(() => h.call(ACK, acknowledging("seen")));
  for (const reply of [list, ack]) {
    assert.equal(reply.status, 503);
    assert.equal(reply.body.error, "Treasury incidents are unavailable");
  }
});
