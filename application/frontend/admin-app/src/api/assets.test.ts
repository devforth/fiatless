import test from "node:test";
import assert from "node:assert/strict";

import { assetAdmitAudit, assetEnableAudit, coinCreateAudit, coinPriceSourcesAudit, initAssetsApi } from "./assets.js";
import { CATALOG_ASSETS_SQL } from "./catalog.js";
import { CONSOLE_API_BASE, useBackend } from "./fiatless.js";
import { AUDIT_UNWRITTEN, buildConsoleAuditRow } from "../consoleAudit.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const ASSET = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";
const CONTRACT = "0xdAC17F958D2ee523a2206206994597C13D831ec7";

const REFERENCE_READ = "custom:reference.read";
const BLOCKCHAINS_SHOW = "blockchains:show";
const CONFIGURE = "custom:blockchains.configure";
const COIN_CREATE = "coins:create";
const PRICE_SOURCES = "custom:coins.price_sources";
const COIN = "7a3e5c1d-2b4f-4e6a-8c9d-0f1e2d3c4b5a";

const session = (role: unknown, permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role },
  permissions,
});

const operator = session("operator", [REFERENCE_READ, BLOCKCHAINS_SHOW, CONFIGURE, COIN_CREATE, PRICE_SOURCES]);
const observer = session("observer", [REFERENCE_READ, BLOCKCHAINS_SHOW]);
const unknown = session("auditor", []);
const unhooked = { pk: operator.pk, dbUser: { ...operator.dbUser, role: undefined } };

type Handler = (req: unknown, res: unknown) => Promise<void>;

// Routes are captured, not served, and the order of the audit and backend calls is recorded.
function harness(audit: { ok: boolean; error?: string } = { ok: true }, mode: "testnet" | "mainnet" = "testnet") {
  const routes = new Map<string, Handler>();
  const order: string[] = [];
  const rows: Array<Record<string, unknown>> = [];
  const fetched: Array<{ url: string; method?: string; body?: string }> = [];
  const queries: Array<{ sql: string; params: unknown[] }> = [];
  let upstream: { status: number; body: unknown } = { status: 200, body: { ok: true } };
  const app = {
    get: (path: string, handler: Handler) => routes.set(`GET ${path}`, handler),
    post: (path: string, handler: Handler) => routes.set(`POST ${path}`, handler),
  };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    // A money door asks for a fresh second factor: this plugin takes the request as confirmed.
    getPluginByClassName: () => ({ verify: async () => ({ ok: true }) }),
    resource: (id: string) => ({
      async create(record: Record<string, unknown>) {
        order.push("audit");
        rows.push(record);
        return audit;
      },
      dataConnector: {
        client: {
          async query(sql: string, params: unknown[]) {
            assert.equal(id, "blockchains");
            order.push("query");
            queries.push({ sql, params });
            return {
              rows: [
                { id: ASSET, network_id: NETWORK, symbol: "USDT", state: "active", deposit: true, withdraw: false },
              ],
            };
          },
        },
      },
    }),
  };
  initAssetsApi(app as never, admin as never, mode);
  const fetchStub = async (url: string, init?: { method?: string; body?: string }) => {
    order.push("fetch");
    fetched.push({ url, method: init?.method, body: init?.body });
    return new Response(JSON.stringify(upstream.body), {
      status: upstream.status,
      headers: { "content-type": "application/json" },
    });
  };
  const answer = (status: number, body: unknown) => {
    upstream = { status, body };
  };
  return { routes, order, rows, fetched, queries, fetchStub, answer };
}

function response() {
  const captured: { status?: number; body?: unknown } = {};
  const res = {
    status(code: number) {
      captured.status = code;
      return res;
    },
    json(body: unknown) {
      captured.body = body;
      return res;
    },
    setHeader() {
      return res;
    },
    send(body: Buffer) {
      captured.body = JSON.parse(body.toString());
      return res;
    },
    end() {
      return res;
    },
  };
  return { captured, res };
}

