import test from "node:test";
import assert from "node:assert/strict";

import { initConsoleDoorsApi } from "./consoleDoors.js";
import { CONSOLE_API_BASE, useBackend } from "./fiatless.js";
import {
  CAPABILITY_DOOR,
  CLEAR_HALT_DOOR,
  DOOR_REFUSAL_CODES,
  HOLD_SENDS_DOOR,
  RELEASE_PAYOUT_DOOR,
  RESOLVE_CASE_DOOR,
  doorRefusal,
} from "../../custom/shared/consoleDoors.js";

const ID = "4d1f8e2a-6b3c-4a5d-9e7f-1a2b3c4d5e6f";
const REASON = "Checked on the explorer: the node is synced again";

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

// One door: its route, key, the request it takes, and what its audit row and backend call must carry.
type Door = {
  route: string;
  key: string;
  params: Row;
  body: Row;
  action: string;
  targetType: string;
  after: Row;
  backendPath: string;
};
const DOORS: Door[] = [
  {
    route: "POST /networks/:networkId/clear-halt",
    key: CLEAR_HALT_DOOR,
    params: { networkId: ID },
    body: { reason: REASON },
    action: "admin_console.scanners.clear_halt",
    targetType: "blockchain",
    after: { reason: REASON },
    backendPath: `/api/v1/admin/networks/${ID}/clear-halt`,
  },
  {
    route: "POST /cases/:caseId/resolve",
    key: RESOLVE_CASE_DOOR,
    params: { caseId: ID },
    body: { outcome: "cancelled", reason: REASON },
    action: "admin_console.cases.resolve",
    targetType: "outbound_reconciliation_case",
    after: { outcome: "cancelled", code: "not_on_chain", reason: REASON },
    backendPath: `/api/v1/admin/cases/${ID}/resolve`,
  },
  {
    route: "POST /assets/:assetId/capability",
    key: CAPABILITY_DOOR,
    params: { assetId: ID },
    body: { capability: "deposit", enabled: false, reason: REASON },
    action: "admin_console.assets.capability",
    targetType: "chain_asset",
    after: { capability: "deposit", enabled: false, reason: REASON },
    backendPath: `/api/v1/admin/assets/${ID}/capability`,
  },
  {
    route: "POST /payout-sends",
    key: HOLD_SENDS_DOOR,
    params: {},
    body: { held: true, reason: REASON },
    action: "admin_console.payouts.hold",
    targetType: "payout_sends",
    after: { held: true, reason: REASON },
    backendPath: "/api/v1/admin/payout-sends",
  },
  {
    route: "POST /withdrawals/:withdrawalId/release",
    key: RELEASE_PAYOUT_DOOR,
    params: { withdrawalId: ID },
    body: { reason: REASON },
    action: "admin_console.payouts.release_repeated",
    targetType: "withdrawal",
    after: { reason: REASON },
    backendPath: `/api/v1/admin/payouts/${ID}/release`,
  },
];

const session = (permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role: "security_admin" },
  permissions,
});

// Every door's answer reads as done but the hold's, which the page shows: one body serves them all.
const HELD = { held: true, reason: REASON, by: "ops@example.com", at: "2026-12-03T10:00:00Z", queued: 0, signing: 0 };

