import assert from "node:assert/strict";
import test from "node:test";

import { HELD_PAYMENTS_SQL, initHeldPaymentsApi } from "./heldPayments.js";
import { harness, session } from "./testHarness.js";

const HOLD = "5b0f6c1e-7a52-4f0b-9c3d-2e8a41d7f690";
const LIST = "withdrawals:list";
const ADDRESS = "field:withdrawals.destination_address";
const TAG = "field:withdrawals.destination_tag";
const APPROVE = "custom:withdrawals.approve";
const POSITION = "2026-12-28 10:00:00.123456+00";
const row = (fields: Record<string, unknown> = {}) => ({
  id: HOLD,
  status: "needs_approval",
  reason: "over the limit for one payout",
  restored: true,
  amount: "12.5",
  destination_address: "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe",
  destination_tag: "7",
  created_at: "2026-12-28T10:00:00.123Z",
  position: POSITION,
  confirmed: true,
  tx_hash: "AB".repeat(32),
  customer: "8842",
  symbol: "XRP",
  chain_name: "XRP Ledger",
  network: "MAINNET",
  explorer_url: null,
  chain_code: "xrpl",
  ...fields,
});

test("the list asks for the filter's statuses after the cursor, and the next page starts after the last row shown", async () => {
  const h = harness(initHeldPaymentsApi, { query: () => Array.from({ length: 11 }, () => row()) });
  const read = (query: Record<string, string>) =>
    h.call("GET /held-payments", { query, adminUser: session([LIST, ADDRESS, TAG]) });
  const first = await read({});
  assert.equal(first.body.rows.length, 10);
  assert.equal(first.body.rows[0].restored, true);
  assert.equal(first.body.next, `${POSITION}_${HOLD}`);
  await read({ filter: "waiting", cursor: first.body.next });
  assert.deepEqual(
    h.queries.map(({ sql, params }) => [sql === HELD_PAYMENTS_SQL, params]),
    [
      [
        true,
        [
          ["waiting", "needs_approval", "sending", "returned", "released"],
          "infinity",
          "ffffffff-ffff-ffff-ffff-ffffffffffff",
        ],
      ],
      [true, [["waiting"], POSITION, HOLD]],
    ],
  );
  h.fakes.query = () => [row()];
  assert.equal((await read({})).body.next, null);
});

test("a filter or cursor nobody drew is refused before the database is asked", async () => {
  const h = harness(initHeldPaymentsApi);
  for (const query of [{ filter: "gone" }, { cursor: "x" }, { cursor: `now()_${HOLD}` }, { cursor: `${POSITION}_1` }]) {
    const { status } = await h.call("GET /held-payments", { query, adminUser: session([LIST]) });
    assert.equal(status, 400, JSON.stringify(query));
  }
});

test("a destination is withheld whole from a role that may not read its address or its tag", async () => {
  const h = harness(initHeldPaymentsApi, { query: () => [row()] });
  const seen = async (keys: string[]) =>
    (await h.call("GET /held-payments", { adminUser: session([LIST, ...keys]) })).body.rows[0].destination;
  assert.deepEqual(await seen([ADDRESS, TAG]), { address: "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe", tag: 7 });
  assert.equal(await seen([ADDRESS]), null);
  assert.equal(await seen([TAG]), null);
});

test("an answer is recorded before it is sent, and says what the person saw", async () => {
  const h = harness(initHeldPaymentsApi, {
    stepUp: true,
    backend: () => Response.json({ held_payment_id: HOLD, status: "sending" }),
  });
  const press = (door: string, body: Record<string, unknown>) =>
    h.call(`POST /held-payments/:id/${door}`, { params: { id: HOLD }, body, adminUser: session([APPROVE]) });
  const reason = "the shop named it";
  await press("release", { status: "waiting", reason });
  await press("send", { status: "needs_approval", reason, address: "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe", tag: "7" });
  assert.deepEqual(h.order, ["audit", "backend", "audit", "backend"]);
  const [released, sent] = h.fetched;
  assert.equal(released.path, `/api/v1/admin/held-payments/${HOLD}/decision`);
  assert.deepEqual(released.body, {
    decision: "release",
    status: "waiting",
    reason,
    console_audit_event_id: h.audited[0].id,
  });
  assert.deepEqual(sent.body, {
    decision: "send",
    destination: { address: "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe", tag: 7 },
    status: "needs_approval",
    reason,
    console_audit_event_id: h.audited[1].id,
  });
  assert.deepEqual(
    h.audited.map((entry) => [entry.action, entry.target_type, entry.target_id]),
    [
      ["admin_console.held_payments.release", "payment_hold", HOLD],
      ["admin_console.held_payments.send", "payment_hold", HOLD],
    ],
  );

  // A send with no address, or for a payment that no longer waits, reaches neither.
  for (const body of [
    { status: "waiting", reason },
    { status: "sending", reason, address: "T" },
    { status: "waiting", address: "T" },
  ]) {
    assert.equal((await press("send", body)).status, 400, JSON.stringify(body));
  }
  assert.equal(h.events.length, 4);
});
