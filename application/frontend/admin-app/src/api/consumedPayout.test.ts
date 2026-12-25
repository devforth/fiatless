import test from "node:test";
import assert from "node:assert/strict";

import { initConsumedPayoutApi } from "./consumedPayout.js";
import { harness, session } from "./testHarness.js";
import { consumedNonceRefusal, offersConsumedNonceExit } from "../../custom/shared/consumedNonce.js";

const PAYOUT = "9a3a5fae-7b44-4c5b-8d4f-5c4a2c6bbe8d";
const DOOR = "custom:withdrawals.fail_consumed_nonce";
const ROUTE = "POST /withdrawals/:withdrawalId/fail-consumed-nonce";

const valid = { reason: "Nonce 12 went to the old deployment's payout", consumer_is_not_this_payout: true };
const failing = (body: unknown, permissions = [DOOR], withdrawalId = PAYOUT) => ({
  adminUser: session(permissions),
  params: { withdrawalId },
  body,
});

const door = (body: unknown = { status: "failed" }, status = 200) =>
  harness(initConsumedPayoutApi, { backend: () => Response.json(body, { status }) });

test("the audit row comes first, names the person, and records the reason and attestation the backend binds", async () => {
  const h = door();
  const reply = await h.call(
    ROUTE,
    failing(
      { ...valid, reason: `  ${valid.reason}  `, console_audit_event_id: "forged", failure_code: "anything" },
      [DOOR],
      PAYOUT.toUpperCase(),
    ),
  );
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(h.order, ["audit", "backend"], "the audit row must land before the backend call");

  assert.equal(h.audited.length, 1);
  const row = h.audited[0];
  assert.equal(row.action, "admin_console.withdrawals.fail_consumed_nonce");
  assert.equal(row.actor_type, "admin_user");
  assert.equal(row.actor_id, "ops@example.com");
  assert.equal(row.target_type, "withdrawal");
  assert.equal(row.target_id, PAYOUT);
  assert.deepEqual(row.after_state, valid);
  assert.match(String(row.id), /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);

  assert.equal(h.fetched.length, 1);
  assert.equal(h.fetched[0].url.pathname, `/api/v1/admin/payouts/${PAYOUT}/fail-consumed-nonce`);
  assert.equal(h.fetched[0].method, "POST");
  // The backend refuses unknown fields, and finds the person through this row's id.
  assert.deepEqual(h.fetched[0].body, { ...valid, console_audit_event_id: row.id });

  await h.call(ROUTE, failing(valid));
  assert.notEqual(h.audited[1].id, row.id, "every attempt gets its own audit row");
  assert.equal(h.fetched[1].body.console_audit_event_id, h.audited[1].id);
});

test("a request without the attestation, a reason or a payout id reaches neither the audit trail nor the backend", async () => {
  const h = door();
  for (const [withdrawalId, body] of [
    [PAYOUT, { reason: valid.reason }],
    [PAYOUT, { ...valid, consumer_is_not_this_payout: false }],
    [PAYOUT, { ...valid, consumer_is_not_this_payout: "true" }],
    [PAYOUT, { ...valid, consumer_is_not_this_payout: 1 }],
    [PAYOUT, { ...valid, reason: "" }],
    [PAYOUT, { ...valid, reason: "   " }],
    [PAYOUT, { ...valid, reason: "line\nbreak" }],
    [PAYOUT, { ...valid, reason: "я".repeat(201) }],
    [PAYOUT, null],
    [`{${PAYOUT}}`, valid],
    [`${PAYOUT}/../../treasury/counts`, valid],
    ["", valid],
  ] as const) {
    const reply = await h.call(ROUTE, failing(body, [DOOR], withdrawalId));
    assert.equal(reply.status, 400, JSON.stringify([withdrawalId, body]));
    assert.equal(typeof (reply.body as { error?: unknown }).error, "string");
  }
  assert.deepEqual(h.order, []);
});

test("a refusal comes back as the backend wrote it, and reads as what to do next", async () => {
  const refusal = { error: { code: "nonce_not_proven_consumed", message: "nothing proves it" }, request_id: "r1" };
  const reply = await door(refusal, 409).call(ROUTE, failing(valid));
  assert.equal(reply.status, 409);
  assert.deepEqual(
    reply.body,
    { error: refusal.error },
    "the console answers the code and words, never the request id",
  );

  assert.match(consumedNonceRefusal(409, refusal), /^Nothing changed: no confirmed block proves yet/);
  assert.match(
    consumedNonceRefusal(409, { error: { code: "payout_not_awaiting_its_nonce" } }),
    /no longer waits on its nonce/,
  );
  assert.match(
    consumedNonceRefusal(409, { error: { code: "reconciliation_in_flight" } }),
    /reconciliation of this payout is running/,
  );
  assert.equal(consumedNonceRefusal(409, { error: { code: "constructor", message: "raw" } }), "raw (constructor)");
  assert.equal(
    consumedNonceRefusal(400, { error: "reason must be 1 to 200 printable characters" }),
    "reason must be 1 to 200 printable characters",
  );
});

test("the button is offered only beside a case whose nonce another transaction took", () => {
  const attention = { status: "operator_attention" };
  assert.equal(
    offersConsumedNonceExit({
      ...attention,
      reason_code: "nonce_consumed_elsewhere",
      attention_reason_code: "nonce_consumed_elsewhere",
    }),
    true,
  );
  assert.equal(
    offersConsumedNonceExit({
      ...attention,
      reason_code: "broadcast_ambiguous",
      attention_reason_code: "reconciliation_attempts_exhausted",
      last_safe_error_code: "reconciliation_nonce_advanced",
    }),
    true,
  );
  for (const row of [
    { ...attention, reason_code: "max_fee_below_base_fee", attention_reason_code: "max_fee_below_base_fee" },
    {
      ...attention,
      attention_reason_code: "reconciliation_attempts_exhausted",
      last_safe_error_code: "reconciliation_lookup_failed",
    },
    { status: "retry", reason_code: "nonce_consumed_elsewhere", last_safe_error_code: "reconciliation_nonce_advanced" },
    { status: "cancelled", reason_code: "nonce_consumed_elsewhere", attention_reason_code: "nonce_consumed_elsewhere" },
  ]) {
    assert.equal(offersConsumedNonceExit(row), false, JSON.stringify(row));
  }
});
