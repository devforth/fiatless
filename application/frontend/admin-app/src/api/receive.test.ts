import test from "node:test";
import assert from "node:assert/strict";

import { assistantView } from "../assistant.js";
import { RECEIVE_KEY } from "../../custom/shared/treasuryReceive.js";
import { catalogKeys } from "../permissions.js";
import { seedRoleGrants } from "../seedRoles.js";
import { CATALOG_ASSETS_SQL } from "./catalog.js";
import { CONSOLE_API_BASE, useBackend } from "./fiatless.js";
import { CHECKPOINT_SQL } from "./overview.js";
import {
  RECEIVE_ADDRESS_SQL,
  RECEIVE_ARRIVALS_SQL,
  RECEIVE_NETWORKS_SQL,
  RECEIVE_STATUS_SQL,
  arrivalStage,
  initReceiveApi,
} from "./receive.js";

const OPTIONS = `${CONSOLE_API_BASE}/receive/options`;
const ADDRESS = `${CONSOLE_API_BASE}/receive/address`;
const ARRIVALS = `${CONSOLE_API_BASE}/receive/arrivals`;
const SIGNET = "11111111-1111-4111-8111-111111111111";
const NILE = "22222222-2222-4222-8222-222222222222";
const BSC = "33333333-3333-4333-8333-333333333333";
const BTC = "aaaaaaaa-0000-4000-8000-000000000001";
const USDT = "aaaaaaaa-0000-4000-8000-000000000002";
const TRX = "aaaaaaaa-0000-4000-8000-000000000003";
const ADDRESSES: Record<string, string> = { [SIGNET]: "tb1qtreasury", [NILE]: "TTreasuryNile", [BSC]: "0xTreasuryBsc" };

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Row = Record<string, unknown>;

const session = (permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "shop@example.com", role: "merchant" },
  permissions,
});

const asset = (id: string, network: string, coin: string, symbol: string, standard: string, state = "active") => ({
  id,
  network_id: network,
  coin_id: coin,
  symbol,
  name: "",
  standard,
  state,
});

// The console's catalog: BTC on signet alone; USDT on Nile and BSC; TRX on Nile. A network with no treasury (no
// wallet_meta) lists nothing; an asset not active, or not running here, is no option.
const CATALOG = [
  { ...asset("b1", SIGNET, BTC, "BTC", "native"), name: "Bitcoin" },
  asset("t1", NILE, TRX, "TRX", "native"),
  asset("u1", NILE, USDT, "USDT", "tron_trc20"),
  asset("u2", BSC, USDT, "USDT", "evm_bep20"),
  asset("x9", "99999999-9999-4999-8999-999999999999", BTC, "BTC", "native"),
  asset("p1", NILE, USDT, "USDP", "tron_trc20", "pending_validation"),
  asset("s1", BSC, TRX, "WTRX", "evm_bep20"),
];
// The backend's runtime catalog: which assets run here (not s1), with fields the console never reads.
const RUNNING = ["b1", "t1", "u1", "u2", "x9", "p1"].map((id) => ({
  id,
  capabilities: { deposit: true, payout: true },
  coin_id: "public",
}));

function rowsFor(sql: string, params: unknown[] = []): Row[] {
  if (sql === CATALOG_ASSETS_SQL) return CATALOG;
  if (sql === RECEIVE_NETWORKS_SQL) {
    return [
      {
        blockchain_id: SIGNET,
        name: "Bitcoin",
        network: "signet",
        chain_code: "btc",
        explorer_url: "https://mempool.space/signet",
      },
      { blockchain_id: NILE, name: "Tron", network: "nile", chain_code: "trx", explorer_url: null },
      { blockchain_id: BSC, name: "BNB Smart Chain", network: "testnet", chain_code: "bsc", explorer_url: null },
    ];
  }
  if (sql === RECEIVE_STATUS_SQL) {
    return [
      { blockchain_id: SIGNET, chain_asset_id: "b1", counted: false, reason: "history_incomplete" },
      { blockchain_id: NILE, chain_asset_id: "u1", counted: true, reason: null },
    ];
  }
  if (sql === CHECKPOINT_SQL)
    return [
      {
        blockchain_id: NILE,
        scanner_lag: "0",
        scanner_stale: false,
        halted_at: null,
        failing: false,
        last_successful_scan_at: "2026-11-22T10:00:00Z",
      },
    ];
  if (sql === RECEIVE_ADDRESS_SQL) return [{ address: ADDRESSES[String(params[0])] }];
  if (sql === RECEIVE_ARRIVALS_SQL) {
    return [
      {
        chain_transaction_id: "tx1",
        blockchain_id: SIGNET,
        chain_name: "Bitcoin",
        network: "SIGNET",
        chain_asset_id: "b1",
        symbol: "BTC",
        amount: "0.01",
        state: "confirming",
        counted: false,
      },
      {
        chain_transaction_id: "tx2",
        blockchain_id: NILE,
        chain_name: "Tron",
        network: "NILE",
        chain_asset_id: "u1",
        symbol: "USDT",
        amount: "25",
        state: "confirmed",
        counted: true,
        tx_hash: "leak",
      },
    ];
  }
  throw new Error(`unexpected query: ${sql}`);
}

