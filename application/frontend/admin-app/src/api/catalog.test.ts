import assert from "node:assert/strict";
import test from "node:test";
import { COINS_SQL, DEPLOYMENTS_SQL, RATE_PROVIDERS_SQL, RATE_SOURCES_SQL, initCatalogApi } from "./catalog.js";
import type { RouteHandler } from "./route.js";
import { RATE_PROVIDERS } from "../../custom/shared/rateSources.js";

type Handler = RouteHandler;
type Query = { sql: string; params: unknown[] | undefined };

const session = (permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role: "operator" },
  permissions,
});

// The console's own routes over a fake database: what each statement answers, and what was asked.
function routes(rowsFor: (sql: string) => Record<string, unknown>[], mode: "testnet" | "mainnet" = "testnet") {
  const handlers = new Map<string, Handler>();
  const authorized = new Set<Handler>();
  const queries: Query[] = [];
  initCatalogApi(
    {
      get(path: string, handler: Handler) {
        handlers.set(path, handler);
      },
      post() {},
    } as never,
    {
      express: {
        authorize(handler: Handler) {
          authorized.add(handler);
          return handler;
        },
      },
      resource() {
        return {
          dataConnector: {
            client: {
              async query(sql: string, params?: unknown[]) {
                queries.push({ sql, params });
                return { rows: rowsFor(sql) };
              },
            },
          },
        };
      },
    } as never,
    mode,
  );
  const invoke = async (path: string, adminUser: unknown) => {
    const handler = handlers.get(path);
    assert.ok(handler && authorized.has(handler), `${path} is not registered behind AdminForth's authorization`);
    let statusCode = 200;
    let result: unknown;
    const headers: Record<string, string> = {};
    const response = {
      setHeader(name: string, value: string) {
        headers[name] = value;
      },
      status(value: number) {
        statusCode = value;
        return response;
      },
      json(value: unknown) {
        result = value;
      },
    };
    await handler!({ adminUser } as never, response as never);
    return { statusCode, result, headers };
  };
  return { invoke, queries };
}

const COIN = { id: "c8bedab4-d38a-5b49-b74d-650853bc9597", code: "usdt", name: "Tether USD", symbol: "USDT" };
const DEPLOYMENT = {
  id: "3f6e0f4e-1b7a-4c8e-9d0e-0a2b3c4d5e6f",
  coin_id: COIN.id,
  network_id: "ad16e7b1-48e9-4439-97df-6a0d0d71cfeb",
  network_name: "Tron",
  network: "NILE",
  chain_code: "tron",
  standard: "tron_trc20",
  decimals: 6,
  identity: { contract_address: "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf" },
  state: "active",
  deposit: true,
  withdraw: true,
  sweep: false,
};

test("the Assets page reads every coin and this mode's deployments from the database, behind coins:list", async (t) => {
  const fetched = t.mock.method(globalThis, "fetch", async () => new Response("{}"));
  const { invoke, queries } = routes((sql) =>
    sql === COINS_SQL ? [COIN] : sql === DEPLOYMENTS_SQL ? [DEPLOYMENT] : [],
  );

  for (const refused of [session([]), session(["custom:reference.read", "coins:show", "blockchains:list"])]) {
    assert.deepEqual(await invoke("/admin/api/deployments", refused), {
      statusCode: 403,
      result: { error: "Your role does not hold coins:list" },
      headers: {},
    });
  }
  assert.deepEqual(queries, [], "a session without coins:list reached the database");

  const answer = await invoke("/admin/api/deployments", session(["coins:list"]));
  assert.equal(answer.statusCode, 200);
  assert.equal(answer.headers["Cache-Control"], "no-store");
  assert.deepEqual(answer.result, { coins: [COIN], deployments: [DEPLOYMENT] });
  assert.deepEqual(queries, [
    { sql: COINS_SQL, params: [] },
    { sql: DEPLOYMENTS_SQL, params: [false] },
  ]);

  // A mainnet console lists mainnet's networks, the same read with the mode turned.
  const mainnet = routes(
    (sql) => (sql === COINS_SQL ? [COIN] : sql === DEPLOYMENTS_SQL ? [DEPLOYMENT] : []),
    "mainnet",
  );
  await mainnet.invoke("/admin/api/deployments", session(["*"]));
  assert.deepEqual(mainnet.queries.at(-1), { sql: DEPLOYMENTS_SQL, params: [true] });
  assert.equal(fetched.mock.callCount(), 0, "the Assets page asked the merchant API");
});