async function withProxy<T>(stub: typeof fetch, run: () => Promise<T>): Promise<T> {
  const realFetch = globalThis.fetch;
  globalThis.fetch = stub;
  useBackend({ url: "http://localhost:8080", key: "console-service-key" });
  try {
    return await run();
  } finally {
    globalThis.fetch = realFetch;
    useBackend(null);
  }
}

const DESCRIBE = `GET ${CONSOLE_API_BASE}/networks/:networkId/assets/describe`;
const LIST = `GET ${CONSOLE_API_BASE}/networks/:networkId/assets`;
const COINS = `GET ${CONSOLE_API_BASE}/coins`;
const CREATE_COIN = `POST ${CONSOLE_API_BASE}/coins`;
const ADMIT = `POST ${CONSOLE_API_BASE}/networks/:networkId/assets`;
const ENABLE = `POST ${CONSOLE_API_BASE}/networks/:networkId/assets/:assetId/enable`;
const PRICES = `POST ${CONSOLE_API_BASE}/coins/:coinId/rate-sources`;

const admitBody = { contract: CONTRACT, coin: "usdt", decimals: 6, reason: "USDT on Sepolia for the staging project" };
const enableBody = {
  deposit: true,
  withdraw: false,
  verification_source: "etherscan verified source, matches tether.to",
  reason: "go live",
};
const coinBody = { code: "USDx", name: "USD X", symbol: "USDX", rate_sources: {} };
const pricesBody = { rate_sources: { kraken: "USDXUSD", gemini: "" }, reason: "listed on Kraken" };

test("the token routes are exactly seven, all under the console prefix", () => {
  const { routes } = harness();
  assert.deepEqual([...routes.keys()].sort(), [DESCRIBE, LIST, COINS, CREATE_COIN, PRICES, ADMIT, ENABLE].sort());
});

test("describing a contract is a read of the chain: no audit row, the address forwarded, the answer verbatim", async () => {
  const h = harness();
  const described = {
    network_id: NETWORK,
    standard: "evm_erc20",
    contract: CONTRACT.toLowerCase(),
    name: "Tether USD",
    symbol: "USDT",
    decimals: 6,
    asset_id: null,
    already_admitted: false,
    state: null,
  };
  h.answer(200, described);
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(DESCRIBE)!(
      { adminUser: operator, params: { networkId: NETWORK }, query: { contract: ` ${CONTRACT} ` } },
      res,
    ),
  );
  assert.deepEqual(h.order, ["fetch"], "a read wrote an audit row");
  assert.equal(h.fetched[0].method, "GET");
  assert.ok(
    h.fetched[0].url.endsWith(`/api/v1/networks/${NETWORK}/assets/describe?contract=${encodeURIComponent(CONTRACT)}`),
    h.fetched[0].url,
  );
  assert.equal(captured.status, 200);
  assert.deepEqual(captured.body, described);

  const notAToken = {
    error: { code: "not_a_token", message: "No token contract answers at this address" },
    request_id: "r1",
  };
  h.answer(409, notAToken);
  const refused = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(DESCRIBE)!(
      { adminUser: operator, params: { networkId: NETWORK }, query: { contract: CONTRACT } },
      refused.res,
    ),
  );
  assert.equal(refused.captured.status, 409);
  assert.deepEqual(refused.captured.body, notAToken);

  const calls = h.fetched.length;
  for (const req of [
    { adminUser: operator, params: { networkId: NETWORK }, query: {} },
    { adminUser: operator, params: { networkId: NETWORK }, query: { contract: "   " } },
    { adminUser: operator, params: { networkId: NETWORK }, query: { contract: ["a", "b"] } },
    { adminUser: operator, params: { networkId: "tron' OR 1=1" }, query: { contract: CONTRACT } },
  ]) {
    const bad = response();
    await withProxy(h.fetchStub as never, () => h.routes.get(DESCRIBE)!(req, bad.res));
    assert.equal(bad.captured.status, 400, JSON.stringify(req.query));
  }
  assert.equal(h.fetched.length, calls);
  assert.equal(h.rows.length, 0);
});

