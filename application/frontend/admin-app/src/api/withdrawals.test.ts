import assert from "node:assert/strict";
import test from "node:test";

import { CONSOLE_API_BASE, proxyToFiatless, useBackend } from "./fiatless.js";
import { CATALOG_ASSETS_SQL, CATALOG_NETWORKS_SQL } from "./catalog.js";
import { QUEUED_SQL } from "./overview.js";
import { HELD_BY_SQL, PAYOUT_SQL, initWithdrawalsApi } from "./withdrawals.js";
import {
  notSpendableReason,
  treasuryFloor,
  usesDestinationTag,
  type AssetOption,
} from "../../custom/shared/withdrawalForm.js";

useBackend({ url: "http://localhost:8080", key: "console-service-key" });

const REFERENCE_READ = "custom:reference.read";
const WITHDRAWALS_CREATE = "custom:withdrawals.create";

const session = (role: unknown, permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role },
  permissions,
});

const humanSession = session("operator", [REFERENCE_READ, WITHDRAWALS_CREATE]);
const catalogReader = session("observer", [REFERENCE_READ]);
const SUBMISSION_ID = "5e2d1f8a-3c4b-4d6e-8f90-1a2b3c4d5e6f";
const ASSET_ID = "311d52dc-f56b-40b3-b77d-b68fab806e29";
const ADDRESS = "TVjsyZ7fYF3qLF6BQgPmTEZy1xrNNyVAAA";
const submission = () => ({
  submission_id: SUBMISSION_ID,
  asset_id: ASSET_ID,
  amount: "125.500000",
  destination: { address: ADDRESS, tag: "" },
  fee_policy: "normal",
  reason: "payout batch 7",
});
const queued = { id: "c17401b0-2256-438c-b9fd-4b860c9216a7", status: "queued" };

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Route = { method: string; path: string; handler: Handler };
type Sent = { url: string; method: string; headers: Record<string, string>; body: unknown };

function consoleWith(
  options: {
    audit?: { ok: boolean; error?: string };
    backend?: (url: string) => Response;
    ownRows?: Array<Record<string, unknown>> | Error | ((sql: string) => Array<Record<string, unknown>>);
  } = {},
) {
  const queries: Array<{ sql: string; params: unknown[] }> = [];
  const routes: Route[] = [];
  const rows: Array<Record<string, unknown>> = [];
  const order: string[] = [];
  const requests: Sent[] = [];
  const app = {
    get: (path: string, handler: Handler) => routes.push({ method: "GET", path, handler }),
    post: (path: string, handler: Handler) => routes.push({ method: "POST", path, handler }),
  };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    resource(id: string) {
      if (id === "wallets") {
        return {
          dataConnector: {
            client: {
              async query(sql: string, params: unknown[]) {
                queries.push({ sql, params });
                if (options.ownRows instanceof Error) throw options.ownRows;
                return { rows: typeof options.ownRows === "function" ? options.ownRows(sql) : (options.ownRows ?? []) };
              },
            },
          },
        };
      }
      assert.equal(id, "audit_events");
      return {
        async create(record: Record<string, unknown>) {
          rows.push(record);
          order.push("audit");
          return options.audit ?? { ok: true };
        },
      };
    },
  };
  initWithdrawalsApi(app as never, admin as never, "testnet");
  const backend = async (url: string | URL | Request, init?: RequestInit) => {
    order.push("backend");
    requests.push({
      url: String(url),
      method: String(init?.method),
      headers: { ...(init?.headers as Record<string, string>) },
      body: typeof init?.body === "string" ? JSON.parse(init.body) : init?.body,
    });
    if (options.backend) return options.backend(String(url));
    return new Response(JSON.stringify(queued), {
      status: 202,
      headers: { "content-type": "application/json" },
    });
  };
  return { routes, rows, order, requests, backend, queries };
}

function response() {
  const captured: { status: number; body: unknown; headers: Record<string, unknown> } = {
    status: 200,
    body: undefined,
    headers: {},
  };
  const res = {
    status(code: number) {
      captured.status = code;
      return res;
    },
    json(body: unknown) {
      captured.body = body;
      return res;
    },
    setHeader(name: string, value: unknown) {
      captured.headers[name.toLowerCase()] = value;
      return res;
    },
    send(body: unknown) {
      captured.body = Buffer.isBuffer(body) ? JSON.parse(body.toString("utf8")) : body;
      return res;
    },
    end() {
      return res;
    },
  };
  return { captured, res };
}

