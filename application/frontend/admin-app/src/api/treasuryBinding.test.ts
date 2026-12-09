import test from "node:test";
import assert from "node:assert/strict";

import { initTreasuryBindingApi } from "./treasuryBinding.js";
import { CONSOLE_API_BASE, useBackend } from "./fiatless.js";
import {
  REBIND_DOOR,
  haltedBindings,
  parseStartOverSubmission,
  startOverRefusal,
  type TreasuryBinding,
} from "../../custom/shared/treasuryBinding.js";

const NETWORK = "4d1f8e2a-6b3c-4a5d-9e7f-1a2b3c4d5e6f";
const DOOR = "custom:treasury.rebind";
const BOUND = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7";
const DERIVED = "TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio";
const LIST = `GET ${CONSOLE_API_BASE}/treasury-bindings`;
const REBIND = `POST ${CONSOLE_API_BASE}/treasury-bindings/:networkId/start-over`;
const NAME = "Tron Nile";

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

const session = (permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "owner@example.com", role: "security_admin" },
  permissions,
});
const BINDINGS = {
  networks: [
    {
      network_id: NETWORK,
      state: "halted",
      bound_address: BOUND,
      derived_address: DERIVED,
      last_rebind: null,
      start_over: {
        reason: "seed_changed",
        network_name: NAME,
        customer_addresses: 2,
        payments: 3,
        payouts: 1,
        sweeps: 0,
        in_flight: 0,
        assets: [{ asset_id: NETWORK, symbol: "TRX", ledger: "10", at_treasury: "100", at_customer_addresses: "4" }],
      },
    },
    {
      network_id: "5e2f8e2a-6b3c-4a5d-9e7f-1a2b3c4d5e6f",
      state: "bound",
      bound_address: DERIVED,
      derived_address: null,
      last_rebind: {
        revision: 1,
        previous_address: BOUND,
        address: DERIVED,
        at: "2026-11-24T10:00:00Z",
        by: "owner@example.com",
        left_behind: [{ asset_id: NETWORK, amount: "100", position: 7, read_at: "2026-11-24T09:59:00Z" }],
      },
      start_over: null,
      treasury_used_before: true,
    },
  ],
};
const valid = { typed_name: NAME, reason: "The first start used the staging seed" };

// Routes are captured, not served; `order` records whether the audit row or the backend call came first.
function harness(upstream: { status: number; body: unknown } = { status: 200, body: BINDINGS }) {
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
          return { ok: true };
        },
      };
    },
  };
  initTreasuryBindingApi(app as never, admin as never);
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
    };
    const realFetch = globalThis.fetch;
    globalThis.fetch = (async (url: string, init?: { method?: string; body?: string }) => {
      order.push("proxy");
      fetched.push({ url, method: init?.method, body: init?.body });
      return new Response(JSON.stringify(upstream.body), {
        status: upstream.status,
        headers: { "content-type": "application/json" },
      });
    }) as never;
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

test("the door is two routes under the console prefix, and the dialog asks for the key the route checks", () => {
  assert.deepEqual([...harness().routes.keys()], [LIST, REBIND]);
  assert.equal(REBIND_DOOR, DOOR);
});

// Key isolation: the halt is everybody's news, the addresses only the re-binder's.
test("every balance reader learns which network is halted; only the re-bind key reads its addresses", async () => {
  const h = harness();
  const plain = await h.call(LIST, {
    adminUser: session(["custom:balances.read", "custom:treasury.receive", "custom:treasury.count"]),
  });
  assert.equal(plain.status, 200);
  assert.equal(plain.headers["Cache-Control"], "no-store");
  const hidden = (plain.body as { networks: TreasuryBinding[] }).networks;
  assert.deepEqual(
    hidden.map((row) => [row.state, row.bound_address, row.derived_address, row.last_rebind?.previous_address ?? null]),
    [
      ["halted", null, null, null],
      ["bound", null, null, null],
    ],
  );
  assert.deepEqual(
    hidden[1].last_rebind?.left_behind,
    [{ chain_asset_id: NETWORK, amount: "100" }],
    "amounts are no secret",
  );
  assert.deepEqual(
    hidden[0].start_over?.assets.map((asset) => asset.at_treasury),
    ["100"],
    "what goes is no secret either",
  );
  assert.deepEqual(
    hidden.map((row) => row.treasury_used_before),
    [false, true],
    "every balance reader is warned",
  );
  assert.ok(!JSON.stringify(plain.body).includes(BOUND) && !JSON.stringify(plain.body).includes(DERIVED));

  for (const permissions of [[DOOR, "custom:balances.read"], ["*"]]) {
    const shown = (await h.call(LIST, { adminUser: session(permissions) })).body as { networks: TreasuryBinding[] };
    assert.deepEqual(
      shown.networks.map((row) => [row.bound_address, row.derived_address]),
      [
        [BOUND, DERIVED],
        [DERIVED, null],
      ],
    );
    assert.equal(shown.networks[1].last_rebind?.previous_address, BOUND);
  }
  assert.equal((await h.call(LIST, { adminUser: session([DOOR]) })).status, 403, "reading balances is its own key");
  assert.deepEqual(
    new Set(h.fetched.map((call) => new URL(call.url).pathname)),
    new Set(["/api/v1/admin/treasury-bindings"]),
  );
});

