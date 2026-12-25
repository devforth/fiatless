import test from "node:test";
import assert from "node:assert/strict";

import { assetAdmitAudit, assetEnableAudit, coinCreateAudit, coinPriceSourcesAudit, initAssetsApi } from "./assets.js";
import { CATALOG_ASSETS_SQL } from "./catalog.js";
import { harness, session } from "./testHarness.js";
import { buildConsoleAuditRow } from "../consoleAudit.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const ASSET = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";
const CONTRACT = "0xdAC17F958D2ee523a2206206994597C13D831ec7";

const REFERENCE_READ = "custom:reference.read";
const BLOCKCHAINS_SHOW = "blockchains:show";
const CONFIGURE = "custom:blockchains.configure";
const COIN_CREATE = "coins:create";
const PRICE_SOURCES = "custom:coins.price_sources";
const COIN = "7a3e5c1d-2b4f-4e6a-8c9d-0f1e2d3c4b5a";

const operator = session([REFERENCE_READ, BLOCKCHAINS_SHOW, CONFIGURE, COIN_CREATE, PRICE_SOURCES]);
const observer = session([REFERENCE_READ, BLOCKCHAINS_SHOW]);
const unknown = session([]);

const LISTED = { id: ASSET, network_id: NETWORK, symbol: "USDT", state: "active", deposit: true, withdraw: false };

function assets(mode: "testnet" | "mainnet" = "testnet") {
  const h = harness((app, admin) => initAssetsApi(app, admin, mode), { query: () => [LISTED], stepUp: true });
  const answer = (status: number, body: unknown) => {
    h.fakes.backend = () => Response.json(body, { status });
  };
  return Object.assign(h, { answer });
}

const DESCRIBE = "GET /networks/:networkId/assets/describe";
const LIST = "GET /networks/:networkId/assets";
const COINS = "GET /coins";
const CREATE_COIN = "POST /coins";
const ADMIT = "POST /networks/:networkId/assets";
const ENABLE = "POST /networks/:networkId/assets/:assetId/enable";
const PRICES = "POST /coins/:coinId/rate-sources";

const admitBody = { contract: CONTRACT, coin: "usdt", decimals: 6, reason: "USDT on Sepolia for the staging project" };
const enableBody = {
  deposit: true,
  withdraw: false,
  verification_source: "etherscan verified source, matches tether.to",
  reason: "go live",
};
const coinBody = { code: "USDx", name: "USD X", symbol: "USDX", rate_sources: {} };
const pricesBody = { rate_sources: { kraken: "USDXUSD", gemini: "" }, reason: "listed on Kraken" };

test("describing a contract is a read of the chain: no audit row, the address forwarded, the answer verbatim", async () => {
  const h = assets();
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
  const captured = await h.call(DESCRIBE, {
    adminUser: operator,
    params: { networkId: NETWORK },
    query: { contract: ` ${CONTRACT} ` },
  });
  assert.deepEqual(h.order, ["backend"], "a read wrote an audit row");
  assert.equal(h.fetched[0].method, "GET");
  assert.equal(h.fetched[0].url.pathname, `/api/v1/networks/${NETWORK}/assets/describe`);
  assert.equal(h.fetched[0].url.search, `?contract=${encodeURIComponent(CONTRACT)}`);
  assert.equal(captured.status, 200);
  assert.deepEqual(captured.body, described);

  const notAToken = {
    error: { code: "not_a_token", message: "No token contract answers at this address" },
    request_id: "r1",
  };
  h.answer(409, notAToken);
  const refused = await h.call(DESCRIBE, {
    adminUser: operator,
    params: { networkId: NETWORK },
    query: { contract: CONTRACT },
  });
  assert.equal(refused.status, 409);
  assert.deepEqual(refused.body, notAToken);

  const calls = h.fetched.length;
  for (const req of [
    { adminUser: operator, params: { networkId: NETWORK }, query: {} },
    { adminUser: operator, params: { networkId: NETWORK }, query: { contract: "   " } },
    { adminUser: operator, params: { networkId: NETWORK }, query: { contract: ["a", "b"] } },
    { adminUser: operator, params: { networkId: "tron' OR 1=1" }, query: { contract: CONTRACT } },
  ]) {
    const bad = await h.call(DESCRIBE, req);
    assert.equal(bad.status, 400, JSON.stringify(req.query));
  }
  assert.equal(h.fetched.length, calls);
  assert.equal(h.audited.length, 0);
});