async function call(c: ReturnType<typeof consoleWith>, route: Route, req: Record<string, unknown>) {
  const { captured, res } = response();
  const realFetch = globalThis.fetch;
  globalThis.fetch = c.backend as typeof fetch;
  try {
    await route.handler(req, res);
  } finally {
    globalThis.fetch = realFetch;
  }
  return captured;
}

const post = (c: ReturnType<typeof consoleWith>, body: unknown, session: unknown = humanSession) =>
  call(
    c,
    c.routes.find((r) => r.method === "POST")!,
    { adminUser: session, body },
  );

test("the withdrawal routes sit under the console prefix, and only the money route needs custom:withdrawals.create", async () => {
  const c = consoleWith();
  assert.deepEqual(c.routes.map((r) => `${r.method} ${r.path}`).sort(), [
    `GET ${CONSOLE_API_BASE}/withdrawals/:id/shortfall`,
    `GET ${CONSOLE_API_BASE}/withdrawals/access`,
    `GET ${CONSOLE_API_BASE}/withdrawals/destination-check`,
    `GET ${CONSOLE_API_BASE}/withdrawals/fee-estimate`,
    `GET ${CONSOLE_API_BASE}/withdrawals/options`,
    `POST ${CONSOLE_API_BASE}/withdrawals`,
  ]);
  for (const route of c.routes) assert.ok(route.path.startsWith("/admin/"), route.path);

  for (const refused of [
    catalogReader,
    session("superadmin", []),
    { dbUser: { id: "u", email: "nobody@example.com", role: undefined } },
  ]) {
    const answer = await post(c, submission(), refused);
    assert.equal(answer.status, 403, String(refused.dbUser.role));
    assert.deepEqual(answer.body, { error: `Your role does not hold ${WITHDRAWALS_CREATE}` });
  }
  assert.deepEqual(c.rows, [], "a refused session still wrote evidence");
  assert.deepEqual(c.requests, [], "a refused session still reached the backend");

  const options = c.routes.find((r) => r.path.endsWith("/withdrawals/options"))!;
  assert.equal(
    (await call(c, options, { adminUser: catalogReader })).status,
    403,
    `${REFERENCE_READ} alone lists what a payout can use`,
  );
  assert.deepEqual(c.queries, [], "a refused read reached the database");
});

test("the access read asks the api for the console's own key and answers only whether it creates payouts", async () => {
  const withScopes = (scopes: string[]) =>
    consoleWith({
      backend: () =>
        new Response(JSON.stringify({ id: "fiatless-console", scopes }), {
          status: 200,
          headers: { "content-type": "application/json" },
        }),
    });
  const access = (c: ReturnType<typeof consoleWith>) => c.routes.find((r) => r.path.endsWith("/withdrawals/access"))!;

  const without = withScopes(["admin:chains", "admin:sweep", "ledger:read", "wallets:write", "webhooks:manage"]);
  assert.deepEqual((await call(without, access(without), { adminUser: humanSession })).body, {
    creates_payouts: false,
  });
  assert.deepEqual(
    without.requests.map((r) => `${r.method} ${r.url}`),
    ["GET http://localhost:8080/api/v1/key"],
  );
  const holding = withScopes(["admin:chains", "ledger:read", "payouts:write"]);
  assert.deepEqual((await call(holding, access(holding), { adminUser: humanSession })).body, { creates_payouts: true });

  const refused = withScopes(["payouts:write"]);
  assert.equal((await call(refused, access(refused), { adminUser: catalogReader })).status, 403);
  assert.deepEqual(refused.requests, [], "a role without custom:withdrawals.create still asked the api");
});