test("each write door names its own key in the refusal, before anything is recorded or called", async () => {
  const h = harness();
  for (const adminUser of [observer, unknown, unhooked]) {
    for (const [route, key, req] of [
      [DESCRIBE, CONFIGURE, { adminUser, params: { networkId: NETWORK }, query: { contract: CONTRACT } }],
      [CREATE_COIN, COIN_CREATE, { adminUser, body: coinBody }],
      [PRICES, PRICE_SOURCES, { adminUser, params: { coinId: COIN }, body: pricesBody }],
      [ADMIT, CONFIGURE, { adminUser, params: { networkId: NETWORK }, body: admitBody }],
      [ENABLE, CONFIGURE, { adminUser, params: { networkId: NETWORK, assetId: ASSET }, body: enableBody }],
    ] as const) {
      const { captured, res } = response();
      await withProxy(h.fetchStub as never, () => h.routes.get(route)!(req, res));
      assert.equal(captured.status, 403, `${route} for ${String(adminUser.dbUser.role)}`);
      assert.deepEqual(captured.body, { error: `Your role does not hold ${key}` });
    }
  }
  assert.deepEqual(h.order, []);
});

test("the reads need only their read key; a network's assets come from the console's own catalog", async () => {
  const h = harness();
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(LIST)!(
      { adminUser: observer, params: { networkId: NETWORK }, query: { limit: "100", cursor: "abc", other: "dropped" } },
      res,
    ),
  );
  assert.equal(captured.status ?? 200, 200, "express answers 200 when no status is set");
  assert.deepEqual(captured.body, {
    data: [{ id: ASSET, network_id: NETWORK, symbol: "USDT", state: "active", deposit: true, withdraw: false }],
  });
  assert.deepEqual(
    h.queries,
    [{ sql: CATALOG_ASSETS_SQL, params: [false, NETWORK] }],
    "this mode's catalog, that network",
  );
  assert.equal(h.fetched.length, 0, "the merchant API was asked for a network's assets");

  const refused = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(LIST)!({ adminUser: observer, params: { networkId: "1 OR 1=1" }, query: {} }, refused.res),
  );
  assert.equal(refused.captured.status, 400);

  h.answer(200, { data: [{ id: "c1", code: "usdt", name: "Tether", symbol: "USDT", logo_url: null }] });
  const coins = response();
  await withProxy(h.fetchStub as never, () => h.routes.get(COINS)!({ adminUser: observer, query: {} }, coins.res));
  assert.equal(coins.captured.status, 200);
  assert.deepEqual(
    coins.captured.body,
    { data: [{ id: "c1", code: "usdt", name: "Tether", symbol: "USDT" }] },
    "the adapter copies what the listing dialogs read",
  );
  assert.ok(h.fetched.at(-1)!.url.endsWith("/api/v1/coins"), h.fetched.at(-1)!.url);
  assert.equal(h.fetched.at(-1)!.method, "GET");

  const nobody = response();
  await withProxy(h.fetchStub as never, () => h.routes.get(COINS)!({ adminUser: unknown, query: {} }, nobody.res));
  assert.equal(nobody.captured.status, 403);
  assert.equal(h.rows.length, 0, "a read wrote an audit row");
});