function harness(
  audit: { ok: boolean; error?: string } = { ok: true },
  upstream = { status: 200, body: HELD as unknown },
) {
  const routes = new Map<string, Handler>();
  const order: string[] = [];
  const audited: Row[] = [];
  const fetched: { url: string; method?: string; body?: string }[] = [];
  const app = {
    get: (path: string, handler: Handler) => routes.set(`GET ${path.slice(CONSOLE_API_BASE.length)}`, handler),
    post: (path: string, handler: Handler) => routes.set(`POST ${path.slice(CONSOLE_API_BASE.length)}`, handler),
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
  initConsoleDoorsApi(app as never, admin as never);
  const fetchStub = async (url: string, init?: { method?: string; body?: string }) => {
    order.push("proxy");
    fetched.push({ url, method: init?.method, body: init?.body });
    return new Response(JSON.stringify(upstream.body), {
      status: upstream.status,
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
  return { routes, order, audited, fetched, call };
}

const pressing = (door: Door, permissions: string[], body: unknown = door.body) => ({
  adminUser: session(permissions),
  params: door.params,
  body,
});

test("the doors are six routes under the console prefix, each behind its own key", () => {
  assert.deepEqual(
    [...harness().routes.keys()].sort(),
    [...DOORS.map((door) => door.route), "GET /payout-sends"].sort(),
  );
  assert.deepEqual(
    [CLEAR_HALT_DOOR, RESOLVE_CASE_DOOR, CAPABILITY_DOOR, HOLD_SENDS_DOOR, RELEASE_PAYOUT_DOOR],
    [
      "custom:scanners.clear_halt",
      "custom:cases.resolve",
      "custom:blockchains.configure",
      "custom:payouts.hold",
      "custom:payouts.release_repeated",
    ],
  );
});

test("without its own key a door refuses before any audit row or backend call; another door's key never opens it", async () => {
  for (const door of DOORS) {
    const h = harness();
    const others = [
      ...DOORS.map((other) => other.key).filter((key) => key !== door.key),
      "withdrawals:list",
      "custom:withdrawals.fail",
      "audit_events:list",
      "blockchains:list",
      "outbound_reconciliation_cases:list",
    ];
    for (const permissions of [others, []]) {
      const reply = await h.call(door.route, pressing(door, permissions));
      assert.equal(reply.status, 403, door.route);
      assert.deepEqual(reply.body, { error: `Your role does not hold ${door.key}` });
    }
    assert.deepEqual(h.order, [], door.route);
    // Positive half: refusing everybody would satisfy the assertions above.
    assert.equal((await h.call(door.route, pressing(door, [door.key]))).status, 200, door.route);
    assert.equal(
      (await h.call(door.route, pressing(door, ["*"]))).status,
      200,
      `${door.route}: security_admin holds it`,
    );
  }
});

test("the audit row comes first and names the person; the backend gets exactly what it recorded and the row's id", async () => {
  for (const door of DOORS) {
    const h = harness();
    const forged = {
      ...door.body,
      reason: `  ${REASON}  `,
      console_audit_event_id: "forged",
      by: "someone@else",
      code: "confirmed_on_chain",
    };
    const reply = await h.call(door.route, pressing(door, [door.key], forged));
    assert.equal(reply.status, 200, door.route);
    assert.equal(reply.headers["Cache-Control"], "no-store");
    assert.deepEqual(h.order, ["audit", "proxy"], `${door.route}: the audit row must land before the backend call`);
    const [row] = h.audited;
    assert.deepEqual(
      [row.action, row.actor_type, row.actor_id, row.target_type],
      [door.action, "admin_user", "ops@example.com", door.targetType],
    );
    assert.equal(row.target_id, door.params[Object.keys(door.params)[0]] ?? "every network");
    assert.deepEqual(row.after_state, door.after, door.route);
    assert.equal(new URL(h.fetched[0].url).pathname, door.backendPath);
    assert.equal(h.fetched[0].method, "POST");
    // The backend refuses unknown fields, compares these with the row, and finds the person through the row's id.
    assert.deepEqual(
      JSON.parse(h.fetched[0].body ?? "{}"),
      { ...door.after, console_audit_event_id: row.id },
      door.route,
    );
  }
});

test("a malformed request reaches neither the audit trail nor the backend", async () => {
  const malformed: [Door, Row, unknown][] = [];
  for (const door of DOORS) {
    for (const reason of [undefined, "", "   ", "line\nbreak", "я".repeat(201), 42]) {
      malformed.push([door, door.params, { ...door.body, reason }]);
    }
    if (Object.keys(door.params).length > 0) {
      const name = Object.keys(door.params)[0];
      for (const id of ["", `{${ID}}`, `${ID}/../../treasury/counts`, "not-a-uuid"])
        malformed.push([door, { [name]: id }, door.body]);
    }
  }
  const [, resolve, capability, sends] = DOORS;
  for (const outcome of [undefined, "confirmed", "__proto__", "resolved_differently"])
    malformed.push([resolve, resolve.params, { ...resolve.body, outcome }]);
  for (const capabilityName of [undefined, "withdraw", "Deposit"]) {
    malformed.push([capability, capability.params, { ...capability.body, capability: capabilityName }]);
  }
  for (const enabled of [undefined, "false", 0, null])
    malformed.push([capability, capability.params, { ...capability.body, enabled }]);
  for (const held of [undefined, "true", 1, null]) malformed.push([sends, sends.params, { ...sends.body, held }]);

  for (const [door, params, body] of malformed) {
    const h = harness();
    const reply = await h.call(door.route, { adminUser: session(["*"]), params, body });
    assert.equal(reply.status, 400, `${door.route} ${JSON.stringify([params, body])}`);
    assert.equal(typeof (reply.body as { error?: unknown }).error, "string");
    assert.deepEqual(h.order, []);
  }
});

test("an attempt the audit trail cannot record is not sent", async () => {
  for (const door of DOORS) {
    const h = harness({ ok: false, error: "audit_events is full" });
    const reply = await h.call(door.route, pressing(door, [door.key]));
    assert.equal(reply.status, 503, door.route);
    assert.deepEqual(h.order, ["audit"], `${door.route}: the backend was called after the audit was refused`);
  }
});

test("who held sends is an email: payout readers see the hold, audit readers alone see who", async () => {
  const hold = {
    held: true,
    reason: "Backup",
    by: "ops@example.com",
    at: "2026-12-03T10:00:00Z",
    queued: 2,
    signing: 0,
  };
  const read = async (permissions: string[]) => {
    const h = harness({ ok: true }, { status: 200, body: hold });
    const reply = await h.call("GET /payout-sends", { adminUser: session(permissions) });
    return { reply, h };
  };
  const refused = await read([HOLD_SENDS_DOOR, "audit_events:list"]);
  assert.equal(refused.reply.status, 403);
  assert.deepEqual(refused.h.order, []);

  const reader = await read(["withdrawals:list"]);
  assert.equal(reader.reply.status, 200);
  assert.deepEqual(reader.reply.body, { ...hold, by: null });
  assert.deepEqual(reader.h.order, ["proxy"], "a read writes no audit row");
  assert.equal(new URL(reader.h.fetched[0].url).pathname, "/api/v1/admin/payout-sends");
  assert.equal(reader.h.fetched[0].method, "GET");

  assert.deepEqual((await read(["withdrawals:list", "audit_events:list"])).reply.body, hold);
  assert.deepEqual((await read(["*"])).reply.body, hold);
});

test("every refusal the backend names reads as what to do next; anything else as the backend said it", async () => {
  assert.equal(DOOR_REFUSAL_CODES.length, 11);
  for (const code of DOOR_REFUSAL_CODES) {
    assert.match(doorRefusal(409, { error: { code, message: "raw" } }), /^Nothing changed: /, code);
  }
  assert.equal(doorRefusal(409, { error: { code: "constructor", message: "raw" } }), "raw (constructor)");
  assert.equal(doorRefusal(400, { error: "A reason is required" }), "A reason is required");

  const refusal = {
    error: { code: "network_not_halted", message: "the network's scanner is not halted" },
    request_id: "r1",
  };
  const reply = await harness({ ok: true }, { status: 409, body: refusal }).call(
    DOORS[0].route,
    pressing(DOORS[0], [CLEAR_HALT_DOOR]),
  );
  assert.equal(reply.status, 409);
  assert.deepEqual(
    reply.body,
    { error: refusal.error },
    "the console answers the code and words, never the request id",
  );
});