test("evidence is written before the backend is called and carries every field", async () => {
  const c = consoleWith();
  const outcome = await post(c, submission());
  assert.equal(outcome.status, 202);
  assert.deepEqual(outcome.body, queued);
  assert.deepEqual(c.order, ["audit", "backend"]);
  assert.equal(c.rows.length, 1);
  const row = c.rows[0];
  assert.equal(row.action, "admin_console.withdrawals.create");
  assert.equal(row.target_type, "withdrawal");
  assert.equal(row.target_id, SUBMISSION_ID);
  assert.equal(row.actor_id, "ops@example.com");
  assert.deepEqual(row.after_state, {
    external_id: `console:${SUBMISSION_ID}`,
    asset_id: ASSET_ID,
    amount: "125.500000",
    destination: { address: ADDRESS, tag: null },
    fee_policy: "normal",
    reason: "payout batch 7",
  });
  const sent = c.requests[0].body as { external_id: string };
  assert.equal((row.after_state as { external_id: string }).external_id, sent.external_id);
});

test("when the evidence cannot be written, the backend is never called", async () => {
  const c = consoleWith({ audit: { ok: false, error: "permission denied for table audit_events" } });
  const outcome = await post(c, submission());
  assert.equal(outcome.status, 503);
  assert.match(String((outcome.body as { error: string }).error), /^This change could not be recorded/);
  assert.deepEqual(c.order, ["audit"]);
});

test("the backend receives exactly the contract's request", async () => {
  const c = consoleWith();
  await post(c, submission());
  assert.equal(c.requests.length, 1);
  const request = c.requests[0];
  assert.equal(new URL(request.url).pathname, "/api/v1/payouts");
  assert.equal(request.method, "POST");
  assert.deepEqual(request.headers, {
    Authorization: "Bearer console-service-key",
    "Content-Type": "application/json",
  });
  // The amount stays the operator's string, the console's own fields stay behind, and an absent tag is omitted, not null.
  assert.deepEqual(request.body, {
    asset: ASSET_ID,
    amount: "125.500000",
    destination: { address: ADDRESS },
    fee_policy: "normal",
    external_id: `console:${SUBMISSION_ID}`,
  });

  const tagged = consoleWith();
  await post(tagged, {
    ...submission(),
    destination: { address: "rN7n7otQDd6FczFgLdSqtcsAUxDkw6fzRH", tag: "12345" },
  });
  assert.deepEqual((tagged.requests[0].body as { destination: unknown }).destination, {
    address: "rN7n7otQDd6FczFgLdSqtcsAUxDkw6fzRH",
    tag: 12345,
  });
});

test("a retry of the same submission carries the same external_id; a new submission a new one; none is minted here", async () => {
  const c = consoleWith();
  await post(c, submission());
  // The double-click, or the retry after a lost response.
  await post(c, submission());
  assert.equal(c.requests.length, 2);
  const externalId = `console:${SUBMISSION_ID}`;
  const externalIds = () => c.requests.map((request) => (request.body as { external_id: string }).external_id);
  assert.deepEqual(externalIds(), [externalId, externalId]);
  assert.deepEqual(c.requests[0].body, c.requests[1].body);
  assert.deepEqual(
    c.rows.map((row) => (row.after_state as { external_id: string }).external_id),
    [externalId, externalId],
  );

  const other = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d";
  await post(c, { ...submission(), submission_id: other });
  assert.equal(externalIds()[2], `console:${other}`);

  for (const missing of [undefined, "", "not-a-uuid", 42]) {
    const outcome = await post(c, { ...submission(), submission_id: missing });
    assert.equal(outcome.status, 400, JSON.stringify(missing));
  }
  assert.equal(c.requests.length, 3);
  assert.equal(c.rows.length, 3);
});

test("what the backend refuses reaches the operator as written, and a lost backend is a 502", async () => {
  const refusal = {
    error: { code: "asset_unavailable", message: "asset is not enabled for withdrawal" },
    request_id: "r-1",
  };
  const refusing = consoleWith({
    backend: () =>
      new Response(JSON.stringify(refusal), { status: 422, headers: { "content-type": "application/json" } }),
  });
  const outcome = await post(refusing, submission());
  assert.equal(outcome.status, 422);
  assert.deepEqual(outcome.body, { error: refusal.error });

  const unreachable = consoleWith({
    backend: () => {
      throw new TypeError("fetch failed");
    },
  });
  const lost = await post(unreachable, submission());
  assert.equal(lost.status, 502);
  // The attempt is still on record: the backend may well have received it.
  assert.equal(unreachable.rows.length, 1);
});