test("creating a coin through the door is audited as the native hook's action, then sent through the adapter", async () => {
  const h = harness();
  const created = { id: "c1", code: "usdx", name: "USD X", symbol: "USDX", logo_url: null };
  h.answer(201, created);
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () => h.routes.get(CREATE_COIN)!({ adminUser: operator, body: coinBody }, res));
  assert.deepEqual(h.order, ["audit", "fetch"], "the human must be on record before the service key is used");
  assert.equal(h.rows[0].action, "admin_console.coins.create");
  assert.equal(h.rows[0].actor_id, "ops@example.com");
  assert.equal(h.rows[0].target_type, "coin");
  assert.equal(h.rows[0].target_id, "usdx");
  // Every field, so the backend matches the row to the body it is sent; and the row's id, which names the person.
  const whole = { ...coinBody, logo_url: "" };
  assert.deepEqual(h.rows[0].after_state, whole);
  assert.ok(h.fetched[0].url.endsWith("/api/v1/coins"), h.fetched[0].url);
  assert.equal(h.fetched[0].method, "POST");
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), { ...whole, console_audit_event_id: h.rows[0].id });
  assert.equal(captured.status, 201);
  assert.deepEqual(captured.body, { id: "c1" }, "the new coin's id, copied: its page opens by it");

  h.answer(409, { error: { code: "resource_conflict", message: 'coin "usdx" already exists' }, request_id: "r" });
  const duplicate = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(CREATE_COIN)!({ adminUser: operator, body: coinBody }, duplicate.res),
  );
  assert.equal(duplicate.captured.status, 409);
  assert.deepEqual(duplicate.captured.body, {
    error: { code: "resource_conflict", message: 'coin "usdx" already exists' },
  });
});

// A coin's price sources decide what its payouts count against the limits: naming them on a create takes their own key,
// refused before anything is recorded or sent; a coin with none needs coins:create alone.
test("creating a coin with price sources takes custom:coins.price_sources too", async () => {
  const h = harness();
  h.answer(201, { id: "c1", code: "usdx", name: "USD X", symbol: "USDX", logo_url: null });
  const creator = session("operator", [REFERENCE_READ, COIN_CREATE]);
  const priced = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(CREATE_COIN)!(
      { adminUser: creator, body: { ...coinBody, rate_sources: { kraken: "USDXUSD" } } },
      priced.res,
    ),
  );
  assert.equal(priced.captured.status, 403);
  assert.match(JSON.stringify(priced.captured.body), /custom:coins\.price_sources/);
  assert.deepEqual(h.order, [], "nothing was recorded or sent");
  const bare = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(CREATE_COIN)!({ adminUser: creator, body: coinBody }, bare.res),
  );
  assert.equal(bare.captured.status, 201);
});

test("admitting a token is audited against the network, then forwarded to it with the body intact", async () => {
  const h = harness();
  const admitted = {
    chain_asset_id: ASSET,
    revision: 7,
    asset_count: 3,
    already_admitted: false,
    status: "adopted",
    message: "USDT is admitted",
  };
  h.answer(202, admitted);
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(ADMIT)!({ adminUser: operator, params: { networkId: NETWORK }, body: admitBody }, res),
  );
  assert.deepEqual(h.order, ["audit", "fetch"]);
  assert.equal(h.rows[0].action, "admin_console.assets.admit");
  assert.equal(h.rows[0].target_type, "blockchain");
  assert.equal(h.rows[0].target_id, NETWORK);
  assert.deepEqual(h.rows[0].after_state, admitBody);
  assert.deepEqual(h.rows[0].metadata, {
    submitted_fields: Object.keys(admitBody),
    actor_role: "operator",
    actor_account_id: "9f6c1d20-0000-4000-8000-000000000001",
  });
  assert.ok(h.fetched[0].url.endsWith(`/api/v1/networks/${NETWORK}/assets`), h.fetched[0].url);
  assert.equal(h.fetched[0].method, "POST");
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), { ...admitBody, console_audit_event_id: h.rows[0].id });
  assert.equal(captured.status, 202);
  assert.deepEqual(captured.body, admitted);

  for (const [status, body] of [
    [200, { ...admitted, already_admitted: true, status: "admitted" }],
    [
      409,
      {
        error: { code: "decimals_mismatch", message: "the contract reports 18 decimals, the request says 6" },
        request_id: "r1",
      },
    ],
    [400, { error: { code: "invalid_request", message: "unknown coin" }, request_id: "r1" }],
  ] as const) {
    h.answer(status, body);
    const again = response();
    await withProxy(h.fetchStub as never, () =>
      h.routes.get(ADMIT)!({ adminUser: operator, params: { networkId: NETWORK }, body: admitBody }, again.res),
    );
    assert.equal(again.captured.status, status);
    assert.deepEqual(again.captured.body, body);
  }

  const rows = h.rows.length;
  const bad = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(ADMIT)!({ adminUser: operator, params: { networkId: "../wallets" }, body: admitBody }, bad.res),
  );
  assert.equal(bad.captured.status, 400);
  assert.equal(h.rows.length, rows, "a malformed network id was audited");
});