test("the reads need only their read key; a network's assets come from the console's own catalog", async () => {
  const h = assets();
  const captured = await h.call(LIST, {
    adminUser: observer,
    params: { networkId: NETWORK },
    query: { limit: "100", cursor: "abc", other: "dropped" },
  });
  assert.equal(captured.status, 200);
  assert.deepEqual(captured.body, {
    data: [LISTED],
  });
  assert.deepEqual(
    h.queries,
    [{ resource: "blockchains", sql: CATALOG_ASSETS_SQL, params: [false, NETWORK] }],
    "this mode's catalog, that network",
  );
  assert.equal(h.fetched.length, 0, "the merchant API was asked for a network's assets");

  const refused = await h.call(LIST, { adminUser: observer, params: { networkId: "1 OR 1=1" }, query: {} });
  assert.equal(refused.status, 400);

  h.answer(200, { data: [{ id: "c1", code: "usdt", name: "Tether", symbol: "USDT", logo_url: null }] });
  const coins = await h.call(COINS, { adminUser: observer, query: {} });
  assert.equal(coins.status, 200);
  assert.deepEqual(
    coins.body,
    { data: [{ id: "c1", code: "usdt", name: "Tether", symbol: "USDT" }] },
    "the adapter copies what the listing dialogs read",
  );
  assert.equal(h.fetched.at(-1)!.url.pathname, "/api/v1/coins");
  assert.equal(h.fetched.at(-1)!.method, "GET");

  const nobody = await h.call(COINS, { adminUser: unknown, query: {} });
  assert.equal(nobody.status, 403);
  assert.equal(h.audited.length, 0, "a read wrote an audit row");
});

test("creating a coin through the door is audited as the native hook's action, then sent through the adapter", async () => {
  const h = assets();
  const created = { id: "c1", code: "usdx", name: "USD X", symbol: "USDX", logo_url: null };
  h.answer(201, created);
  const captured = await h.call(CREATE_COIN, { adminUser: operator, body: coinBody });
  assert.deepEqual(h.order, ["audit", "backend"], "the human must be on record before the service key is used");
  assert.equal(h.audited[0].action, "admin_console.coins.create");
  assert.equal(h.audited[0].actor_id, "ops@example.com");
  assert.equal(h.audited[0].target_type, "coin");
  assert.equal(h.audited[0].target_id, "usdx");
  // Every field, so the backend matches the row to the body it is sent; and the row's id, which names the person.
  const whole = { ...coinBody, logo_url: "" };
  assert.deepEqual(h.audited[0].after_state, whole);
  assert.equal(h.fetched[0].url.pathname, "/api/v1/coins");
  assert.equal(h.fetched[0].method, "POST");
  assert.deepEqual(h.fetched[0].body, { ...whole, console_audit_event_id: h.audited[0].id });
  assert.equal(captured.status, 201);
  assert.deepEqual(captured.body, { id: "c1" }, "the new coin's id, copied: its page opens by it");

  h.answer(409, { error: { code: "resource_conflict", message: 'coin "usdx" already exists' }, request_id: "r" });
  const duplicate = await h.call(CREATE_COIN, { adminUser: operator, body: coinBody });
  assert.equal(duplicate.status, 409);
  assert.deepEqual(duplicate.body, {
    error: { code: "resource_conflict", message: 'coin "usdx" already exists' },
  });
});

