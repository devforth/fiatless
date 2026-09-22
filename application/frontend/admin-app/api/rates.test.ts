import assert from "node:assert/strict";
import test from "node:test";
import { initInternalApi, type requireAction } from "./fiatless.js";
import {
  applyConfirmedSource,
  referenceState,
  sourceGrid,
  sourceRows,
  sourceState,
  type Rate,
} from "../custom/rates.js";

const rate: Rate = {
  coin_id: "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11",
  coin_code: "btc",
  quote_currency: "USD",
  price: "123456.123456789123456789",
  status: "fresh",
  source_count: 2,
  sources: ["kraken", "coinpaprika"],
  as_of: "2026-09-06T10:00:00Z",
  expires_at: "2026-09-06T10:02:00Z",
  observations: [],
  usable_for_quote: true,
};

const REFERENCE_READ = "custom:reference.read";
const RATE_SOURCES = "custom:rate_sources.configure";

// Gates read `permissions`; `dbUser.role` only feeds the audit row.
const session = (role: unknown, permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role },
  permissions,
});

const reader = session("observer", [REFERENCE_READ]);
const wildcard = session("security_admin", ["*"]);
const configurer = session("operator", [RATE_SOURCES, REFERENCE_READ]);

test("an open rates screen stops presenting an expired snapshot as eligible", () => {
  assert.deepEqual(referenceState(rate, Date.parse("2026-09-06T10:01:59Z")), { status: "fresh", eligible: true });
  assert.deepEqual(referenceState(rate, Date.parse("2026-09-06T10:02:00Z")), { status: "stale", eligible: false });
  for (const expires_at of [null, "not a timestamp"]) {
    assert.deepEqual(referenceState({ ...rate, expires_at }, 0), { status: "stale", eligible: false });
  }
  for (const status of ["degraded", "disputed", "stale", "unavailable"] as const) {
    assert.equal(referenceState({ ...rate, status }, Date.parse("2026-09-06T10:01:00Z")).eligible, false);
  }
});

