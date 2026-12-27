import test from "node:test";
import assert from "node:assert/strict";

import { initDepositGapsApi, OUTFLOW_SQL, outflowOf } from "./depositGaps.js";
import { harness, quietly, session, type Fakes, type Row } from "./testHarness.js";
import { depositGapCreditRefusal, offersDepositGapCredit } from "../../custom/shared/depositGapCredit.js";

const GAP = "4f0b8d2e-6a71-4c95-8e3d-1b2a9c7f5e60";
const DOOR = "custom:deposit_gaps.credit";
const ROUTE = "POST /deposit-gaps/:id/credit";
const OUTFLOW = "GET /deposit-gaps/:id/outflow";
const SHOW = "deposit_gaps:show";
const HASH = "0x9c1d2e3f4a5b6c7d8e9f00112233445566778899aabbccddeeff001122334455";

const valid = {
  expected_delta: "0.25",
  reason: "Internal transfer found on the explorer",
  tx_hash: HASH,
  typed_amount: "0.25",
};
const crediting = (body: unknown, permissions = [DOOR], id = GAP) => ({
  adminUser: session(permissions),
  params: { id },
  body,
});

const gaps = (query?: Fakes["query"]) =>
  harness(initDepositGapsApi, { query, backend: () => Response.json({ id: GAP }, { status: 201 }) });

test("the outflow reads one gap's row by id, writes nothing, and a malformed id goes nowhere", async () => {
  const h = gaps(() => [{ credit_id: null, tx_hash: HASH, block: "4", block_time: "t" }]);
  const reply = await h.call(OUTFLOW, { adminUser: session([SHOW]), params: { id: GAP.toUpperCase() } });
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.equal(h.queries[0].sql, OUTFLOW_SQL);
  assert.deepEqual(h.queries[0].params, [GAP.toUpperCase()]);
  assert.deepEqual(h.order, ["query"]);
  assert.match(OUTFLOW_SQL, /FROM public\.deposit_gap_outflows\s+WHERE deposit_gap_id = \$1/);
  assert.doesNotMatch(OUTFLOW_SQL, /address/);
  for (const id of [`${GAP}/../credit`, "", "gap-1"]) {
    const refused = gaps();
    assert.equal((await refused.call(OUTFLOW, { adminUser: session([SHOW]), params: { id } })).status, 400, id);
    assert.deepEqual(refused.order, []);
  }
  const missing = await gaps(() => []).call(OUTFLOW, { adminUser: session([SHOW]), params: { id: GAP } });
  assert.equal(missing.status, 404);
});

const CREDIT = "7a3c2e10-5b4d-4e6f-8a9b-0c1d2e3f4a5b";
const credit = (fields: Row) => ({
  credit_id: CREDIT,
  credit_amount: "0.25",
  credit_tx_hash: HASH,
  credited_at: "2026-12-01T10:00:00Z",
  gap_after: "0",
  tx_hash: null,
  block: null,
  block_time: null,
  lost: "0",
  ...fields,
});

test("the outflow names the likeliest cause, and lists the address's credits with what each leaves, the nearest first", () => {
  const listed = { id: CREDIT, amount: "0.25", tx_hash: HASH, at: "2026-12-01T10:00:00Z", gap_after: "0" };
  assert.deepEqual(outflowOf([credit({}), credit({ credit_id: "2", credit_tx_hash: null, gap_after: "0.75" })]), {
    kind: "counted_twice",
    tx_hash: HASH,
    block: null,
    time: null,
    lost: null,
    credits: [listed, { ...listed, id: "2", tx_hash: null, gap_after: "0.75" }],
  });
  // A credit of another amount may cover the excess, or not: it is offered, and nothing is claimed.
  const other = outflowOf([credit({ gap_after: "-0.1" })]);
  assert.deepEqual([other.kind, other.tx_hash, other.credits.length], ["ledger_counts_more", null, 1]);
  // Money left by the readings: the credit that is the excess may be right, so only the loss is claimed.
  const left = outflowOf([credit({ lost: "0.1" })]);
  assert.deepEqual([left.kind, left.tx_hash, left.lost, left.credits.length], ["ledger_counts_more", null, "0.1", 1]);
  // The door refuses to take a credit back beside a spend the ledger never debited: none is offered.
  assert.deepEqual(outflowOf([credit({ tx_hash: "0xother", block: "9", block_time: "t" })]), {
    kind: "spent_outside",
    tx_hash: "0xother",
    block: "9",
    time: "t",
    lost: null,
    credits: [],
  });
  assert.deepEqual(outflowOf([{ credit_id: null, credit_tx_hash: null, tx_hash: null, lost: "0" }]), {
    kind: "ledger_counts_more",
    tx_hash: null,
    block: null,
    time: null,
    lost: null,
    credits: [],
  });
});