test("the Prices page reads each source and whether anything collects from the rate tables, behind custom:reference.read", async (t) => {
  const fetched = t.mock.method(globalThis, "fetch", async () => new Response("{}"));
  const SOURCE = {
    coin_code: "usdt",
    provider: "kraken",
    instrument: "USDTZUSD",
    enabled: false,
    reason: "outlier",
    price: "1.0001",
  };
  let polls: Record<string, unknown>[] = [
    { provider: "btse", next_poll_at: "2026-11-21T12:00:00Z", polling: false },
    { provider: "kraken", next_poll_at: "2026-11-21T12:05:00Z", polling: true },
  ];
  const { invoke, queries } = routes((sql) =>
    sql === COINS_SQL ? [COIN] : sql === RATE_SOURCES_SQL ? [SOURCE] : sql === RATE_PROVIDERS_SQL ? polls : [],
  );

  assert.equal(
    (await invoke("/admin/api/rates/sources", session(["page:/rates", "custom:rate_sources.configure"]))).statusCode,
    403,
  );
  assert.equal(queries.length, 0, "a session without custom:reference.read reached the database");

  const answer = await invoke("/admin/api/rates/sources", session(["custom:reference.read"]));
  assert.equal(answer.statusCode, 200);
  assert.equal(answer.headers["Cache-Control"], "no-store");
  // Only what the page shows leaves: no coin id, no poll bookkeeping.
  assert.deepEqual(answer.result, {
    coins: [{ code: "usdt", name: "Tether USD", symbol: "USDT" }],
    sources: [SOURCE],
    providers: [
      { provider: "btse", next_poll_at: "2026-11-21T12:00:00Z" },
      { provider: "kraken", next_poll_at: "2026-11-21T12:05:00Z" },
    ],
    collecting: true,
  });
  assert.deepEqual(queries.find((query) => query.sql === RATE_SOURCES_SQL)?.params, [
    RATE_PROVIDERS.map((provider) => provider.name),
  ]);

  // One provider still polled is collection running; none, or no provider at all, is collection off.
  polls = [{ provider: "kraken", next_poll_at: "2026-11-21T11:00:00Z", polling: false }];
  assert.equal(
    ((await invoke("/admin/api/rates/sources", session(["*"]))).result as { collecting: boolean }).collecting,
    false,
  );
  polls = [];
  assert.equal(
    ((await invoke("/admin/api/rates/sources", session(["*"]))).result as { collecting: boolean }).collecting,
    false,
  );
  assert.equal(fetched.mock.callCount(), 0, "the Prices page asked the merchant API for its sources");
});

test("a failed read answers a state and logs its cause, never the database's words", async (t) => {
  const logged = t.mock.method(globalThis.console, "error", () => {});
  const { invoke } = routes(() => {
    throw new Error("permission denied for view chain_asset_deployments");
  });
  assert.deepEqual(await invoke("/admin/api/deployments", session(["*"])), {
    statusCode: 503,
    result: { error: "Assets are unavailable" },
    headers: { "Cache-Control": "no-store" },
  });
  assert.deepEqual(await invoke("/admin/api/rates/sources", session(["*"])), {
    statusCode: 503,
    result: { error: "Price sources are unavailable" },
    headers: { "Cache-Control": "no-store" },
  });
  assert.match(String(logged.mock.calls[0].arguments[0]), /permission denied for view chain_asset_deployments/);
});

test("the reads name the view and the rate tables, never chain_assets or the legacy tokens", () => {
  assert.match(DEPLOYMENTS_SQL, /FROM public\.chain_asset_deployments AS deployment/);
  for (const statement of [COINS_SQL, DEPLOYMENTS_SQL, RATE_SOURCES_SQL, RATE_PROVIDERS_SQL]) {
    assert.doesNotMatch(statement, /public\.(chain_assets|tokens)\b/);
  }
});
