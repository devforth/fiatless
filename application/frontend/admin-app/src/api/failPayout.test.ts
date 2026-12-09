import test from "node:test";
import assert from "node:assert/strict";

import { initFailPayoutApi } from "./failPayout.js";
import { CONSOLE_API_BASE, useBackend } from "./fiatless.js";
import {
  FAIL_PAYOUT_DOOR,
  PAYOUT_OVERDUE_MS,
  failPayoutRefusal,
  offersFailPayout,
} from "../../custom/shared/failPayout.js";

const PAYOUT = "4d1f8e2a-6b3c-4a5d-9e7f-1a2b3c4d5e6f";
const DOOR = "custom:withdrawals.fail";
const ROUTE = `POST ${CONSOLE_API_BASE}/withdrawals/:withdrawalId/fail`;

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

const session = (permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role: "security_admin" },
  permissions,
});
const valid = { reason: "The token was delisted, so this payout can never be paid" };
const failing = (body: unknown, permissions = [DOOR], withdrawalId = PAYOUT) => ({
  adminUser: session(permissions),
  params: { withdrawalId },
  body,
});

// Routes are captured, not served; `order` records whether the audit row or the backend call came first.
function harness(
  audit: { ok: boolean; error?: string } = { ok: true },
  upstream = { status: 200, body: { status: "failed" } as unknown },
) {
  const routes = new Map<string, Handler>();
  const order: string[] = [];
  const audited: Row[] = [];
  const fetched: { url: string; method?: string; body?: string }[] = [];
  const app = {
    get: (path: string, handler: Handler) => routes.set(`GET ${path}`, handler),
    post: (path: string, handler: Handler) => routes.set(`POST ${path}`, handler),
  };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    resource: (id: string) => {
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
  initFailPayoutApi(app as never, admin as never);
  const fetchStub = async (url: string, init?: { method?: string; body?: string }) => {
    order.push("proxy");
    fetched.push({ url, method: init?.method, body: init?.body });
    return new Response(JSON.stringify(upstream.body), {
      status: upstream.status,
      headers: { "content-type": "application/json" },
    });
  };
  async function call(req: Row) {
    const captured = { status: 200, body: undefined as unknown, sent: "", headers: {} as Record<string, string> };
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
      send(body: Buffer) {
        captured.sent = body.toString();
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
      await routes.get(ROUTE)!({ query: {}, params: {}, body: {}, ...req }, res);
    } finally {
      globalThis.fetch = realFetch;
      useBackend(null);
    }
    return captured;
  }
  return { routes, order, audited, fetched, call };
}

test("the door is one route, under the console prefix, and the dialog asks for the key the route checks", () => {
  assert.deepEqual([...harness().routes.keys()], [ROUTE]);
  assert.equal(FAIL_PAYOUT_DOOR, DOOR);
});

test("without its own key the door refuses before any audit row or backend call", async () => {
  const h = harness();
  // Every neighbouring key: the other payout doors, Retry, and reading payouts and their cases.
  const others = [
    "custom:withdrawals.create",
    "custom:withdrawals.fail_consumed_nonce",
    "custom:lane_items.return",
    "withdrawals:list",
    "withdrawals:show",
    "withdrawals:edit",
    "custom:balances.read",
    "custom:treasury.count",
  ];
  for (const permissions of [others, []]) {
    const reply = await h.call(failing(valid, permissions));
    assert.equal(reply.status, 403);
    assert.deepEqual(reply.body, { error: `Your role does not hold ${DOOR}` });
  }
  assert.deepEqual(h.order, []);

  // Positive half: refusing everybody would satisfy the assertions above.
  assert.equal((await h.call(failing(valid))).status, 200);
  assert.equal((await h.call(failing(valid, ["*"]))).status, 200, "security_admin holds it through the wildcard");
});

test("the audit row comes first, names the person, and records the reason the backend binds", async () => {
  const h = harness();
  const reply = await h.call(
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
  assert.deepEqual(h.order, ["audit", "proxy"], "the audit row must land before the backend call");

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
  assert.equal(new URL(h.fetched[0].url).pathname, `/api/v1/admin/payouts/${PAYOUT}/fail`);
  assert.equal(h.fetched[0].method, "POST");
  // The backend refuses unknown fields, and finds the person through this row's id.
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), { ...valid, console_audit_event_id: row.id });

  await h.call(failing(valid));
  assert.notEqual(h.audited[1].id, row.id, "every attempt gets its own audit row");
  assert.equal(JSON.parse(h.fetched[1].body ?? "{}").console_audit_event_id, h.audited[1].id);
});

test("a request without a reason or a payout id reaches neither the audit trail nor the backend", async () => {
  const h = harness();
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
    const reply = await h.call(failing(body, [DOOR], withdrawalId));
    assert.equal(reply.status, 400, JSON.stringify([withdrawalId, body]));
    assert.equal(typeof (reply.body as { error?: unknown }).error, "string");
  }
  assert.deepEqual(h.order, []);
});

test("an attempt the audit trail cannot record is not sent", async () => {
  const h = harness({ ok: false, error: "audit_events is full" });
  const reply = await h.call(failing(valid));
  assert.equal(reply.status, 503);
  assert.match(String((reply.body as { error: string }).error), /^This change could not be recorded/);
  assert.deepEqual(h.order, ["audit"], "the backend was called after the audit was refused");
});

test("a refusal comes back as the backend wrote it, and reads as what to do next", async () => {
  const refusal = { error: { code: "signed_send_may_land", message: "it may land" }, request_id: "r1" };
  const reply = await harness({ ok: true }, { status: 409, body: refusal }).call(failing(valid));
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