const REVERSE = "POST /deposit-gaps/:id/reverse-credit";
const taking = { credit_id: CREDIT, expected_excess: "0.25", reason: "The decoder recorded the same transfer" };

test("taking a credit back: the audit row comes first and names the alarm, the credit and the excess the person saw", async () => {
  const h = gaps();
  const forged = {
    ...taking,
    credit_id: CREDIT.toUpperCase(),
    reason: `  ${taking.reason} `,
    operator: "someone else",
  };
  const reply = await h.call(REVERSE, crediting(forged, [DOOR], GAP.toUpperCase()));
  assert.equal(reply.status, 201);
  assert.deepEqual(h.order, ["audit", "backend"], "the audit row must land before the backend call");
  const [row] = h.audited;
  assert.deepEqual(
    [row.action, row.actor_id, row.target_type, row.target_id],
    ["admin_console.deposit_gaps.reverse_credit", "ops@example.com", "deposit_gap_incident", GAP],
  );
  assert.deepEqual(row.after_state, taking);
  assert.equal(h.fetched[0].path, `/api/v1/admin/deposit-gaps/${GAP}/reverse-credit`);
  assert.deepEqual(h.fetched[0].body, { ...taking, console_audit_event_id: row.id });
});

test("a malformed request to take a credit back reaches neither the audit trail nor the backend, nor does one without the key", async () => {
  const h = gaps();
  for (const [id, body] of [
    [GAP, { ...taking, credit_id: undefined }],
    [GAP, { ...taking, credit_id: `${CREDIT}/..` }],
    [GAP, { ...taking, expected_excess: "0" }],
    [GAP, { ...taking, expected_excess: "-0.25" }],
    [GAP, { ...taking, expected_excess: 0.25 }],
    [GAP, { ...taking, reason: "" }],
    [GAP, { ...taking, reason: "line\nbreak" }],
    [GAP, null],
    [`${GAP}/../../treasury/counts`, taking],
  ] as const)
    assert.equal((await h.call(REVERSE, crediting(body, [DOOR], id))).status, 400, JSON.stringify([id, body]));
  assert.equal((await h.call(REVERSE, crediting(taking, [SHOW]))).status, 403);
  assert.deepEqual(h.order, []);
});

test("a failed outflow query is a state, never the database's words", async () => {
  const h = gaps(() => {
    throw new Error("permission denied for view deposit_gap_outflows");
  });
  const reply = await quietly(() => h.call(OUTFLOW, { adminUser: session([SHOW]), params: { id: GAP } }));
  assert.equal(reply.status, 503);
  assert.deepEqual(reply.body, { error: "The gap's transaction is unavailable" });
});