test("the amount is refused at the boundary when float-shaped, and never converted", async () => {
  const c = consoleWith();
  for (const amount of [125.5, "1e3", "-1", "01", ".5", "12,5", "0", "", null]) {
    const outcome = await post(c, { ...submission(), amount });
    assert.equal(outcome.status, 400, JSON.stringify(amount));
  }
  assert.deepEqual(c.requests, []);
  assert.deepEqual(c.rows, []);
});

// The console's own catalog rows, and the backend's runtime catalog with its network fields named anything at all.
const CATALOG_NETWORKS = [
  { id: "n-xrpl", name: "XRPL", network: "TESTNET", chain_code: "xrpl" },
  { id: "n-sol", name: "Solana", network: "DEVNET", chain_code: "solana" },
  { id: "n-tron", name: "Tron", network: "NILE", chain_code: "tron" },
];
const CATALOG_ASSETS = [
  { id: "a-xrp", network_id: "n-xrpl", coin_code: "xrp", symbol: "XRP", standard: "native", decimals: null },
  { id: "a-sol", network_id: "n-sol", coin_code: "sol", symbol: "SOL", standard: "native", decimals: 9 },
  { id: "a-usdc", network_id: "n-sol", coin_code: "usdc", symbol: "USDC", standard: "solana_spl", decimals: 6 },
  { id: "a-trx", network_id: "n-tron", coin_code: "trx", symbol: "TRX", standard: "native", decimals: 6 },
  { id: "a-off", network_id: "n-tron", coin_code: "off", symbol: "OFF", standard: "native", decimals: 6 },
  { id: "a-gone", network_id: "n-gone", coin_code: "gone", symbol: "GONE", standard: "native", decimals: 6 },
  { id: "a-stopped", network_id: "n-tron", coin_code: "stop", symbol: "STOP", standard: "native", decimals: 6 },
];
const RUNNING = [
  { id: "a-xrp", capabilities: { payout: true }, code: "tron", chain_code: "tron", family: "tron", testnet: false },
  { id: "a-sol", capabilities: { payout: true }, code: "xrpl", chain_code: "xrpl" },
  { id: "a-usdc", capabilities: { payout: true } },
  { id: "a-trx", capabilities: { payout: true } },
  { id: "a-off", capabilities: { payout: false } },
  { id: "a-gone", capabilities: { payout: true } },
];
const catalogRows = (sql: string) =>
  sql === CATALOG_NETWORKS_SQL ? CATALOG_NETWORKS : sql === CATALOG_ASSETS_SQL ? CATALOG_ASSETS : [];

async function payoutChoices(pages: unknown[] = [{ data: RUNNING, next_cursor: null }]) {
  const answers = [...pages];
  const c = consoleWith({ ownRows: catalogRows, backend: () => Response.json(answers.shift()) });
  const answer = await call(
    c,
    c.routes.find((r) => r.path.endsWith("/withdrawals/options"))!,
    { adminUser: humanSession },
  );
  return { c, answer, options: (answer.body as { assets: AssetOption[] }).assets };
}

