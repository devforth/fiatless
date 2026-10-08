import test from "node:test";
import assert from "node:assert/strict";

import { initDepositGapsApi } from "./depositGaps.js";
import { CONSOLE_API_BASE } from "./fiatless.js";
import {
  DEPOSIT_GAP_CREDIT_DOOR,
  depositGapCreditRefusal,
  offersDepositGapCredit,
} from "../custom/depositGapCredit.js";
import type { DeploymentMode } from "../custom/deploymentMode.js";

const GAP = "4f0b8d2e-6a71-4c95-8e3d-1b2a9c7f5e60";
const DOOR = "custom:deposit_gaps.credit";
const ROUTE = `POST ${CONSOLE_API_BASE}/deposit-gaps/:id/credit`;
const HASH = "0x9c1d2e3f4a5b6c7d8e9f00112233445566778899aabbccddeeff001122334455";

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

const session = (permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role: "security_admin" },
  permissions,
});
const valid = { expected_delta: "0.25", reason: "Internal transfer found on the explorer", tx_hash: HASH, typed_amount: "0.25" };
const crediting = (body: unknown, permissions = [DOOR], id = GAP) => ({ adminUser: session(permissions), params: { id }, body });

// Routes are captured, not served; `order` records whether the audit row or the backend call came first.
function harness(mode: DeploymentMode = "mainnet", audit: { ok: boolean; error?: string } = { ok: true }) {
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
      return { create: async (row: Row) => { order.push("audit"); audited.push(row); return audit; } };
    },
  };
  initDepositGapsApi(app as never, admin as never, mode);
  const fetchStub = async (url: string, init?: { method?: string; body?: string }) => {
    order.push("proxy");
    fetched.push({ url, method: init?.method, body: init?.body });
    return new Response(JSON.stringify({ id: GAP }), { status: 201, headers: { "content-type": "application/json" } });
  };
  async function call(req: Row) {
    const captured = { status: 200, body: undefined as unknown, headers: {} as Record<string, string> };
    const res = {
      status(code: number) { captured.status = code; return res; },
      json(body: unknown) { captured.body = body; return res; },
      setHeader(key: string, value: string) { captured.headers[key] = value; return res; },
      send() { return res; },
      end() { return res; },
    };
    const realFetch = globalThis.fetch;
    const realKey = process.env.FIATLESS_API_KEY;
    globalThis.fetch = fetchStub as never;
    process.env.FIATLESS_API_KEY = "console-service-key";
    try {
      await routes.get(ROUTE)!({ query: {}, params: {}, body: {}, ...req }, res);
    } finally {
      globalThis.fetch = realFetch;
      if (realKey === undefined) delete process.env.FIATLESS_API_KEY;
      else process.env.FIATLESS_API_KEY = realKey;
    }
    return captured;
  }
  return { routes, order, audited, fetched, call };
}

test("the credit is one route, under the console prefix, and the page asks for the key the route checks", () => {
  assert.deepEqual([...harness().routes.keys()], [ROUTE]);
  assert.equal(DEPOSIT_GAP_CREDIT_DOOR, DOOR);
});

test("without its own key the credit refuses before any audit row or backend call", async () => {
  const h = harness();
  const others = [
    "deposit_gaps:list", "deposit_gaps:show", "custom:treasury.count", "custom:balances.read",
    "custom:withdrawals.create", "custom:treasury_incidents.acknowledge", "custom:sweeps.run",
  ];
  for (const permissions of [others, []]) {
    const reply = await h.call(crediting(valid, permissions));
    assert.equal(reply.status, 403);
    assert.deepEqual(reply.body, { error: `Your role does not hold ${DOOR}` });
  }
  assert.deepEqual(h.order, []);

  // Positive half: refusing everybody would satisfy the assertions above.
  assert.equal((await h.call(crediting(valid))).status, 201);
  assert.equal((await h.call(crediting(valid, ["*"]))).status, 201, "security_admin holds it through the wildcard");
});

test("the audit row comes first, names the person, and records what the backend binds the credit to", async () => {
  const h = harness();
  const reply = await h.call(crediting(
    { ...valid, reason: `  ${valid.reason}  `, console_audit_event_id: "forged", operator: "someone else" },
    [DOOR],
    GAP.toUpperCase(),
  ));
  assert.equal(reply.status, 201);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(h.order, ["audit", "proxy"], "the audit row must land before the backend call");

  const row = h.audited[0];
  assert.equal(row.action, "admin_console.deposit_gaps.credit");
  assert.equal(row.actor_id, "ops@example.com");
  assert.equal(row.target_type, "deposit_gap_incident");
  assert.equal(row.target_id, GAP);
  // A key naming a hash would be redacted, and the backend would find another credit recorded.
  assert.deepEqual(row.after_state, { expected_delta: "0.25", reason: valid.reason, transaction: HASH });

  assert.equal(new URL(h.fetched[0].url).pathname, `/api/v1/admin/deposit-gaps/${GAP}/credit`);
  assert.equal(h.fetched[0].method, "POST");
  // The backend refuses unknown fields: typed_amount never leaves the console.
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), {
    expected_delta: "0.25", reason: valid.reason, tx_hash: HASH, console_audit_event_id: row.id,
  });

  await h.call(crediting({ ...valid, tx_hash: "" }));
  assert.equal(h.audited[1].after_state && (h.audited[1].after_state as Row).transaction, null);
  assert.deepEqual(Object.keys(JSON.parse(h.fetched[1].body ?? "{}")).sort(),
    ["console_audit_event_id", "expected_delta", "reason"]);
});

test("a malformed credit reaches neither the audit trail nor the backend", async () => {
  const h = harness();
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
    const reply = await h.call(crediting(body, [DOOR], id));
    assert.equal(reply.status, 400, JSON.stringify([id, body]));
  }
  assert.deepEqual(h.order, []);
});

test("off mainnet the amount need not be typed back; trailing zeros never matter", async () => {
  const testnet = harness("testnet");
  assert.equal((await testnet.call(crediting({ ...valid, typed_amount: undefined }))).status, 201);
  const mainnet = harness("mainnet");
  assert.equal((await mainnet.call(crediting({ ...valid, typed_amount: "0.250" }))).status, 201);
});

test("a failed audit write stops the credit", async () => {
  const h = harness("mainnet", { ok: false, error: "disk full" });
  const reply = await h.call(crediting(valid));
  assert.equal(reply.status, 503);
  assert.deepEqual(h.order, ["audit"]);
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

  for (const code of ["gap_not_open", "gap_changed", "ledger_above_chain", "reading_orphaned", "account_frozen"]) {
    assert.match(depositGapCreditRefusal(409, { error: { code, message: "backend words" } }), /^Nothing was credited/);
  }
  assert.equal(depositGapCreditRefusal(409, { error: { code: "new_code", message: "backend words" } }), "backend words (new_code)");
  assert.equal(depositGapCreditRefusal(400, { error: "bad" }), "bad");
});