test("the audit row comes first, names the person, and records what the backend binds the credit to", async () => {
  const h = gaps();
  const reply = await h.call(
    ROUTE,
    crediting(
      { ...valid, reason: `  ${valid.reason}  `, console_audit_event_id: "forged", operator: "someone else" },
      [DOOR],
      GAP.toUpperCase(),
    ),
  );
  assert.equal(reply.status, 201);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(h.order, ["audit", "backend"], "the audit row must land before the backend call");

  const row = h.audited[0];
  assert.equal(row.action, "admin_console.deposit_gaps.credit");
  assert.equal(row.actor_id, "ops@example.com");
  assert.equal(row.target_type, "deposit_gap_incident");
  assert.equal(row.target_id, GAP);
  // A key naming a hash would be redacted, and the backend would find another credit recorded.
  assert.deepEqual(row.after_state, { expected_delta: "0.25", reason: valid.reason, transaction: HASH });

  assert.equal(h.fetched[0].path, `/api/v1/admin/deposit-gaps/${GAP}/credit`);
  assert.equal(h.fetched[0].method, "POST");
  // The backend refuses unknown fields: typed_amount never leaves the console.
  assert.deepEqual(h.fetched[0].body, {
    expected_gap: "0.25",
    reason: valid.reason,
    tx_hash: HASH,
    console_audit_event_id: row.id,
  });

  await h.call(ROUTE, crediting({ ...valid, tx_hash: "" }));
  assert.equal(h.audited[1].after_state && (h.audited[1].after_state as Row).transaction, null);
  assert.deepEqual(Object.keys(h.fetched[1].body).sort(), ["console_audit_event_id", "expected_gap", "reason"]);
});

test("a malformed credit reaches neither the audit trail nor the backend", async () => {
  const h = gaps();
  for (const [id, body] of [
    [GAP, { ...valid, expected_delta: "0" }],
    [GAP, { ...valid, expected_delta: "-1" }],
    [GAP, { ...valid, expected_delta: "1e3" }],
    [GAP, { ...valid, reason: "" }],
    [GAP, { ...valid, reason: "line\nbreak" }],
    [GAP, { ...valid, tx_hash: "not a hash" }],
    [GAP, { ...valid, typed_amount: "0.26" }],
    [GAP, { ...valid, typed_amount: undefined }],
    [GAP, null],
    [`${GAP}/../../treasury/counts`, valid],
    ["", valid],
  ] as const) {
    const reply = await h.call(ROUTE, crediting(body, [DOOR], id));
    assert.equal(reply.status, 400, JSON.stringify([id, body]));
  }
  assert.deepEqual(h.order, []);
});

test("the amount is always typed back; trailing zeros never matter", async () => {
  const h = gaps();
  const untyped = await h.call(ROUTE, crediting({ ...valid, typed_amount: undefined }));
  assert.equal(untyped.status, 400);
  assert.deepEqual(untyped.body, { error: "Type the amount exactly as shown to credit it" });
  assert.deepEqual(h.order, []);
  assert.equal((await h.call(ROUTE, crediting({ ...valid, typed_amount: "0.250" }))).status, 201);
});

test("only an open deposit gap offers the credit, and each refusal reads as what happened", () => {
  const holder = session([DOOR]);
  const open = { kind: "deposit_gap", status: "open", delta: "0.25" };
  assert.equal(offersDepositGapCredit(holder, open), true);
  assert.equal(offersDepositGapCredit(session([]), open), false);
  assert.equal(offersDepositGapCredit(holder, { ...open, kind: "ledger_above_chain", delta: "-0.25" }), false);
  assert.equal(offersDepositGapCredit(holder, { ...open, status: "credited" }), false);
  assert.equal(offersDepositGapCredit(holder, { ...open, status: "resolved" }), false);
  assert.equal(offersDepositGapCredit(holder, null), false);

  for (const code of ["gap_not_open", "gap_changed", "ledger_above_chain", "reading_orphaned", "payout_off_chain"]) {
    assert.match(depositGapCreditRefusal(409, { error: { code, message: "backend words" } }), /^Nothing was credited/);
  }
  assert.equal(
    depositGapCreditRefusal(409, { error: { code: "new_code", message: "backend words" } }),
    "backend words (new_code)",
  );
  assert.equal(depositGapCreditRefusal(400, { error: "bad" }), "bad");
});