test("enabling an asset is audited against the asset, then forwarded under its network", async () => {
  const h = harness();
  const enabled = { chain_asset_id: ASSET, verified_position: 123, verified_block_hash: "0xabc", audit_event_id: "e1" };
  h.answer(200, enabled);
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(ENABLE)!(
      { adminUser: operator, params: { networkId: NETWORK, assetId: ASSET }, body: enableBody },
      res,
    ),
  );
  assert.deepEqual(h.order, ["audit", "fetch"]);
  assert.equal(h.rows[0].action, "admin_console.assets.enable");
  assert.equal(h.rows[0].target_type, "chain_asset");
  assert.equal(h.rows[0].target_id, ASSET);
  assert.deepEqual(h.rows[0].after_state, enableBody);
  assert.ok(h.fetched[0].url.endsWith(`/api/v1/networks/${NETWORK}/assets/${ASSET}/enable`), h.fetched[0].url);
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), { ...enableBody, console_audit_event_id: h.rows[0].id });
  assert.equal(captured.status, 200);
  assert.deepEqual(captured.body, enabled);

  const notPending = { error: { code: "asset_not_pending", message: "the asset is active" }, request_id: "r1" };
  h.answer(409, notPending);
  const refused = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(ENABLE)!(
      { adminUser: operator, params: { networkId: NETWORK, assetId: ASSET }, body: enableBody },
      refused.res,
    ),
  );
  assert.equal(refused.captured.status, 409);
  assert.deepEqual(refused.captured.body, notPending);

  const rows = h.rows.length;
  for (const params of [
    { networkId: NETWORK, assetId: "../wallets" },
    { networkId: "x", assetId: ASSET },
  ]) {
    const bad = response();
    await withProxy(h.fetchStub as never, () =>
      h.routes.get(ENABLE)!({ adminUser: operator, params, body: enableBody }, bad.res),
    );
    assert.equal(bad.captured.status, 400, JSON.stringify(params));
  }
  assert.equal(h.rows.length, rows, "a malformed id was audited");
});

test("on mainnet every door works as on testnet: a change is audited first, then forwarded", async () => {
  const h = harness(undefined, "mainnet");
  // An answer every door reads: the coin list's data and a new coin's id.
  h.answer(200, { data: [], id: COIN });
  for (const [route, req, path, audited] of [
    [
      DESCRIBE,
      { adminUser: operator, params: { networkId: NETWORK }, query: { contract: CONTRACT } },
      `/api/v1/networks/${NETWORK}/assets/describe?contract=${CONTRACT}`,
      false,
    ],
    [COINS, { adminUser: operator, query: {} }, "/api/v1/coins", false],
    [CREATE_COIN, { adminUser: operator, body: coinBody }, "/api/v1/coins", true],
    [
      PRICES,
      { adminUser: operator, params: { coinId: COIN }, body: pricesBody },
      `/api/v1/coins/${COIN}/rate-sources`,
      true,
    ],
    [
      ADMIT,
      { adminUser: operator, params: { networkId: NETWORK }, body: admitBody },
      `/api/v1/networks/${NETWORK}/assets`,
      true,
    ],
    [
      ENABLE,
      { adminUser: operator, params: { networkId: NETWORK, assetId: ASSET }, body: enableBody },
      `/api/v1/networks/${NETWORK}/assets/${ASSET}/enable`,
      true,
    ],
  ] as const) {
    h.order.length = 0;
    const { captured, res } = response();
    await withProxy(h.fetchStub as never, () => h.routes.get(route)!(req, res));
    assert.equal(captured.status ?? 200, 200, route);
    assert.deepEqual(h.order, audited ? ["audit", "fetch"] : ["fetch"], route);
    assert.ok(h.fetched.at(-1)?.url.endsWith(path), `${route} reached ${h.fetched.at(-1)?.url}`);
  }

  // The network's asset list is the console's own read of this mode's networks.
  h.order.length = 0;
  const list = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(LIST)!({ adminUser: observer, params: { networkId: NETWORK }, query: {} }, list.res),
  );
  assert.equal(list.captured.status ?? 200, 200);
  assert.deepEqual(h.order, ["query"]);
  assert.deepEqual(h.queries.at(-1)?.params, [true, NETWORK]);
});