test("New payout lists what the backend pays out now, named and coded by the console's own catalog", async () => {
  const { c, answer, options } = await payoutChoices();
  assert.equal(answer.status, 200);
  assert.equal(answer.headers["cache-control"], "no-store");
  assert.deepEqual(
    options.map((option) => option.label),
    ["SOL · Solana", "USDC · Solana", "TRX · Tron", "XRP · XRPL"],
    "an asset not paying out now, not running here, or of no catalog network is offered",
  );
  assert.deepEqual(
    c.queries.map((query) => query.params),
    [[false], [false, null]],
    "this mode's catalog, every network",
  );
  const url = new URL(c.requests[0].url);
  assert.equal(
    `${url.pathname}?${url.searchParams}`,
    "/api/v1/assets?limit=100",
    "the runtime catalog is read whole, unfiltered",
  );
  assert.equal(c.requests[0].method, "GET");
  assert.equal(c.rows.length, 0, "a read wrote evidence");
  const usdc = options.find((option) => option.value === "a-usdc")!;
  assert.deepEqual(
    [usdc.coinCode, usdc.destinationType, usdc.usesTag, usdc.decimals],
    ["usdc", "wallet_owner", false, 6],
  );
  assert.ok(
    options.every((option) => !option.takesFeePolicy),
    "a network that is not EVM offers a payout speed",
  );

  // Every page, then nothing more.
  const paged = await payoutChoices([
    { data: RUNNING.slice(0, 2), next_cursor: "next/page" },
    { data: RUNNING.slice(2), next_cursor: null },
  ]);
  assert.equal(paged.options.length, 4);
  assert.equal(new URL(paged.c.requests[1].url).searchParams.get("cursor"), "next/page");

  const broken = consoleWith({
    ownRows: catalogRows,
    backend: () => new Response("db.internal refused", { status: 500 }),
  });
  const realError = console.error;
  console.error = () => {};
  const failed = await call(
    broken,
    broken.routes.find((r) => r.path.endsWith("/withdrawals/options"))!,
    { adminUser: humanSession },
  ).finally(() => {
    console.error = realError;
  });
  assert.equal(failed.status, 503);
  assert.doesNotMatch(JSON.stringify(failed.body), /db\.internal/);
});

test("an XRPL network keeps its Tag and its reserve floor, and Solana its rent floor, whatever the public fields are called", async () => {
  const { options } = await payoutChoices();
  const xrp = options.find((option) => option.value === "a-xrp")!;
  const sol = options.find((option) => option.value === "a-sol")!;
  assert.deepEqual(
    [xrp.chainCode, xrp.usesTag, xrp.destinationType, xrp.decimals],
    ["xrpl", true, "address", null],
    "the XRPL payout lost its Tag field",
  );
  assert.equal(sol.usesTag, false, "a Solana payout asks for a Tag");
  assert.equal(usesDestinationTag("xrpl"), true);

  const reserves = [{ blockchain_id: "n-xrpl", reserve: "10.000000" }];
  const unspendable = (confirmed: string) => ({ confirmed, held: "0", available: "0", spendable: false });
  assert.equal(treasuryFloor(xrp, reserves), "10.000000");
  assert.equal(notSpendableReason(unspendable("9.5"), xrp, reserves), "Below the 10 XRP the treasury must keep.");
  assert.equal(treasuryFloor(sol, null), "0.00089088");
  assert.equal(
    notSpendableReason(unspendable("0.0005"), sol, null),
    "Below the 0.00089088 SOL the treasury must keep.",
  );
  const trx = options.find((option) => option.value === "a-trx")!;
  assert.equal(treasuryFloor(trx, reserves), "0", "a network with no floor keeps one");
});

test("an extra header cannot replace the service credential or the content type", async () => {
  const c = consoleWith();
  const { captured, res } = response();
  const realFetch = globalThis.fetch;
  globalThis.fetch = c.backend as typeof fetch;
  try {
    await proxyToFiatless({ body: {} }, res as never, "/api/v1/payouts", "POST", {
      Authorization: "Bearer stolen",
      "Content-Type": "text/plain",
      "X-Extra": "kept",
    });
  } finally {
    globalThis.fetch = realFetch;
  }
  assert.equal(captured.status, 202);
  assert.deepEqual(c.requests[0].headers, {
    Authorization: "Bearer console-service-key",
    "Content-Type": "application/json",
    "X-Extra": "kept",
  });
});

const NETWORK_ID = "ad16e7b1-48e9-4439-97df-6a0d0d71cfeb";
const check = (c: ReturnType<typeof consoleWith>, query: Record<string, unknown>, who: unknown = humanSession) =>
  call(
    c,
    c.routes.find((r) => r.path.endsWith("/destination-check"))!,
    { adminUser: who, query },
  );