test("without its own key the start-over refuses before any audit row or backend call", async () => {
  const h = harness({ status: 200, body: { status: "pending_restart", left_behind: [] } });
  const neighbours = [
    "custom:balances.read",
    "custom:treasury.count",
    "custom:treasury.receive",
    "custom:blockchains.configure",
    "blockchains:show",
    "blockchains:edit",
  ];
  for (const permissions of [neighbours, []]) {
    const reply = await h.call(REBIND, {
      adminUser: session(permissions),
      params: { networkId: NETWORK },
      body: valid,
    });
    assert.equal(reply.status, 403);
    assert.deepEqual(reply.body, { error: `Your role does not hold ${DOOR}` });
  }
  assert.deepEqual(h.order, []);
  // Positive half: refusing everybody would pass the above.
  assert.equal(
    (await h.call(REBIND, { adminUser: session([DOOR]), params: { networkId: NETWORK }, body: valid })).status,
    200,
  );
  assert.equal(
    (await h.call(REBIND, { adminUser: session(["*"]), params: { networkId: NETWORK }, body: valid })).status,
    200,
  );
});

test("the audit row comes first, names the person, and records the name typed and the reason", async () => {
  const h = harness({ status: 200, body: { status: "pending_restart", left_behind: [] } });
  const reply = await h.call(REBIND, {
    adminUser: session([DOOR]),
    params: { networkId: NETWORK.toUpperCase() },
    body: {
      typed_name: ` ${valid.typed_name} `,
      reason: `  ${valid.reason}  `,
      console_audit_event_id: "forged",
      address: BOUND,
    },
  });
  assert.equal(reply.status, 200);
  assert.deepEqual(h.order, ["audit", "proxy"], "the audit row must land before the backend call");
  const row = h.audited[0];
  assert.deepEqual(
    [row.action, row.actor_id, row.target_type, row.target_id],
    ["admin_console.treasury.start_over", "owner@example.com", "blockchain", NETWORK],
  );
  assert.deepEqual(row.after_state, valid);
  assert.equal(new URL(h.fetched[0].url).pathname, `/api/v1/admin/treasury-bindings/${NETWORK}/start-over`);
  // Nothing the browser sent rides along: the address is the backend's own.
  assert.deepEqual(JSON.parse(h.fetched[0].body!), { ...valid, console_audit_event_id: row.id });
});

test("a submission the backend would refuse never leaves the console", async () => {
  const h = harness();
  for (const [networkId, body] of [
    ["not-a-uuid", valid],
    [NETWORK, { ...valid, typed_name: "  " }],
    [NETWORK, { ...valid, typed_name: "x".repeat(256) }],
    [NETWORK, { ...valid, reason: "" }],
    [NETWORK, { ...valid, reason: "a\nb" }],
  ] as const) {
    const reply = await h.call(REBIND, { adminUser: session([DOOR]), params: { networkId }, body });
    assert.equal(reply.status, 400, JSON.stringify(body));
  }
  assert.deepEqual(h.order, []);
});

test("the name is typed back trimmed, and a banner names only halted networks", () => {
  const parsed = parseStartOverSubmission(NETWORK, { typed_name: ` ${NAME} `, reason: "x" });
  assert.deepEqual(parsed, { ok: true, value: { network_id: NETWORK, typed_name: NAME, reason: "x" } });
  assert.deepEqual(
    haltedBindings(BINDINGS.networks as unknown as TreasuryBinding[]).map((row) => row.network_id),
    [NETWORK],
  );
  // A reset test network stays bound, and is named for its start-over.
  const reset = { ...BINDINGS.networks[1], start_over: { ...BINDINGS.networks[0].start_over, reason: "chain_reset" } };
  assert.deepEqual(
    haltedBindings([reset] as unknown as TreasuryBinding[]).map((row) => row.network_id),
    [reset.network_id],
  );
});

test("each refusal reads in plain words, and an unknown one keeps the backend's", () => {
  for (const code of [
    "network_not_halted",
    "typed_name_mismatch",
    "rebind_pending_restart",
    "payout_in_flight",
    "network_busy",
    "rows_still_referenced",
  ]) {
    const text = startOverRefusal(409, { error: { code, message: "backend words" } });
    assert.ok(!text.includes("backend words") && !text.includes("[object Object]"), `${code}: ${text}`);
  }
  assert.equal(
    startOverRefusal(409, { error: { code: "something_new", message: "backend words" } }),
    "backend words (something_new)",
  );
});