// A coin's price sources decide what its payouts count against the limits: naming them on a create takes their own key,
// refused before anything is recorded or sent; a coin with none needs coins:create alone.
test("creating a coin with price sources takes custom:coins.price_sources too", async () => {
  const h = assets();
  h.answer(201, { id: "c1", code: "usdx", name: "USD X", symbol: "USDX", logo_url: null });
  const creator = session([REFERENCE_READ, COIN_CREATE]);
  const priced = await h.call(CREATE_COIN, {
    adminUser: creator,
    body: { ...coinBody, rate_sources: { kraken: "USDXUSD" } },
  });
  assert.equal(priced.status, 403);
  assert.match(JSON.stringify(priced.body), /custom:coins\.price_sources/);
  assert.deepEqual(h.order, [], "nothing was recorded or sent");
  const bare = await h.call(CREATE_COIN, { adminUser: creator, body: coinBody });
  assert.equal(bare.status, 201);
});

test("admitting a token is audited against the network, then forwarded to it with the body intact", async () => {
  const h = assets();
  const admitted = {
    chain_asset_id: ASSET,
    revision: 7,
    asset_count: 3,
    already_admitted: false,
    status: "adopted",
    message: "USDT is admitted",
  };
  h.answer(202, admitted);
  const captured = await h.call(ADMIT, { adminUser: operator, params: { networkId: NETWORK }, body: admitBody });
  assert.deepEqual(h.order, ["audit", "backend"]);
  assert.equal(h.audited[0].action, "admin_console.assets.admit");
  assert.equal(h.audited[0].target_type, "blockchain");
  assert.equal(h.audited[0].target_id, NETWORK);
  assert.deepEqual(h.audited[0].after_state, admitBody);
  assert.deepEqual(h.audited[0].metadata, {
    submitted_fields: Object.keys(admitBody),
    actor_role: "operator",
    actor_account_id: "9f6c1d20-0000-4000-8000-000000000001",
  });
  assert.equal(h.fetched[0].url.pathname, `/api/v1/networks/${NETWORK}/assets`);
  assert.equal(h.fetched[0].method, "POST");
  assert.deepEqual(h.fetched[0].body, { ...admitBody, console_audit_event_id: h.audited[0].id });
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
    const again = await h.call(ADMIT, { adminUser: operator, params: { networkId: NETWORK }, body: admitBody });
    assert.equal(again.status, status);
    assert.deepEqual(again.body, body);
  }

  const rows = h.audited.length;
  const bad = await h.call(ADMIT, { adminUser: operator, params: { networkId: "../wallets" }, body: admitBody });
  assert.equal(bad.status, 400);
  assert.equal(h.audited.length, rows, "a malformed network id was audited");
});

test("enabling an asset is audited against the asset, then forwarded under its network", async () => {
  const h = assets();
  const enabled = { chain_asset_id: ASSET, verified_position: 123, verified_block_hash: "0xabc", audit_event_id: "e1" };
  h.answer(200, enabled);
  const captured = await h.call(ENABLE, {
    adminUser: operator,
    params: { networkId: NETWORK, assetId: ASSET },
    body: enableBody,
  });
  assert.deepEqual(h.order, ["audit", "backend"]);
  assert.equal(h.audited[0].action, "admin_console.assets.enable");
  assert.equal(h.audited[0].target_type, "chain_asset");
  assert.equal(h.audited[0].target_id, ASSET);
  assert.deepEqual(h.audited[0].after_state, enableBody);
  assert.equal(h.fetched[0].url.pathname, `/api/v1/networks/${NETWORK}/assets/${ASSET}/enable`);
  assert.deepEqual(h.fetched[0].body, { ...enableBody, console_audit_event_id: h.audited[0].id });
  assert.equal(captured.status, 200);
  assert.deepEqual(captured.body, enabled);

  const notPending = { error: { code: "asset_not_pending", message: "the asset is active" }, request_id: "r1" };
  h.answer(409, notPending);
  const refused = await h.call(ENABLE, {
    adminUser: operator,
    params: { networkId: NETWORK, assetId: ASSET },
    body: enableBody,
  });
  assert.equal(refused.status, 409);
  assert.deepEqual(refused.body, notPending);

  const rows = h.audited.length;
  for (const params of [
    { networkId: NETWORK, assetId: "../wallets" },
    { networkId: "x", assetId: ASSET },
  ]) {
    const bad = await h.call(ENABLE, { adminUser: operator, params, body: enableBody });
    assert.equal(bad.status, 400, JSON.stringify(params));
  }
  assert.equal(h.audited.length, rows, "a malformed id was audited");
});