test("the destination check names our treasury or a customer's address, and says nothing of anyone else's", async () => {
  const treasury = consoleWith({ ownRows: [{ treasury: true, customer: null, chain_name: "Tron", network: "NILE" }] });
  assert.deepEqual(
    (await check(treasury, { network_id: NETWORK_ID, address: " TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o " })).body,
    { kind: "treasury", network: "Tron Nile" },
  );
  assert.deepEqual(
    treasury.queries[0].params,
    [NETWORK_ID, "TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o"],
    "the address reaches the query trimmed",
  );

  const customer = consoleWith({
    ownRows: [{ treasury: false, customer: "cust-1042", chain_name: "Tron", network: "NILE" }],
  });
  assert.deepEqual((await check(customer, { network_id: NETWORK_ID, address: ADDRESS })).body, {
    kind: "customer",
    customer: "cust-1042",
  });

  const stranger = consoleWith({ ownRows: [{ treasury: false, customer: null, chain_name: "Tron", network: "NILE" }] });
  assert.deepEqual((await check(stranger, { network_id: NETWORK_ID, address: ADDRESS })).body, { kind: null });
});

test("the destination check needs custom:withdrawals.create, a network id and an address, and hides database errors", async () => {
  const c = consoleWith({ ownRows: [] });
  const refused = await check(c, { network_id: NETWORK_ID, address: ADDRESS }, catalogReader);
  assert.equal(refused.status, 403);
  assert.deepEqual(refused.body, { error: `Your role does not hold ${WITHDRAWALS_CREATE}` });
  for (const query of [
    { address: ADDRESS },
    { network_id: "nope", address: ADDRESS },
    { network_id: NETWORK_ID, address: "  " },
    { network_id: NETWORK_ID, address: "x".repeat(257) },
  ]) {
    assert.equal((await check(c, query)).status, 400, JSON.stringify(query));
  }
  assert.deepEqual(c.queries, [], "a refused or malformed check reached the database");

  const broken = consoleWith({ ownRows: new Error('relation "wallet_meta" does not exist for role fiatless_admin') });
  const answer = await check(broken, { network_id: NETWORK_ID, address: ADDRESS });
  assert.equal(answer.status, 503);
  assert.deepEqual(answer.body, { error: "The destination check is unavailable" });
});

const PAYOUT_ID = "c17401b0-2256-438c-b9fd-4b860c9216a7";
const treasuryOverview = (payable: string) => () =>
  Response.json({
    networks: [
      {
        network_id: NETWORK_ID,
        name: "Tron",
        namespace: "tron",
        assets: [{ asset_id: ASSET_ID, symbol: "USDT", payable }],
      },
    ],
  });
const shortOf = (status: string) => (sql: string) =>
  sql === PAYOUT_SQL
    ? [{ blockchain_id: NETWORK_ID, chain_asset_id: ASSET_ID, status }]
    : sql === QUEUED_SQL
      ? [{ blockchain_id: NETWORK_ID, chain_asset_id: ASSET_ID, queued_count: 1, queued: "125.500000" }]
      : [];
const shortfallOf = (c: ReturnType<typeof consoleWith>, who: unknown, id: unknown = PAYOUT_ID) =>
  call(
    c,
    c.routes.find((r) => r.path.endsWith("/:id/shortfall"))!,
    { adminUser: who, params: { id } },
  );

test("a queued payout's own read names what its asset's queue is short, and who may top up", async () => {
  const merchant = session("merchant", ["withdrawals:show", "custom:balances.read", "custom:treasury.receive"]);
  const observer = session("observer", ["withdrawals:show", "custom:balances.read"]);
  for (const [who, canTopUp] of [
    [merchant, true],
    [observer, false],
  ] as const) {
    const c = consoleWith({ ownRows: shortOf("queued"), backend: treasuryOverview("100.25") });
    const answer = await shortfallOf(c, who);
    assert.equal(answer.status, 200);
    assert.equal(answer.headers["cache-control"], "no-store");
    assert.deepEqual(answer.body, {
      can_top_up: canTopUp,
      waiting_reason: null,
      held_by: [],
      shortfalls: [
        {
          network_id: NETWORK_ID,
          asset_id: ASSET_ID,
          symbol: "USDT",
          queued: "125.500000",
          queued_count: 1,
          payable: "100.25",
          shortfall: "25.25",
        },
      ],
    });
  }
  // A payout past the queue, or an asset the treasury can fund, is short of nothing.
  assert.deepEqual(
    (await shortfallOf(consoleWith({ ownRows: shortOf("broadcast"), backend: treasuryOverview("1") }), merchant)).body,
    { shortfalls: [], can_top_up: true, waiting_reason: null, held_by: [] },
  );
  assert.deepEqual(
    (await shortfallOf(consoleWith({ ownRows: shortOf("queued"), backend: treasuryOverview("125.5") }), merchant)).body,
    { shortfalls: [], can_top_up: true, waiting_reason: null, held_by: [] },
  );
});