test("a change the audit trail cannot record is not attempted", async () => {
  const h = harness({ ok: false, error: "audit_events is full" });
  for (const [route, req] of [
    [CREATE_COIN, { adminUser: operator, body: coinBody }],
    [PRICES, { adminUser: operator, params: { coinId: COIN }, body: pricesBody }],
    [ADMIT, { adminUser: operator, params: { networkId: NETWORK }, body: admitBody }],
    [ENABLE, { adminUser: operator, params: { networkId: NETWORK, assetId: ASSET }, body: enableBody }],
  ] as const) {
    const { captured, res } = response();
    await withProxy(h.fetchStub as never, () => h.routes.get(route)!(req, res));
    assert.equal(captured.status, 503, route);
    assert.equal(
      (captured.body as { error: string }).error,
      AUDIT_UNWRITTEN,
      "the store's own words reached the operator",
    );
  }
  assert.deepEqual(h.order, ["audit", "audit", "audit", "audit"], "the backend was called after the audit was refused");
});

test("the audit builders name the target and produce rows in the console namespace", () => {
  const coin = coinCreateAudit(operator as never, { code: " USDx ", name: "USD X" });
  assert.equal(coin.targetId, "usdx");
  assert.equal(coinCreateAudit(operator as never, {}).targetId, "unspecified");
  assert.equal(buildConsoleAuditRow(coin as never).action, "admin_console.coins.create");

  const admit = assetAdmitAudit(operator as never, NETWORK, admitBody);
  assert.equal(admit.targetType, "blockchain");
  assert.equal(admit.targetId, NETWORK);
  assert.deepEqual(admit.after, admitBody);
  assert.deepEqual(admit.metadata.submitted_fields, ["contract", "coin", "decimals", "reason"]);
  assert.equal(buildConsoleAuditRow(admit as never).action, "admin_console.assets.admit");

  const enable = assetEnableAudit(operator as never, ASSET, enableBody);
  assert.equal(enable.targetType, "chain_asset");
  assert.equal(enable.targetId, ASSET);
  assert.deepEqual(enable.after, enableBody);
  assert.equal(buildConsoleAuditRow(enable as never).action, "admin_console.assets.enable");
});

// These doors audited the raw body before the backend validated it, so a credential stayed in the trail.
test("an asset door's audit keeps only the backend's fields, each of its type, so no credential a body carries is kept", () => {
  const rowOf = (entry: unknown) =>
    JSON.stringify(buildConsoleAuditRow(entry as never, "00000000-0000-4000-8000-000000000001"));
  const admit = assetAdmitAudit(operator as never, NETWORK, {
    contract: "0xabc",
    rate_sources: { coingecko: { api_key: "SENTINEL-NESTED" } },
    apikey: "SENTINEL-TOP",
  });
  assert.deepEqual(admit.after, { contract: "0xabc" });
  assert.deepEqual(admit.metadata.submitted_fields, ["contract"]);
  assert.ok(!rowOf(admit).includes("SENTINEL"), rowOf(admit));
  const coin = coinCreateAudit(operator as never, {
    code: "usdt",
    api_key: "SENTINEL-TOPLEVEL-APIKEY",
    meta: { rate_sources: { btse: { uuid: "x", key: "SENTINEL-NESTED-KEY" } } },
    rate_sources: { kraken: { pair: "USDTUSD", api_secret: "SENTINEL-SECRET" } },
  });
  assert.deepEqual(coin.after, { code: "usdt" });
  assert.ok(!rowOf(coin).includes("SENTINEL"), rowOf(coin));
  const probe = assetAdmitAudit(operator as never, NETWORK, { rpc_url: "https://rpc.example/KEY123", password: "p" });
  assert.deepEqual(probe.after, {});
  assert.ok(!rowOf(probe).includes("KEY123"));
});

