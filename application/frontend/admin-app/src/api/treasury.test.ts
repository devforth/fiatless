import test from "node:test";
import assert from "node:assert/strict";

import { initTreasuryApi } from "./treasury.js";
import { CONSOLE_API_BASE, useBackend } from "./fiatless.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const ASSET = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";
const READ = `GET ${CONSOLE_API_BASE}/treasury`;
const COUNT = `POST ${CONSOLE_API_BASE}/treasury/counts`;
const DOOR = "custom:treasury.count";
const BALANCES = "custom:balances.read";

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

const session = (permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role: "security_admin" },
  permissions,
});

const counting = (body: Row, permissions = [DOOR]) => ({ adminUser: session(permissions), body });
const valid = {
  network_id: NETWORK,
  chain_asset_id: ASSET,
  position: 120,
  expected_gap: "0.00136473",
  reason: "Faucet top-up",
};
// What the backend takes: the asset alone names the network.
const sent = { asset_id: ASSET, position: 120, expected_gap: "0.00136473", reason: "Faucet top-up" };
// What the dialog posts: the backend's fields and the amount typed back.
const typed = { ...valid, typed_amount: "0.00136473" };

// Routes are captured, not served; `order` records whether the audit row or the backend call came first.
function harness(
  audit: { ok: boolean; error?: string } = { ok: true },
  upstream = { status: 201, body: { id: "count" } as unknown },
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
  initTreasuryApi(app as never, admin as never);
  const fetchStub = async (url: string, init?: { method?: string; body?: string }) => {
    order.push("proxy");
    fetched.push({ url, method: init?.method, body: init?.body });
    return new Response(JSON.stringify(upstream.body), {
      status: upstream.status,
      headers: { "content-type": "application/json" },
    });
  };
  async function call(route: string, req: Row) {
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
      await routes.get(route)!({ query: {}, params: {}, body: {}, ...req }, res);
    } finally {
      globalThis.fetch = realFetch;
      useBackend(null);
    }
    return captured;
  }
  return { routes, order, audited, fetched, call };
}

test("the treasury routes are exactly two, under the console prefix", () => {
  assert.deepEqual([...harness().routes.keys()].sort(), [READ, COUNT].sort());
});

test("each route refuses before any audit or backend call without its own key", async () => {
  const h = harness();
  const read = await h.call(READ, { adminUser: session([DOOR, "wallets:show", "blockchains:show"]) });
  assert.equal(read.status, 403);
  assert.deepEqual(read.body, { error: `Your role does not hold ${BALANCES}` });
  // Every other money door, and reading balances, is not the Count.
  const others = [
    BALANCES,
    "custom:withdrawals.create",
    "custom:sweeps.run",
    "custom:treasury_incidents.acknowledge",
    "custom:blockchains.configure",
  ];
  const count = await h.call(COUNT, counting(typed, others));
  assert.equal(count.status, 403);
  assert.deepEqual(count.body, { error: `Your role does not hold ${DOOR}` });
  assert.deepEqual(h.order, []);

  // Positive half: refusing everybody would satisfy the assertions above.
  const reading = harness({ ok: true }, { status: 200, body: { networks: [] } });
  assert.equal((await reading.call(READ, { adminUser: session([BALANCES]) })).status, 200);
  assert.equal((await h.call(COUNT, counting(typed))).status, 201);
  assert.equal(
    (await h.call(COUNT, counting(typed, ["*"]))).status,
    201,
    "security_admin holds it through the wildcard",
  );
});

test("the read is the backend's treasury overview, field by field, never cached", async () => {
  const asset = {
    asset_id: ASSET,
    symbol: "BTC",
    decimals: 8,
    custody: {
      amount: "1.5",
      treasury: "1",
      deposits: "0.5",
      staked: null,
      deposits_complete: true,
      position: 120,
      block_hash: "00ab",
      read_at: "2026-11-24T10:00:00Z",
      source: "node",
      verifying: "1.75",
    },
    counted: "1.499999999999999999",
    gap: "0.000000000000000001",
    gap_state: "countable",
    not_settled_reason: null,
    ledger: { confirmed: "1.4", held: "0", available: "1.4" },
    payable: "1.39",
    transfer_refusal: null,
    funding: { automatic: false, reason: "needs_count", counted_since: null, last_count: null },
  };
  const unread = { network_id: NETWORK, name: "Signet before its identity", namespace: null, assets: [] };
  const overview = {
    networks: [{ network_id: NETWORK, name: "Bitcoin Signet", namespace: "bip122", assets: [asset] }, unread],
  };
  const h = harness({ ok: true }, { status: 200, body: { ...overview, unknown_field: "dropped" } });
  const reply = await h.call(READ, { adminUser: session([BALANCES]) });
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  // The console's words: whether the ledger counts by itself, and a family not known yet as no family.
  const read = {
    networks: [
      {
        ...overview.networks[0],
        assets: [
          { ...asset, funding: { counted: false, reason: "needs_count", counted_since: null, last_count: null } },
        ],
      },
      { ...unread, namespace: "" },
    ],
  };
  assert.deepEqual(
    reply.body,
    read,
    "the exact amounts or a field changed on the way, or a field nobody reads rode along",
  );
  assert.equal(h.fetched.length, 1);
  assert.ok(h.fetched[0].url.endsWith("/api/v1/admin/treasury"), h.fetched[0].url);
  assert.equal(h.fetched[0].method, "GET");
  assert.deepEqual(h.order, ["proxy"], "a read writes no audit row");
});