function harness(
  options: {
    audit?: { ok: boolean; error?: string };
    backend?: (url: string) => Response;
    query?: (sql: string) => void;
  } = {},
) {
  const routes = new Map<string, Handler>();
  const order: string[] = [];
  const audited: Row[] = [];
  const fetched: string[] = [];
  const app = {
    get: (path: string, handler: Handler) => routes.set(path, handler),
    post: (path: string, handler: Handler) => routes.set(path, handler),
  };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    resource: (id: string) =>
      id === "audit_events"
        ? {
            create: async (row: Row) => {
              order.push("audit");
              audited.push(row);
              return options.audit ?? { ok: true };
            },
          }
        : {
            dataConnector: {
              client: {
                query: async (sql: string, params?: unknown[]) => {
                  order.push(sql === RECEIVE_ADDRESS_SQL ? "address" : "query");
                  options.query?.(sql);
                  return { rows: rowsFor(sql, params) };
                },
              },
            },
          },
  };
  initReceiveApi(app as never, admin as never, "testnet");
  // Two pages, so a reader that stops at the first misses BSC's USDT.
  const backend =
    options.backend ??
    ((url: string) =>
      Response.json(
        url.includes("cursor=")
          ? { data: RUNNING.slice(3), next_cursor: null }
          : { data: RUNNING.slice(0, 3), next_cursor: "page two" },
      ));
  async function get(route: string, permissions: string[], query: Row = {}, body?: unknown) {
    const captured = { status: 200, body: undefined as any, headers: {} as Record<string, string> };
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
    const realError = console.error;
    globalThis.fetch = (async (url: string) => {
      order.push("backend");
      fetched.push(String(url));
      return backend(String(url));
    }) as never;
    useBackend({ url: "http://localhost:8080", key: "console-service-key" });
    console.error = () => {};
    try {
      await routes.get(route)!({ adminUser: session(permissions), query, body }, res);
    } finally {
      globalThis.fetch = realFetch;
      console.error = realError;
      useBackend(null);
    }
    return captured;
  }
  const reveal = (body: unknown, permissions = [RECEIVE_KEY]) => get(ADDRESS, permissions, {}, body);
  return { routes, order, audited, fetched, get, reveal };
}

async function seeded() {
  const { CONSOLE_CATALOG_INPUT } = await import("../index.js");
  const roles = new Map(seedRoleGrants(CONSOLE_CATALOG_INPUT).map((role) => [role.name, role.permissions]));
  return { roles, catalog: catalogKeys(CONSOLE_CATALOG_INPUT) };
}

test("the receive route refuses before any read without the key: the seeded observer, every other key", async () => {
  const { roles, catalog } = await seeded();
  // The routes name the key literally (the route gate tests read it); Home and the payout page share this constant.
  assert.equal(RECEIVE_KEY, "custom:treasury.receive");
  const others = [...catalog].filter((key) => key !== RECEIVE_KEY);
  for (const permissions of [roles.get("observer")!, others]) {
    const h = harness();
    for (const reply of [await h.get(OPTIONS, permissions), await h.reveal({ coin_id: BTC }, permissions)]) {
      assert.equal(reply.status, 403);
      assert.deepEqual(reply.body, { error: `Your role does not hold ${RECEIVE_KEY}` });
    }
    assert.deepEqual(h.order, [], "a refused caller reached the database, the backend or the trail");
  }
  // Positive half: the seeded merchant and operator, and security_admin through the wildcard, are let in.
  for (const permissions of [roles.get("merchant")!, roles.get("operator")!, ["*"]]) {
    const h = harness();
    assert.equal((await h.get(OPTIONS, permissions)).status, 200);
  }
});

test("the receive key opens the audited address only: no list of what arrives at a treasury is served", () => {
  assert.deepEqual([...harness().routes.keys()].sort(), [ADDRESS, ARRIVALS, OPTIONS].sort());
});