// The transfers that hold a queued payout, from the release door's own list, for a reader of
// treasury incidents (the balances key); without it they are unknown and not read, and a payout past the queue is held
// by none.
test("a queued payout's own read names the outside transfers that hold it, as the release door lists them", async () => {
  const INCIDENT_ID = "0b6f2a1e-7c3d-4e5f-8a9b-0c1d2e3f4a5b";
  const holder = { incident_id: INCIDENT_ID, tx_hash: "ab".repeat(32) };
  const heldOf = (status: string) => (sql: string) => (sql === HELD_BY_SQL ? [holder] : shortOf(status)(sql));
  const reader = session("operator", ["withdrawals:show", "custom:balances.read"]);
  const held = consoleWith({ ownRows: heldOf("queued"), backend: treasuryOverview("125.5") });
  assert.deepEqual(((await shortfallOf(held, reader)).body as { held_by?: unknown }).held_by, [holder]);
  assert.deepEqual(held.queries.find((query) => query.sql === HELD_BY_SQL)?.params, [PAYOUT_ID]);
  const blind = consoleWith({ ownRows: heldOf("queued"), backend: treasuryOverview("125.5") });
  assert.equal(
    ((await shortfallOf(blind, session("auditor", ["withdrawals:show"]))).body as { held_by?: unknown }).held_by,
    null,
  );
  const sent = consoleWith({ ownRows: heldOf("broadcast"), backend: treasuryOverview("125.5") });
  assert.deepEqual(((await shortfallOf(sent, reader)).body as { held_by?: unknown }).held_by, []);
  for (const c of [blind, sent])
    assert.ok(!c.queries.some((query) => query.sql === HELD_BY_SQL), "holders read for nobody");
});

// The page names a hold no lane wrote down, read from the merchant API's waiting_reason.
test("a queued payout's own read says why it waits, as getPayout answers it", async () => {
  const held = (url: string) =>
    new URL(url).pathname === `/api/v1/payouts/${PAYOUT_ID}`
      ? Response.json({ id: PAYOUT_ID, status: "queued", waiting_reason: "needs_operator" })
      : treasuryOverview("125.5")();
  const reasonOf = async (c: ReturnType<typeof consoleWith>, who: unknown) =>
    ((await shortfallOf(c, who)).body as { waiting_reason?: unknown }).waiting_reason;
  for (const who of [
    session("merchant", ["withdrawals:show", "custom:balances.read"]),
    session("auditor", ["withdrawals:show"]),
  ]) {
    const c = consoleWith({ ownRows: shortOf("queued"), backend: held });
    assert.equal(await reasonOf(c, who), "needs_operator");
    assert.ok(
      c.requests.some(
        (request) => request.method === "GET" && new URL(request.url).pathname === `/api/v1/payouts/${PAYOUT_ID}`,
      ),
    );
  }
  // Past the queue nothing holds it, and the backend is not asked.
  const sent = consoleWith({ ownRows: shortOf("broadcast"), backend: held });
  assert.equal(await reasonOf(sent, session("merchant", ["withdrawals:show"])), null);
  assert.deepEqual(sent.requests, []);
});

