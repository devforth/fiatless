import test from "node:test";
import assert from "node:assert/strict";
import { initQuarantineApi, RETURN_SQL, SET_ASIDE_SQL } from "./quarantine.js";
import { harness, quietly, session, type Fakes } from "./testHarness.js";

const CASE = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const PAYOUT = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";
const READ = "custom:balances.read";
const RETURN = "custom:lane_items.return";
const LIST = "GET /set-aside-items";
const RETRY = "POST /set-aside-items/:id/return";
const WAITING = {
  lane: "payout",
  item_id: PAYOUT,
  chain_asset_id: null,
  failure_code: "settlement_refused",
  consecutive_failures: 5,
};

const setAside = (query: Fakes["query"]) => harness(initQuarantineApi, { query });

const returning = (adminUser: unknown = session([RETURN]), id = CASE) => ({ adminUser, params: { id } });

// The case is waiting, and the delete takes it.
const waiting = (sql: string) => (sql === RETURN_SQL ? [{ id: CASE }] : [WAITING]);

test("the list reads only items waiting for an operator, newest first", async () => {
  const row = { id: CASE, ...WAITING, chain_name: "Tron", network: "TRON_TESTNET_NILE" };
  const h = setAside(() => [row]);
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
  const h = setAside(waiting);
  const reply = await h.call(RETRY, returning());
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body, { returned: CASE });
  assert.deepEqual(h.order, ["query", "audit", "query"], "the audit row must land before the delete");
  assert.equal(h.queries[1].sql, RETURN_SQL);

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
  const gone = setAside(() => []);
  const reply = await gone.call(RETRY, returning());
  assert.equal(reply.status, 409);
  // Plain words: no "lane" in what an operator reads.
  assert.equal(reply.body.error, "This item is already being retried, or does not exist");
  assert.deepEqual(gone.order, ["query"]);

  const raced = setAside((sql) => (sql === RETURN_SQL ? [] : [WAITING]));
  assert.equal((await raced.call(RETRY, returning())).status, 409);
  assert.deepEqual(raced.order, ["query", "audit", "query"]);
});

test("a malformed id reaches neither the audit trail nor the database", async () => {
  const h = setAside(waiting);
  for (const id of ["1 OR 1=1", "../audit_events", `${CASE}'`, ""]) {
    const reply = await h.call(RETRY, returning(session([RETURN]), id));
    assert.equal(reply.status, 400, id);
    assert.equal(reply.body.error, "Not a set-aside item id");
  }
  assert.deepEqual(h.order, []);
});

test("a failed query is a state, never the database's words", async () => {
  const h = setAside(() => {
    throw new Error("permission denied for table lane_item_quarantine");
  });
  const list = await quietly(() => h.call(LIST, { adminUser: session([READ]) }));
  const retry = await quietly(() => h.call(RETRY, returning()));
  for (const reply of [list, retry]) {
    assert.equal(reply.status, 503);
    assert.equal(reply.body.error, "Set-aside items are unavailable");
  }
});