test("the options list each treasury's active assets by network with their status, and no address", async () => {
  const h = harness();
  const reply = await h.get(OPTIONS, [RECEIVE_KEY]);
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(Object.keys(reply.body), ["networks"]);
  assert.deepEqual(
    reply.body.networks.map((network: Row) => network.network_id),
    [SIGNET, NILE, BSC],
  );
  const [signet, nile, bsc] = reply.body.networks;
  assert.deepEqual(signet.assets, [
    {
      asset_id: "b1",
      coin_id: BTC,
      symbol: "BTC",
      name: "Bitcoin",
      standard: "native",
      counted: false,
      reason: "history_incomplete",
    },
  ]);
  assert.deepEqual(
    nile.assets.map((entry: Row) => [entry.symbol, entry.counted]),
    [
      ["TRX", null],
      ["USDT", true],
    ],
    "an asset not active is offered",
  );
  assert.deepEqual(
    bsc.assets.map((entry: Row) => entry.symbol),
    ["USDT"],
    "the second page of what runs here was not read, or an asset not running here is offered",
  );
  assert.equal(nile.scanner.scanner_lag, "0");
  assert.equal(signet.scanner, null, "a network the scanner never reported reads unknown, not healthy");
  assert.doesNotMatch(JSON.stringify(reply.body), /Treasury|tb1q/);
  assert.deepEqual(h.audited, [], "listing the options reveals nothing, so it records nothing");
  assert.ok(!h.order.includes("address"));
  assert.deepEqual(
    h.fetched.map((url) => new URL(url).search),
    ["?limit=100", "?limit=100&cursor=page+two"],
  );
});

// A link or a chart in an assistant answer sends a GET with the viewer's session and no click.
test("a GET with a coin and a network still lists only: no address, no audit row", async () => {
  const h = harness();
  const reply = await h.get(OPTIONS, [RECEIVE_KEY], { coin_id: BTC, network_id: SIGNET });
  assert.equal(reply.status, 200);
  assert.deepEqual(Object.keys(reply.body), ["networks"]);
  assert.doesNotMatch(JSON.stringify(reply.body), /tb1qtreasury/);
  assert.deepEqual(h.audited, []);
  assert.ok(!h.order.includes("address"));
});

test("an asset on one network answers its address to a POST, audited first, once", async () => {
  const h = harness();
  const reply = await h.reveal({ coin_id: BTC });
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(reply.body, { address: { network_id: SIGNET, address: "tb1qtreasury" } });
  assert.equal(h.audited.length, 1);
  assert.ok(h.order.indexOf("audit") < h.order.indexOf("address"), `order ${h.order.join(",")}`);
  const row = h.audited[0];
  assert.equal(row.action, "admin_console.treasury.receive");
  assert.equal(row.actor_type, "admin_user");
  assert.equal(row.actor_id, "shop@example.com");
  assert.equal(row.target_type, "blockchain");
  assert.equal(row.target_id, SIGNET);
  assert.deepEqual(row.after_state, { coin_id: BTC });
  // The trail is read more widely than the key: the address itself never enters it.
  assert.doesNotMatch(JSON.stringify(row), /tb1qtreasury/);
});

test("an asset on several networks waits for an explicit network, then answers that one's address", async () => {
  const h = harness();
  const choose = await h.reveal({ coin_id: USDT });
  assert.equal(choose.status, 400, "USDT has no default network");
  assert.deepEqual(choose.body, { error: "That coin is on several networks: name its network_id" });
  assert.equal(h.audited.length, 0);

  const bsc = await h.reveal({ coin_id: USDT, network_id: BSC });
  assert.deepEqual(bsc.body.address, { network_id: BSC, address: "0xTreasuryBsc" });
  // A network alone names the treasury every asset on it shares.
  const nile = await h.reveal({ network_id: NILE });
  assert.deepEqual(nile.body.address, { network_id: NILE, address: "TTreasuryNile" });
  assert.deepEqual(
    h.audited.map((row) => [row.target_id, (row.after_state as Row).coin_id]),
    [
      [BSC, USDT],
      [NILE, null],
    ],
  );
});

test("a reveal whose audit row cannot be written shows nothing", async () => {
  const h = harness({ audit: { ok: false, error: "relation audit_events refused the role fiatless_admin" } });
  const reply = await h.reveal({ coin_id: BTC });
  assert.equal(reply.status, 503);
  assert.doesNotMatch(JSON.stringify(reply.body), /tb1q|fiatless_admin|audit_events/);
  assert.ok(!h.order.includes("address"), "the address was read although nothing recorded who asked");
});