test("rates use the authorized console proxy and preserve exact prices and backend failures", async (t) => {
  type Handler = ReturnType<typeof requireAction>;
  let handler: Handler | undefined;
  const authorized = new Set<Handler>();
  initInternalApi({
    get(path: string, candidate: Handler) {
      if (path === "/admin/api/rates") {
        assert.ok(authorized.has(candidate), "rates bypassed AdminForth authorization");
        handler = candidate;
      }
    },
    post() {},
  } as never, {
    express: { authorize(candidate: Handler) { authorized.add(candidate); return candidate; } },
  } as never);
  assert.ok(handler, "rates route was not registered");

  const priorKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "rates-proxy-test-key";
  t.after(() => {
    if (priorKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = priorKey;
  });
  const body = { data: [rate], providers: [], quote_currency: "USD", collection_enabled: false };
  let upstreamStatus = 200;
  const fetchMock = t.mock.method(globalThis, "fetch", async (...[url, options]: Parameters<typeof fetch>) => {
    assert.equal(new URL(String(url)).pathname, "/api/v1/rates");
    assert.equal(options?.method, "GET");
    assert.equal(new Headers(options?.headers).get("Authorization"), "Bearer rates-proxy-test-key");
    return new Response(JSON.stringify(body), { status: upstreamStatus, headers: { "content-type": "application/json" } });
  });
  const invoke = async (adminUser: unknown) => {
    let statusCode = 200;
    let result: unknown;
    const headers: Record<string, string> = {};
    const response = {
      setHeader(name: string, value: string) { headers[name] = value; },
      status(value: number) { statusCode = value; return response; },
      json(value: unknown) { result = value; },
      send(value: Buffer) { result = JSON.parse(value.toString()); },
    };
    await handler!({ adminUser } as never, response as never);
    return { statusCode, result, headers };
  };

  for (const refused of [session("observer", []), session("operator", [RATE_SOURCES])]) {
    assert.equal((await invoke(refused)).statusCode, 403, JSON.stringify(refused.permissions));
  }
  assert.equal(fetchMock.mock.callCount(), 0, `a session without ${REFERENCE_READ} reached the backend`);
  for (const permitted of [reader, wildcard]) {
    const response = await invoke(permitted);
    assert.equal(response.statusCode, 200, JSON.stringify(permitted.permissions));
    assert.equal(response.headers["Cache-Control"], "no-store");
    assert.deepEqual(response.result, body);
  }
  upstreamStatus = 503;
  assert.equal((await invoke(reader)).statusCode, 503);
  delete process.env.FIATLESS_API_KEY;
  const before = fetchMock.mock.callCount();
  assert.equal((await invoke(reader)).statusCode, 503);
  assert.equal(fetchMock.mock.callCount(), before);
});

// More digits than a double holds: any Number on the path collapses it to 2.92.
const EXACT_PRICE = "2.9200000000000000001";

const disabledSource = {
  coin_code: "btc",
  provider: "gemini",
  enabled: false,
  reason: "outlier",
  detail: "price deviated 6940 bps from the 3-source median",
  observed_price: "4.95",
  peer_median: EXACT_PRICE,
  deviation_bps: 6940,
  changed_at: "2026-09-06T15:14:12Z",
  changed_by: "collector",
};

test("a disabled pair keeps reporting, and its evidence never passes through a float", () => {
  const rows = sourceRows({
    sources: [
      { ...disabledSource, coin_code: "trx", provider: "kraken", enabled: true, reason: null, detail: null, observed_price: null, peer_median: null, deviation_bps: null, changed_at: null, changed_by: null },
      disabledSource,
    ],
    data: [
      {
        ...rate,
        observations: [
          { coin_code: "btc", provider: "gemini", instrument: "btcusd", quote_currency: "USD", price: "4.9500000000000000007", source_updated_at: "2026-09-06T15:20:00Z", received_at: "2026-09-06T15:20:01Z" },
          { coin_code: "btc", provider: "kraken", instrument: "XXBTZUSD", quote_currency: "USD", price: "2.92", source_updated_at: null, received_at: "2026-09-06T15:20:02Z" },
        ],
      },
    ],
  });

  assert.deepEqual(rows.map((row) => `${row.coin_code}/${row.provider}`), ["btc/gemini", "trx/kraken"]);

  const [excluded, healthy] = rows;
  assert.equal(excluded.observed?.exact, "4.95");
  assert.equal(excluded.median?.exact, EXACT_PRICE);
  assert.notEqual(EXACT_PRICE, String(Number(EXACT_PRICE)), "the fixture no longer detects a float");
  assert.equal(excluded.median?.text, "2.92");
  assert.equal(excluded.median?.truncated, true);
  assert.equal(excluded.deviation_bps, 6940);
  assert.equal(excluded.reason, "outlier");
  assert.equal(excluded.changed_by, "collector");

  assert.equal(excluded.reporting?.exact, "4.9500000000000000007");
  assert.equal(excluded.reporting_at, "2026-09-06T15:20:00Z");

  // A provider with no observation reports nothing, never another provider's price.
  assert.equal(healthy.observed, null);
  assert.equal(healthy.median, null);
  assert.equal(healthy.deviation_bps, null);
  assert.equal(healthy.reporting, null);
  assert.equal(healthy.reporting_at, null);

  // No `sources` key at all — an older backend — is an empty section, not a throw.
  assert.deepEqual(sourceRows({ data: [rate] } as never), []);
});

const pair = (coin_code: string, provider: string, enabled: boolean) => ({
  coin_code,
  provider,
  enabled,
  reason: null,
  detail: null,
  observed_price: null,
  peer_median: null,
  deviation_bps: null,
  changed_at: null,
  changed_by: null,
});
const quote = (coin_code: string, provider: string) => ({
  coin_code,
  provider,
  instrument: `${coin_code}usd`,
  quote_currency: "USD",
  price: "2.92",
  source_updated_at: "2026-09-06T15:20:00Z",
  received_at: "2026-09-06T15:20:01Z",
});
const coin = (coin_code: string, providers: string[]): Rate => ({
  ...rate,
  coin_code,
  observations: providers.map((provider) => quote(coin_code, provider)),
});

test("a mapped source that has never reported reads apart from one that is reporting", () => {
  const [reporting] = sourceRows({ sources: [pair("btc", "kraken", true)], data: [coin("btc", ["kraken"])] });
  const [silent] = sourceRows({ sources: [pair("btc", "kraken", true)], data: [coin("btc", [])] });

  assert.equal(reporting.reporting?.exact, "2.92");
  assert.equal(silent.reporting, null);
  assert.equal(sourceState(reporting), "counting");
  assert.equal(sourceState(silent), "silent");

  assert.equal(sourceState({ ...silent, enabled: false }), "excluded");
  assert.equal(sourceState({ ...reporting, enabled: false }), "excluded");

  assert.equal(sourceState(null), "unmapped");
});

// Fixture counts all differ, so a helper returning the wrong one cannot pass by coincidence.
const mappedPairs = [
  pair("btc", "bitfinex", true),
  pair("btc", "coinranking", true),
  pair("btc", "gemini", false),
  pair("btc", "kraken", true),
  pair("bnb", "coinranking", true),
  pair("bnb", "gemini", true),
  pair("bnb", "kraken", true),
  pair("trx", "kraken", false),
];
const mappedQuotes = [
  coin("btc", ["bitfinex", "gemini", "kraken"]),
  coin("bnb", ["gemini"]),
  coin("trx", []),
];

test("the source grid lays coins down the side and providers across the top, holes included", () => {
  const grid = sourceGrid(sourceRows({ sources: mappedPairs, data: mappedQuotes }));

  assert.deepEqual(grid.providers, ["bitfinex", "coinranking", "gemini", "kraken"]);
  assert.deepEqual(grid.coins.map((row) => row.coin_code), ["bnb", "btc", "trx"]);

  assert.deepEqual(
    grid.coins.map((row) => row.cells.map(sourceState)),
    [
      ["unmapped", "silent", "counting", "silent"],
      ["counting", "silent", "excluded", "counting"],
      ["unmapped", "unmapped", "unmapped", "excluded"],
    ],
  );

  assert.equal(grid.coins[1].cells[2]?.coin_code, "btc");
  assert.equal(grid.coins[1].cells[2]?.provider, "gemini");

  assert.equal(grid.mapped, 8);
  assert.equal(grid.excluded, 2);
  // trx/kraken is excluded AND reporting nothing: counted once, as excluded.
  assert.equal(grid.silent, 3);

  assert.deepEqual(sourceGrid([]), { providers: [], coins: [], mapped: 0, excluded: 0, silent: 0 });
});

test("only the state the backend confirmed reaches the row", () => {
  const current = [disabledSource, { ...disabledSource, provider: "kraken" }];

  const admitted = applyConfirmedSource(current, { ...disabledSource, enabled: true, reason: "operator review", changed_by: "ops@example.com" });
  assert.deepEqual(admitted.map((source) => source.enabled), [true, false]);
  assert.equal(admitted[0].changed_by, "ops@example.com");
  assert.equal(admitted.length, 2, "the confirmed pair was appended instead of replaced");
  assert.deepEqual(current.map((source) => source.enabled), [false, false], "the caller's list was mutated");

  assert.equal(applyConfirmedSource(current, { ...disabledSource, coin_code: "trx" }).length, 3);

  for (const body of [
    null,
    undefined,
    "OK",
    42,
    [],
    { error: "unknown coin" },
    { coin_code: "btc", provider: "gemini" },
    { coin_code: "btc", provider: "gemini", enabled: "true" },
    { coin_code: "btc", enabled: true },
    { provider: "gemini", enabled: true },
  ]) {
    assert.throws(
      () => applyConfirmedSource(current, body),
      /did not confirm/,
      `accepted ${JSON.stringify(body) ?? String(body)} as a confirmation`,
    );
  }
});

test("changing a source is audited under the console prefix before the backend is asked", async (t) => {
  type Handler = ReturnType<typeof requireAction>;
  let handler: Handler | undefined;
  const authorized = new Set<Handler>();
  const order: string[] = [];
  const written: Array<Record<string, unknown>> = [];
  let auditAccepts = true;

  initInternalApi({ get() {}, post(path: string, candidate: Handler) {
    if (path === "/admin/api/rates/sources") {
      assert.ok(authorized.has(candidate), "the source mutation bypassed AdminForth authorization");
      handler = candidate;
    }
  } } as never, {
    express: { authorize(candidate: Handler) { authorized.add(candidate); return candidate; } },
    resource(id: string) {
      assert.equal(id, "audit_events");
      return { async create(row: Record<string, unknown>) {
        order.push("audit");
        if (!auditAccepts) return { ok: false, error: "audit_events is unavailable" };
        written.push(row);
        return { ok: true };
      } };
    },
  } as never);
  assert.ok(handler, "the source mutation route was not registered");

  const priorKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "rates-source-test-key";
  t.after(() => {
    if (priorKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = priorKey;
  });
  const confirmed = { ...disabledSource, enabled: true, reason: "operator review", changed_by: "ops@example.com" };
  const fetchMock = t.mock.method(globalThis, "fetch", async (...[url, options]: Parameters<typeof fetch>) => {
    order.push("fetch");
    assert.equal(new URL(String(url)).pathname, "/api/v1/rates/sources");
    assert.equal(options?.method, "POST");
    assert.equal(new Headers(options?.headers).get("Authorization"), "Bearer rates-source-test-key");
    assert.deepEqual(JSON.parse(String(options?.body)), body);
    return new Response(JSON.stringify(confirmed), { status: 200, headers: { "content-type": "application/json" } });
  });

  const body = { coin_code: "btc", provider: "gemini", enabled: false, reason: "quoting a market that has not traded since Tuesday" };
  const invoke = async (adminUser: unknown) => {
    let statusCode = 200;
    let result: unknown;
    const response = {
      setHeader() {},
      status(value: number) { statusCode = value; return response; },
      json(value: unknown) { result = value; },
      send(value: Buffer) { result = JSON.parse(value.toString()); },
      end() {},
    };
    await handler!({ adminUser, body } as never, response as never);
    return { statusCode, result };
  };

  for (const refused of [reader, session("superadmin", [])]) {
    assert.equal((await invoke(refused)).statusCode, 403, JSON.stringify(refused.permissions));
  }
  assert.deepEqual(order, [], `${order.join(", ")} happened for a session without ${RATE_SOURCES}`);

  assert.deepEqual(await invoke(configurer), { statusCode: 200, result: confirmed });
  assert.deepEqual(order, ["audit", "fetch"], "the backend was asked before the human was named");
  assert.equal(written.length, 1);
  assert.equal(written[0].action, "admin_console.rate_sources.configure");
  assert.equal(written[0].actor_id, "ops@example.com");
  assert.equal(written[0].target_type, "rate_source");
  assert.equal(written[0].target_id, "btc:gemini");
  assert.deepEqual(written[0].after_state, { enabled: false, reason: body.reason });

  // Evidence that cannot be written stops the change: the backend is never asked.
  auditAccepts = false;
  const before = fetchMock.mock.callCount();
  assert.equal((await invoke(configurer)).statusCode, 503);
  assert.equal(fetchMock.mock.callCount(), before, "an unrecorded change reached the backend");
});