test("the payout shortfall needs withdrawals:show, a payout id, and the balances key to read a balance", async () => {
  const c = consoleWith({ ownRows: shortOf("queued"), backend: treasuryOverview("1") });
  const refused = await shortfallOf(
    c,
    session("merchant", ["custom:balances.read", "custom:treasury.receive", "withdrawals:list"]),
  );
  assert.equal(refused.status, 403);
  assert.equal((await shortfallOf(c, session("operator", ["withdrawals:show"]), "not-a-uuid")).status, 400);
  assert.deepEqual([c.queries, c.requests], [[], []], "a refused read reached the database or the backend");
  // Unknown, not none: without the balances key the payable is not this session's to read; why it waits is.
  const blind = await shortfallOf(c, session("auditor", ["withdrawals:show", "custom:treasury.receive"]));
  assert.deepEqual(blind.body, { shortfalls: null, can_top_up: true, waiting_reason: null, held_by: null });
  assert.deepEqual(
    c.queries.map((query) => query.sql),
    [PAYOUT_SQL],
    "a blind read reached the balances or the holders",
  );
  assert.deepEqual(
    c.requests.map((request) => new URL(request.url).pathname),
    [`/api/v1/payouts/${PAYOUT_ID}`],
    "a blind read reached the treasury overview",
  );

  const missing = consoleWith({ ownRows: [], backend: treasuryOverview("1") });
  assert.equal(
    (await shortfallOf(missing, session("operator", ["withdrawals:show", "custom:balances.read"]))).status,
    404,
  );
  const broken = consoleWith({
    ownRows: shortOf("queued"),
    backend: () => new Response("db.internal refused", { status: 500 }),
  });
  const realError = console.error;
  console.error = () => {};
  const failed = await shortfallOf(broken, session("operator", ["withdrawals:show", "custom:balances.read"])).finally(
    () => {
      console.error = realError;
    },
  );
  assert.equal(failed.status, 503);
  assert.doesNotMatch(JSON.stringify(failed.body), /db\.internal/);
});

const estimateOf = (c: ReturnType<typeof consoleWith>, who: unknown, query: Record<string, unknown>) =>
  call(
    c,
    c.routes.find((r) => r.path.endsWith("/withdrawals/fee-estimate"))!,
    { adminUser: who, query },
  );
const priced = () =>
  Response.json({
    network_id: NETWORK_ID,
    native_symbol: "TRX",
    fee: "0.345",
    reserve: "15.4",
    payable: "0",
    needs: "15.4",
    has: "10",
  });

// The form's fee line, priced by the payout lane's dry run, for whoever may send a payout.
test("the fee estimate asks the backend for exactly the form's payout, and hides the treasury from a session without balances", async () => {
  const sender = session("operator", [WITHDRAWALS_CREATE, "custom:balances.read"]);
  const c = consoleWith({ backend: priced });
  const answer = await estimateOf(c, sender, {
    asset_id: ASSET_ID,
    address: ` ${ADDRESS} `,
    amount: "25",
    fee_policy: "fast",
  });
  assert.equal(answer.status, 200);
  assert.equal(answer.headers["cache-control"], "no-store");
  assert.deepEqual(answer.body, {
    native_symbol: "TRX",
    fee: "0.345",
    reserve: "15.4",
    payable: "0",
    needs: "15.4",
    has: "10",
  });
  const url = new URL(c.requests[0].url);
  assert.equal(url.pathname, "/api/v1/admin/payouts/fee-estimate");
  assert.deepEqual(Object.fromEntries(url.searchParams), {
    asset: ASSET_ID,
    destination: ADDRESS,
    amount: "25",
    fee_policy: "fast",
  });
  assert.equal(c.requests[0].method, "GET");
  assert.equal(c.rows.length, 0, "a read wrote evidence");

  const blind = await estimateOf(consoleWith({ backend: priced }), session("merchant", [WITHDRAWALS_CREATE]), {
    asset_id: ASSET_ID,
    address: ADDRESS,
    amount: "25",
  });
  assert.deepEqual(
    blind.body,
    { native_symbol: "TRX", fee: "0.345", reserve: "15.4", payable: null, needs: "15.4", has: null },
    "a session that may not read balances learned the treasury's",
  );

  const refused = consoleWith({ backend: priced });
  assert.equal(
    (await estimateOf(refused, catalogReader, { asset_id: ASSET_ID, address: ADDRESS, amount: "25" })).status,
    403,
  );
  for (const query of [
    { address: ADDRESS, amount: "25" },
    { asset_id: ASSET_ID, amount: "25" },
    { asset_id: ASSET_ID, address: ADDRESS, amount: "1e3" },
    { asset_id: ASSET_ID, address: ADDRESS, amount: "25", fee_policy: "turbo" },
  ]) {
    assert.equal((await estimateOf(refused, sender, query)).status, 400, JSON.stringify(query));
  }
  assert.deepEqual(refused.requests, [], "a refused or malformed estimate reached the backend");
});
