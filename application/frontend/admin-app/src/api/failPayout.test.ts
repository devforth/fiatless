import test from "node:test";
import assert from "node:assert/strict";

import { initFailPayoutApi } from "./failPayout.js";
import { harness, session } from "./testHarness.js";
import { PAYOUT_OVERDUE_MS, failPayoutRefusal, offersFailPayout } from "../../custom/shared/failPayout.js";

const PAYOUT = "4d1f8e2a-6b3c-4a5d-9e7f-1a2b3c4d5e6f";
const DOOR = "custom:withdrawals.fail";
const ROUTE = "POST /withdrawals/:withdrawalId/fail";

const valid = { reason: "The token was delisted, so this payout can never be paid" };
const failing = (body: unknown, permissions = [DOOR], withdrawalId = PAYOUT) => ({
  adminUser: session(permissions),
  params: { withdrawalId },
  body,
});

const door = (body: unknown = { status: "failed" }, status = 200) =>
  harness(initFailPayoutApi, { backend: () => Response.json(body, { status }) });

test("the audit row comes first, names the person, and records the reason the backend binds", async () => {
  const h = door();
  const reply = await h.call(
    ROUTE,
    failing(
      {
        reason: `  ${valid.reason}  `,
        console_audit_event_id: "forged",
        failure_code: "anything",
        status: "confirmed",
      },
      [DOOR],
      PAYOUT.toUpperCase(),
    ),
  );
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(h.order, ["audit", "backend"], "the audit row must land before the backend call");

  assert.equal(h.audited.length, 1);
  const row = h.audited[0];
  assert.equal(row.action, "admin_console.withdrawals.fail");
  assert.equal(row.actor_type, "admin_user");
  assert.equal(row.actor_id, "ops@example.com");
  assert.equal(row.target_type, "withdrawal");
  assert.equal(row.target_id, PAYOUT);
  assert.deepEqual(row.after_state, valid);
  assert.match(String(row.id), /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);

  assert.equal(h.fetched.length, 1);
  assert.equal(h.fetched[0].url.pathname, `/api/v1/admin/payouts/${PAYOUT}/fail`);
  assert.equal(h.fetched[0].method, "POST");
  // The backend refuses unknown fields, and finds the person through this row's id.
  assert.deepEqual(h.fetched[0].body, { ...valid, console_audit_event_id: row.id });

  await h.call(ROUTE, failing(valid));
  assert.notEqual(h.audited[1].id, row.id, "every attempt gets its own audit row");
  assert.equal(h.fetched[1].body.console_audit_event_id, h.audited[1].id);
});

test("a request without a reason or a payout id reaches neither the audit trail nor the backend", async () => {
  const h = door();
  for (const [withdrawalId, body] of [
    [PAYOUT, {}],
    [PAYOUT, { reason: "" }],
    [PAYOUT, { reason: "   " }],
    [PAYOUT, { reason: "line\nbreak" }],
    [PAYOUT, { reason: "я".repeat(201) }],
    [PAYOUT, { reason: 42 }],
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
  const refusal = { error: { code: "signed_send_may_land", message: "it may land" }, request_id: "r1" };
  const reply = await door(refusal, 409).call(ROUTE, failing(valid));
  assert.equal(reply.status, 409);
  assert.deepEqual(
    reply.body,
    { error: refusal.error },
    "the console answers the code and words, never the request id",
  );

  assert.match(failPayoutRefusal(409, refusal), /^Nothing changed: a transaction this payout signed may still land/);
  assert.match(failPayoutRefusal(409, { error: { code: "payout_not_queued" } }), /no longer waits in the queue/);
  assert.match(failPayoutRefusal(409, { error: { code: "payout_still_in_its_lane" } }), /its lane may still pay it/);
  assert.equal(failPayoutRefusal(409, { error: { code: "constructor", message: "raw" } }), "raw (constructor)");
  assert.equal(
    failPayoutRefusal(400, { error: "reason must be 1 to 200 printable characters" }),
    "reason must be 1 to 200 printable characters",
  );
});

test("the payout page offers the door only on a payout queued past the backend's bound", () => {
  const now = Date.parse("2026-10-08T12:00:00Z");
  const queuedAgo = (ms: number) => ({ status: "queued", created_at: new Date(now - ms).toISOString() });
  assert.equal(offersFailPayout(queuedAgo(PAYOUT_OVERDUE_MS), now), true);
  assert.equal(offersFailPayout(queuedAgo(3 * PAYOUT_OVERDUE_MS), now), true);
  for (const row of [
    queuedAgo(PAYOUT_OVERDUE_MS - 60_000),
    { ...queuedAgo(3 * PAYOUT_OVERDUE_MS), status: "signing" },
    { ...queuedAgo(3 * PAYOUT_OVERDUE_MS), status: "failed" },
    { status: "queued" },
    { status: "queued", created_at: "not a date" },
  ]) {
    assert.equal(offersFailPayout(row, now), false, JSON.stringify(row));
  }
});