test("a body the backend would not read as sent is refused before an audit row or a call", async () => {
  const h = harness();
  for (const [route, params, body] of [
    [CREATE_COIN, {}, { ...coinBody, rate_sources: { kraken: { pair: "ZZUSD", api_secret: "S" } } }],
    [CREATE_COIN, {}, { ...coinBody, apikey: "S" }],
    [CREATE_COIN, {}, { ...coinBody, Code: "usdy" }],
    [ADMIT, { networkId: NETWORK }, { ...admitBody, Decimals: 18 }],
    [ADMIT, { networkId: NETWORK }, { ...admitBody, decimals: "6" }],
    [ENABLE, { networkId: NETWORK, assetId: ASSET }, { ...enableBody, Withdraw: true }],
    [ENABLE, { networkId: NETWORK, assetId: ASSET }, "deposit=true"],
    [PRICES, { coinId: COIN }, { ...pricesBody, code: "usdy" }],
    [PRICES, { coinId: COIN }, { ...pricesBody, rate_sources: { kraken: { pair: "USDXUSD" } } }],
    [PRICES, { coinId: COIN }, { ...pricesBody, rate_sources: ["kraken"] }],
  ] as const) {
    const { captured, res } = response();
    await withProxy(h.fetchStub as never, () => h.routes.get(route)!({ adminUser: operator, params, body }, res));
    assert.equal(captured.status, 400, `${route} ${JSON.stringify(body)}`);
    assert.match(String((captured.body as { error?: unknown }).error), /^This request takes a JSON object of /);
  }
  assert.deepEqual(h.order, [], "a refused body was recorded or forwarded");
});

test("a coin's price sources are audited against the coin, then forwarded to it with the body intact", async () => {
  const h = harness();
  const set = { id: COIN, code: "usdx", rate_sources: { kraken: "USDXUSD" }, audit_event_id: "e1" };
  h.answer(200, set);
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(PRICES)!({ adminUser: operator, params: { coinId: COIN }, body: pricesBody }, res),
  );
  assert.deepEqual(h.order, ["audit", "fetch"], "the human must be on record before the service key is used");
  assert.equal(h.rows[0].action, "admin_console.coins.price_sources");
  assert.equal(h.rows[0].target_type, "coin");
  assert.equal(h.rows[0].target_id, COIN);
  assert.deepEqual(h.rows[0].after_state, pricesBody, "a blank instrument is what removes its provider: it is kept");
  assert.ok(h.fetched[0].url.endsWith(`/api/v1/coins/${COIN}/rate-sources`), h.fetched[0].url);
  assert.equal(h.fetched[0].method, "POST");
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), { ...pricesBody, console_audit_event_id: h.rows[0].id });
  assert.equal(captured.status, 200);
  assert.deepEqual(captured.body, set);

  const taken = {
    error: "price source already in use: rate_sources.kraken: USDXUSD already prices the coin usdy",
    request_id: "r",
  };
  h.answer(409, taken);
  const refused = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(PRICES)!({ adminUser: operator, params: { coinId: COIN }, body: pricesBody }, refused.res),
  );
  assert.equal(refused.captured.status, 409);
  assert.deepEqual(refused.captured.body, taken);

  const rows = h.rows.length;
  const bad = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(PRICES)!({ adminUser: operator, params: { coinId: "usdx" }, body: pricesBody }, bad.res),
  );
  assert.equal(bad.captured.status, 400);
  assert.equal(h.rows.length, rows, "a malformed coin id was audited");
  assert.equal(
    coinPriceSourcesAudit(operator as never, COIN, { rate_sources: { kraken: "X" }, api_key: "S" }).after.api_key,
    undefined,
    "the trail keeps only the backend's fields",
  );
});