test("on mainnet every door works as on testnet: a change is audited first, then forwarded", async () => {
  const h = assets("mainnet");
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
    h.events.length = 0;
    const captured = await h.call(route, req);
    assert.equal(captured.status, 200, route);
    assert.deepEqual(h.order, audited ? ["audit", "backend"] : ["backend"], route);
    const { pathname, search } = h.fetched[0].url;
    assert.equal(pathname + search, path, route);
  }

  // The network's asset list is the console's own read of this mode's networks.
  h.events.length = 0;
  const list = await h.call(LIST, { adminUser: observer, params: { networkId: NETWORK }, query: {} });
  assert.equal(list.status, 200);
  assert.deepEqual(h.order, ["query"]);
  assert.deepEqual(h.queries.at(-1)?.params, [true, NETWORK]);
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
  const h = assets();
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
    const captured = await h.call(route, { adminUser: operator, params, body });
    assert.equal(captured.status, 400, `${route} ${JSON.stringify(body)}`);
    assert.match(captured.body.error, /^This request takes a JSON object of /);
  }
  assert.deepEqual(h.order, [], "a refused body was recorded or forwarded");
});

test("a coin's price sources are audited against the coin, then forwarded to it with the body intact", async () => {
  const h = assets();
  const set = { id: COIN, code: "usdx", rate_sources: { kraken: "USDXUSD" }, audit_event_id: "e1" };
  h.answer(200, set);
  const captured = await h.call(PRICES, { adminUser: operator, params: { coinId: COIN }, body: pricesBody });
  assert.deepEqual(h.order, ["audit", "backend"], "the human must be on record before the service key is used");
  assert.equal(h.audited[0].action, "admin_console.coins.price_sources");
  assert.equal(h.audited[0].target_type, "coin");
  assert.equal(h.audited[0].target_id, COIN);
  assert.deepEqual(h.audited[0].after_state, pricesBody, "a blank instrument is what removes its provider: it is kept");
  assert.equal(h.fetched[0].url.pathname, `/api/v1/coins/${COIN}/rate-sources`);
  assert.equal(h.fetched[0].method, "POST");
  assert.deepEqual(h.fetched[0].body, { ...pricesBody, console_audit_event_id: h.audited[0].id });
  assert.equal(captured.status, 200);
  assert.deepEqual(captured.body, set);

  const taken = {
    error: "price source already in use: rate_sources.kraken: USDXUSD already prices the coin usdy",
    request_id: "r",
  };
  h.answer(409, taken);
  const refused = await h.call(PRICES, { adminUser: operator, params: { coinId: COIN }, body: pricesBody });
  assert.equal(refused.status, 409);
  assert.deepEqual(refused.body, taken);

  const rows = h.audited.length;
  const bad = await h.call(PRICES, { adminUser: operator, params: { coinId: "usdx" }, body: pricesBody });
  assert.equal(bad.status, 400);
  assert.equal(h.audited.length, rows, "a malformed coin id was audited");
  assert.equal(
    coinPriceSourcesAudit(operator as never, COIN, { rate_sources: { kraken: "X" }, api_key: "S" }).after.api_key,
    undefined,
    "the trail keeps only the backend's fields",
  );
});