test("a coin or a network no treasury here receives, and a malformed id, are refused before any reveal", async () => {
  const h = harness();
  const elsewhere = "aaaaaaaa-0000-4000-8000-0000000000ff";
  for (const body of [{ coin_id: elsewhere }, { coin_id: BTC, network_id: NILE }, { network_id: elsewhere }]) {
    assert.equal((await h.reveal(body)).status, 404, JSON.stringify(body));
  }
  for (const body of [
    { coin_id: "btc" },
    { network_id: "1 OR 1=1" },
    { coin_id: [BTC, USDT] },
    { coin_id: null },
    {},
    { coin_id: BTC, values: "e30" },
    [BTC],
    undefined,
  ]) {
    assert.equal((await h.reveal(body)).status, 400, JSON.stringify(body));
  }
  assert.deepEqual(h.audited, []);
});

test("an unreadable catalog or database is a state, never their words", async () => {
  const backend = harness({ backend: () => new Response("upstream host db.internal said no", { status: 502 }) });
  for (const fromBackend of [await backend.get(OPTIONS, [RECEIVE_KEY]), await backend.reveal({ coin_id: BTC })]) {
    assert.equal(fromBackend.status, 503);
    assert.deepEqual(fromBackend.body, { error: "The receive options are unavailable" });
  }
  assert.deepEqual(backend.audited, []);

  const database = harness({
    query: () => {
      throw new Error("permission denied for table wallet_meta");
    },
  });
  for (const [route, key] of [
    [OPTIONS, RECEIVE_KEY],
    [ARRIVALS, "custom:balances.read"],
  ]) {
    const reply = await database.get(route, [key]);
    assert.equal(reply.status, 503, route);
    assert.doesNotMatch(JSON.stringify(reply.body), /permission|wallet_meta/);
  }
});

test("the assistant never holds the receive key, whatever its user holds", async () => {
  const { catalog } = await seeded();
  assert.ok(catalog.has(RECEIVE_KEY), "premise: the key is in the vocabulary");
  assert.ok(!assistantView(new Set(["*"]), catalog).includes(RECEIVE_KEY));
  assert.ok(!assistantView(new Set([RECEIVE_KEY]), catalog).includes(RECEIVE_KEY));
});

test("the deposit toasts read is balances.read: the seeded observer is let in, a role without it is refused first", async () => {
  const { roles, catalog } = await seeded();
  const refused = harness();
  const reply = await refused.get(
    ARRIVALS,
    [...catalog].filter((key) => key !== "custom:balances.read"),
  );
  assert.equal(reply.status, 403);
  assert.deepEqual(reply.body, { error: "Your role does not hold custom:balances.read" });
  assert.deepEqual(refused.order, []);
  for (const permissions of [roles.get("observer")!, roles.get("merchant")!, roles.get("operator")!, ["*"]]) {
    assert.equal((await harness().get(ARRIVALS, permissions)).status, 200);
  }
});

test("arrivals name each top-up's stage, amount and network, and nothing that leads to an address", async () => {
  const h = harness();
  const reply = await h.get(ARRIVALS, ["custom:balances.read"]);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(reply.body.arrivals, [
    {
      id: "tx1",
      asset_id: "b1",
      network_id: SIGNET,
      chain_name: "Bitcoin",
      network: "SIGNET",
      symbol: "BTC",
      amount: "0.01",
      stage: "seen",
    },
    {
      id: "tx2",
      asset_id: "u1",
      network_id: NILE,
      chain_name: "Tron",
      network: "NILE",
      symbol: "USDT",
      amount: "25",
      stage: "credited",
    },
  ]);
  assert.doesNotMatch(JSON.stringify(reply.body), /leak/);
  assert.deepEqual(h.audited, [], "reading arrivals reveals nothing, so it records nothing");
  const select = RECEIVE_ARRIVALS_SQL.slice(0, RECEIVE_ARRIVALS_SQL.indexOf("FROM"));
  assert.doesNotMatch(select, /tx_hash|sender|recipient|address/);
  assert.match(
    RECEIVE_ARRIVALS_SQL,
    /pending\.state = 'confirmed' AND pending\.confirmed_at > now\(\) - interval '30 minutes'/,
  );
  assert.match(RECEIVE_ARRIVALS_SQL, /NOT EXISTS \(/, "a transaction our own wallet pays out of is no top-up");
});

test("a top-up is seen in a block, then credited where its network counts by itself, else it needs Count", () => {
  assert.equal(arrivalStage("detected", true), "seen");
  assert.equal(arrivalStage("confirming", true), "seen");
  assert.equal(arrivalStage("confirmed", true), "credited");
  assert.equal(arrivalStage("confirmed", false), "needs_count");
  assert.equal(arrivalStage("confirmed", null), "confirmed", "an unknown counting is never called credited");
});
