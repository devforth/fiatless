import test from "node:test";
import assert from "node:assert/strict";
import { initQuarantineApi, RETURN_SQL, SET_ASIDE_SQL } from "./quarantine.js";
import { CONSOLE_API_BASE } from "./fiatless.js";

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

const CASE = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const PAYOUT = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";
const READ = "custom:balances.read";
const RETURN = "custom:lane_items.return";
const LIST = `GET ${CONSOLE_API_BASE}/set-aside-items`;
const RETRY = `POST ${CONSOLE_API_BASE}/set-aside-items/:id/return`;
const WAITING = {
  lane: "payout",
  item_id: PAYOUT,
  chain_asset_id: null,
  failure_code: "settlement_refused",
  consecutive_failures: 5,
};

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
                  order.push(sql === RETURN_SQL ? "return" : "read");
                  queries.push({ sql, params });
                  return query(sql, params);
                },
              },
            },
          },
  };
  initQuarantineApi(app as never, admin as never);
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

const returning = (adminUser: unknown = session([RETURN]), id = CASE) => ({ adminUser, params: { id } });

// The case is waiting, and the delete takes it.
const waiting = async (sql: string) => ({ rows: sql === RETURN_SQL ? [{ id: CASE }] : [WAITING] });

async function quietly<T>(run: () => Promise<T>): Promise<T> {
  const realError = console.error;
  console.error = () => {};
  try {
    return await run();
  } finally {
    console.error = realError;
  }
}

test("the set-aside routes are exactly two, under the console prefix", () => {
  assert.deepEqual([...harness().routes.keys()].sort(), [LIST, RETRY].sort());
});

test("each route refuses before any audit or query without its own key", async () => {
  const h = harness(waiting);
  const list = await h.call(LIST, { adminUser: session([RETURN]) });
  assert.equal(list.status, 403);
  assert.equal(list.body.error, `Your role does not hold ${READ}`);
  // Seeing what waits is not returning it: merchant and observer hold only the list.
  const retry = await h.call(RETRY, returning(session([READ, "withdrawals:list", "custom:withdrawals.create"])));
  assert.equal(retry.status, 403);
  assert.equal(retry.body.error, `Your role does not hold ${RETURN}`);
  assert.deepEqual(h.order, []);

  // Positive half: refusing everybody would satisfy the assertions above.
  assert.equal((await h.call(LIST, { adminUser: session([READ]) })).status, 200);
  assert.equal((await h.call(RETRY, returning())).status, 200);
});

test("the list reads only items waiting for an operator, newest first", async () => {
  const row = { id: CASE, ...WAITING, chain_name: "Tron", network: "TRON_TESTNET_NILE" };
  const h = harness(async () => ({ rows: [row] }));
  const reply = await h.call(LIST, { adminUser: session([READ]) });
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(reply.body, { items: [row] });
  assert.equal(h.queries[0].sql, SET_ASIDE_SQL);
  assert.match(SET_ASIDE_SQL, /FROM public\.lane_item_quarantine AS q/);
  assert.match(SET_ASIDE_SQL, /WHERE q\.quarantined_at IS NOT NULL/);
  assert.match(SET_ASIDE_SQL, /ORDER BY q\.quarantined_at DESC, q\.id\s+LIMIT 100/);
});

test("returning records the person and the item first, then deletes that one waiting case", async () => {
  const h = harness(waiting);
  const reply = await h.call(RETRY, returning());
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body, { returned: CASE });
  assert.deepEqual(h.order, ["read", "audit", "return"], "the audit row must land before the delete");

  assert.equal(h.audited.length, 1);
  const row = h.audited[0];
  assert.equal(row.action, "admin_console.lane_items.return");
  assert.equal(row.actor_id, "ops@example.com");
  assert.equal(row.target_type, "lane_item_quarantine");
  assert.equal(row.target_id, CASE);
  assert.deepEqual(row.before_state, WAITING);

  assert.deepEqual(
    h.queries.map((query) => query.params),
    [[CASE], [CASE]],
  );
  // Only a waiting case is deleted: a run still counting belongs to its lane.
  assert.match(RETURN_SQL, /^DELETE FROM public\.lane_item_quarantine WHERE id = \$1 AND quarantined_at IS NOT NULL/);
});

test("a case no longer waiting is neither audited nor deleted, and a raced one is reported", async () => {
  const gone = harness(async () => ({ rows: [] }));
  const reply = await gone.call(RETRY, returning());
  assert.equal(reply.status, 409);
  // Plain words: no "lane" in what an operator reads (CONSOLE-8).
  assert.equal(reply.body.error, "This item is already being retried, or does not exist");
  assert.deepEqual(gone.order, ["read"]);

  const raced = harness(async (sql) => ({ rows: sql === RETURN_SQL ? [] : [WAITING] }));
  assert.equal((await raced.call(RETRY, returning())).status, 409);
  assert.deepEqual(raced.order, ["read", "audit", "return"]);
});

test("a malformed id reaches neither the audit trail nor the database", async () => {
  const h = harness(waiting);
  for (const id of ["1 OR 1=1", "../audit_events", `${CASE}'`, ""]) {
    const reply = await h.call(RETRY, returning(session([RETURN]), id));
    assert.equal(reply.status, 400, id);
    assert.equal(reply.body.error, "Not a set-aside item id");
  }
  assert.deepEqual(h.order, []);
});

test("a return the audit trail cannot record, or cannot attribute, is not made", async () => {
  const refused = harness(waiting, { ok: false, error: "audit_events is full" });
  const reply = await refused.call(RETRY, returning());
  assert.equal(reply.status, 503);
  assert.match(reply.body.error, /^This change could not be recorded/);
  assert.deepEqual(refused.order, ["read", "audit"]);

  const nameless = harness(waiting);
  const anonymous = await nameless.call(RETRY, returning({ permissions: [RETURN] }));
  assert.equal(anonymous.status, 503);
  assert.match(anonymous.body.error, /unattributed/);
  assert.deepEqual(nameless.order, ["read"]);
});

test("a failed query is a state, never the database's words", async () => {
  const h = harness(async () => {
    throw new Error("permission denied for table lane_item_quarantine");
  });
  const list = await quietly(() => h.call(LIST, { adminUser: session([READ]) }));
  const retry = await quietly(() => h.call(RETRY, returning()));
  for (const reply of [list, retry]) {
    assert.equal(reply.status, 503);
    assert.equal(reply.body.error, "Set-aside items are unavailable");
  }
});
