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

test("the outflow names the likeliest cause: a credit counted twice, then a spend outside Fiatless, else none", () => {
  const credit = "7a3c2e10-5b4d-4e6f-8a9b-0c1d2e3f4a5b";
  // A credit the alarm repeats wins over a spend at the address, as the runbook ranks the causes.
  assert.deepEqual(
    outflowOf({ credit_id: credit, credit_tx_hash: HASH, tx_hash: "0xother", block: "9", block_time: "t" }),
    { kind: "counted_twice", tx_hash: HASH, block: null, time: null, credit_id: credit },
  );
  assert.deepEqual(outflowOf({ credit_id: credit, credit_tx_hash: null, tx_hash: null }), {
    kind: "counted_twice",
    tx_hash: null,
    block: null,
    time: null,
    credit_id: credit,
  });
  assert.deepEqual(outflowOf({ credit_id: null, credit_tx_hash: null, tx_hash: HASH, block: "4", block_time: "t" }), {
    kind: "spent_outside",
    tx_hash: HASH,
    block: "4",
    time: "t",
    credit_id: null,
  });
  assert.deepEqual(outflowOf({ credit_id: null, credit_tx_hash: null, tx_hash: null, block: null, block_time: null }), {
    kind: "ledger_counts_more",
    tx_hash: null,
    block: null,
    time: null,
    credit_id: null,
  });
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

  assert.equal(h.fetched[0].url.pathname, `/api/v1/admin/deposit-gaps/${GAP}/credit`);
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