test("a Count records the person first, then sends that record's id with exactly the backend's fields", async () => {
  const h = harness();
  const reply = await h.call(
    COUNT,
    counting({
      ...valid,
      reason: "  Faucet top-up  ",
      typed_amount: " 0.001364730 ",
      console_audit_event_id: "forged",
      created_by: "someone",
    }),
  );
  assert.equal(reply.status, 201);
  assert.deepEqual(h.order, ["audit", "proxy"], "the audit row must land before the backend call");

  assert.equal(h.audited.length, 1);
  const row = h.audited[0];
  assert.equal(row.action, "admin_console.treasury.count");
  assert.equal(row.actor_type, "admin_user");
  assert.equal(row.actor_id, "ops@example.com");
  assert.equal(row.target_type, "chain_asset");
  assert.equal(row.target_id, ASSET);
  assert.deepEqual(row.after_state, {
    network_id: NETWORK,
    position: 120,
    expected_gap: "0.00136473",
    reason: "Faucet top-up",
  });

  assert.equal(h.fetched.length, 1);
  assert.ok(h.fetched[0].url.endsWith("/api/v1/admin/treasury/counts"), h.fetched[0].url);
  assert.equal(h.fetched[0].method, "POST");
  // The backend refuses unknown fields and takes the person from this audit row, so both matter; the asset names its network.
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), { ...sent, console_audit_event_id: row.id });
  assert.match(String(row.id), /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);

  const again = await h.call(COUNT, counting(typed));
  assert.equal(again.status, 201);
  assert.notEqual(h.audited[1].id, row.id, "every Count gets its own audit row");
  assert.equal(JSON.parse(h.fetched[1].body ?? "{}").console_audit_event_id, h.audited[1].id);
});

test("a malformed Count reaches neither the audit trail nor the backend", async () => {
  const h = harness();
  for (const body of [
    { ...typed, network_id: "tron' OR 1=1" },
    { ...typed, position: -1 },
    { ...typed, position: "120" },
    { ...typed, expected_gap: "0.0" },
    { ...typed, expected_gap: "-0.5" },
    { ...typed, reason: "" },
    { ...typed, reason: "line\nbreak" },
    { ...typed, reason: "я".repeat(201) },
    {},
  ]) {
    const reply = await h.call(COUNT, counting(body));
    assert.equal(reply.status, 400, JSON.stringify(body));
    assert.equal(typeof (reply.body as { error?: unknown }).error, "string");
  }
  assert.deepEqual(h.order, []);
});

test("a Count needs the amount typed back, and the typed amount never reaches the backend", async () => {
  const h = harness();
  const untyped = await h.call(COUNT, counting(valid));
  assert.equal(untyped.status, 400);
  assert.deepEqual(untyped.body, { error: "Type the amount exactly as shown to count it" });
  const mistyped = await h.call(COUNT, counting({ ...valid, typed_amount: "0.0013647" }));
  assert.equal(mistyped.status, 400);
  assert.deepEqual(h.order, []);

  const reply = await h.call(COUNT, counting({ ...valid, typed_amount: "0.001364730" }));
  assert.equal(reply.status, 201);
  assert.deepEqual(h.order, ["audit", "proxy"]);
  assert.equal("typed_amount" in JSON.parse(h.fetched[0].body ?? "{}"), false);
});

test("starting to count is the same door: its own key, a reason, the audit row first, and no typing", async () => {
  const start = { ...valid, expected_gap: "0" };
  const refused = harness();
  assert.equal((await refused.call(COUNT, counting(start, [BALANCES]))).status, 403);
  assert.equal((await refused.call(COUNT, counting({ ...start, reason: " " }))).status, 400);
  assert.deepEqual(refused.order, []);

  const h = harness();
  const reply = await h.call(COUNT, counting(start));
  assert.equal(reply.status, 201);
  assert.deepEqual(h.order, ["audit", "proxy"]);
  // The backend binds the start to this row: same action, network, position and a gap of 0.
  assert.equal(h.audited[0].action, "admin_console.treasury.count");
  assert.deepEqual(h.audited[0].after_state, {
    network_id: NETWORK,
    position: 120,
    expected_gap: "0",
    reason: "Faucet top-up",
  });
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), {
    ...sent,
    expected_gap: "0",
    console_audit_event_id: h.audited[0].id,
  });
});

test("a Count the audit trail cannot record is not attempted", async () => {
  const h = harness({ ok: false, error: "audit_events is full" });
  const reply = await h.call(COUNT, counting(typed));
  assert.equal(reply.status, 503);
  assert.match(String((reply.body as { error: string }).error), /^This change could not be recorded/);
  assert.deepEqual(h.order, ["audit"], "the backend was called after the audit was refused");
});

test("a refusal comes back as the backend wrote it, status and all", async () => {
  const refusal = {
    error: {
      code: "not_settled",
      message: "the reading's position is not settled: payout_unsettled",
      not_settled_reason: "payout_unsettled",
    },
    request_id: "r1",
  };
  const h = harness({ ok: true }, { status: 409, body: refusal });
  const reply = await h.call(COUNT, counting(typed));
  assert.equal(reply.status, 409);
  assert.deepEqual(reply.body, {
    error: { code: "not_settled", message: refusal.error.message, rule: "payout_unsettled" },
  });
});
