import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { initInternalApi, useBackend } from "./fiatless.js";
import type { RouteHandler } from "./route.js";
import { formatConsoleDateTime } from "../custom/consoleDate.js";
import {
  SOURCE_MAX_AGE_MS,
  countingSources,
  excludedPairs,
  priceRows,
  priceText,
  referenceState,
  sinceText,
  sourceLines,
  sourceMark,
  untilText,
  type PriceSource,
  type Rate,
  type SourcesResponse,
} from "../custom/rates.js";

const rate: Rate = {
  coin_code: "btc",
  price: "123456.123456789123456789",
  status: "fresh",
  as_of: "2026-09-06T10:00:00Z",
  expires_at: "2026-09-06T10:02:00Z",
  usable_for_quote: true,
};
// The same rate as the merchant API answers it (code and price_usd): its five fields, the console's Rate in other words.
const publicRate = {
  code: rate.coin_code, price_usd: rate.price, status: rate.status, as_of: rate.as_of, expires_at: rate.expires_at,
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
  type Handler = RouteHandler;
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

  useBackend({ url: "http://localhost:8080", key: "rates-proxy-test-key" });
  t.after(() => {
    useBackend(null);
  });
  const body = { data: [publicRate] };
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
    assert.deepEqual(response.result, { data: [rate], quote_currency: "USD" }, "an exact price changed, or a field nobody reads rode along");
  }
  upstreamStatus = 503;
  assert.equal((await invoke(reader)).statusCode, 503);
  useBackend(null);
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
  observed_price: "4.95",
  peer_median: EXACT_PRICE,
  peer_count: 3,
  deviation_bps: 6940,
  recovering_since: null,
  changed_at: "2026-09-06T15:14:12Z",
  changed_by: "collector",
};

const NOW = Date.parse("2026-11-21T12:04:00Z");
const priceSource = (over: Partial<PriceSource>): PriceSource => ({
  coin_code: "trx", provider: "kraken", instrument: "TRXUSD", enabled: true, reason: null,
  observed_price: null, peer_median: null, peer_count: null, deviation_bps: null, recovering_since: null, changed_at: null,
  changed_by: null,
  price: "0.2501", source_updated_at: "2026-11-21T12:03:54Z", received_at: "2026-11-21T12:03:55Z", ...over,
});

test("a source counts while it is enabled and answered inside five minutes; excluded outranks silent; no mapping is no market", () => {
  assert.equal(SOURCE_MAX_AGE_MS, 300_000);
  assert.equal(sourceMark(priceSource({}), NOW), "counting");
  // Its own time, where it states one, says how old its price is.
  assert.equal(sourceMark(priceSource({ source_updated_at: "2026-11-21T11:59:00Z" }), NOW), "silent");
  assert.equal(sourceMark(priceSource({ source_updated_at: "2026-11-21T11:59:00.001Z" }), NOW), "counting");
  assert.equal(sourceMark(priceSource({ source_updated_at: null, received_at: "2026-11-21T11:59:00Z" }), NOW), "silent");
  assert.equal(sourceMark(priceSource({ source_updated_at: null }), NOW), "counting");
  assert.equal(sourceMark(priceSource({ price: null, source_updated_at: null, received_at: null }), NOW), "silent");
  assert.equal(sourceMark(priceSource({ enabled: false }), NOW), "excluded");
  assert.equal(sourceMark(priceSource({ enabled: false, price: null }), NOW), "excluded");
  assert.equal(sourceMark(undefined, NOW), "none");
  assert.equal(countingSources([priceSource({}), priceSource({ provider: "gemini", enabled: false }), priceSource({ coin_code: "bnb" })], "trx", NOW), 1);
});

test("a price reads as S writes it: two decimals from $10, four below, cut and never rounded up, never through a float", () => {
  assert.equal(priceText("96004.5"), "$96,004.50");
  assert.equal(priceText("640.05"), "$640.05");
  assert.equal(priceText("10"), "$10.00");
  assert.equal(priceText("9.99999"), "$9.9999");
  assert.equal(priceText("0.2501"), "$0.2501");
  assert.equal(priceText("1.00019"), "$1.0001");
  assert.equal(priceText(EXACT_PRICE), "$2.9200");
  assert.equal(priceText("123456789012345678901.999"), "$123,456,789,012,345,678,901.99");
  assert.equal(priceText("0.00001"), "< $0.0001");
  for (const nothing of [null, undefined, "", "abc", "-1", "1e3"]) assert.equal(priceText(nothing), "—", String(nothing));
});

test("ages count seconds, then minutes, hours and days; a poll past its time is due", () => {
  assert.equal(sinceText("2026-11-21T12:03:54Z", NOW), "6 s ago");
  assert.equal(sinceText("2026-11-21T12:03:00Z", NOW), "1 min ago");
  assert.equal(sinceText("2026-11-21T10:04:00Z", NOW), "2 h ago");
  assert.equal(sinceText("2026-11-18T12:04:00Z", NOW), "3 d ago");
  // A clock ahead of this one never reads as negative.
  assert.equal(sinceText("2026-11-21T12:05:00Z", NOW), "0 s ago");
  assert.equal(sinceText(null, NOW), "—");
  assert.equal(untilText("2026-11-21T12:04:54Z", NOW), "in 54 s");
  assert.equal(untilText("2026-11-21T12:04:00.5Z", NOW), "in 1 s");
  assert.equal(untilText("2026-11-21T12:14:00Z", NOW), "in 10 min");
  assert.equal(untilText("2026-11-21T12:04:00Z", NOW), "Due");
  assert.equal(untilText(null, NOW), "—");
});

const listing: SourcesResponse = {
  coins: [{ code: "trx", symbol: "TRX", name: "TRON" }, { code: "bnb", symbol: "BNB", name: "BNB" }, { code: "usdx", symbol: "USDX", name: "USD X" }],
  sources: [
    priceSource({}),
    priceSource({ provider: "bitfinex", instrument: "tTRXUSD", enabled: false, reason: "outlier", peer_count: 3,
      observed_price: "0.2552", peer_median: EXACT_PRICE, deviation_bps: 204, changed_at: "2026-11-20T14:12:00Z", changed_by: "collector",
      recovering_since: "2026-11-21T11:50:00Z", price: "0.2552", source_updated_at: "2026-11-21T12:03:49Z" }),
    priceSource({ provider: "gemini", instrument: "trxusd", enabled: false, reason: "quoting a dead market", changed_at: "2026-11-21T10:00:00Z",
      changed_by: "operator:5f1e", source_updated_at: "2026-11-21T11:00:00Z" }),
    priceSource({ provider: "btse", instrument: "TRX-USD", price: null, source_updated_at: null, received_at: null }),
    priceSource({ coin_code: "bnb", provider: "bitstamp", instrument: "bnbusd", price: "640.11", source_updated_at: "2026-11-21T12:01:00Z" }),
    priceSource({ coin_code: "bnb", provider: "kraken", instrument: "BNBUSD", enabled: false, changed_by: "collector" }),
  ],
  providers: [{ provider: "kraken", next_poll_at: "2026-11-21T12:04:54Z" }, { provider: "btse", next_poll_at: "2026-11-21T12:00:00Z" }],
  collecting: true,
};

test("the USD prices table takes the backend's price and status, counts the sources counting now, and keeps a stale coin's last price", () => {
  const rates = [
    { ...rate, coin_code: "trx", price: "0.2501", status: "fresh" as const, as_of: "2026-11-21T12:03:54Z", expires_at: "2026-11-21T12:05:54Z" },
    { ...rate, coin_code: "bnb", price: "640.05", status: "degraded" as const, as_of: "2026-11-21T12:00:00Z", expires_at: "2026-11-21T12:02:00Z" },
  ];
  const rows = priceRows(listing, rates, NOW);
  // RATES-ALL-STALE: an expired price shows its newest counting-eligible trade and that trade's age, under "Stale".
  // USDX has no asset on a network that runs here, so the backend quotes it no price, and it is not listed (owner 11-26).
  assert.deepEqual(rows.map((row) => [row.symbol, row.name, row.status, row.word, row.sources, row.price, row.updated]), [
    ["BNB", "", "stale", "Stale", 1, "$640.11", "3 min ago"],
    ["TRX", "TRON", "fresh", "", 1, "$0.2501", "6 s ago"],
  ]);
  // A coin the backend quotes without a price is listed, and says so.
  const unpriced = priceRows(listing, [...rates, { ...rate, coin_code: "usdx", price: null, status: "unavailable" as const }], NOW);
  assert.deepEqual(unpriced.map((row) => [row.symbol, row.word, row.price]).at(-1), ["USDX", "No price", "—"]);
  assert.equal(rows[1].exact, "0.2501");
  assert.equal(rows[0].exact, "640.11");
  // A disputed coin shows no one source's price; a stale one whose sources are all off shows none either.
  const disputed = priceRows(listing, [{ ...rates[0], status: "disputed" as const, price: null }], NOW);
  assert.deepEqual([disputed[0].symbol, disputed[0].price, disputed[0].updated], ["TRX", "—", "—"]);
  const off = { ...listing, sources: listing.sources.map((source) => source.coin_code === "bnb" ? { ...source, enabled: false } : source) };
  assert.equal(priceRows(off, rates, NOW)[0].price, "—");
  // A degraded price that has not expired still values balances.
  assert.equal(priceRows(listing, rates, Date.parse("2026-11-21T12:01:00Z"))[0].price, "$640.05");
});

test("each pair a person must enable is named by its coin then provider, and none that counts", () => {
  assert.deepEqual(excludedPairs(listing), [
    { code: "bnb", symbol: "BNB", provider: "kraken", what: "BNB on Kraken" },
    { code: "trx", symbol: "TRX", provider: "bitfinex", what: "TRX on Bitfinex" },
    { code: "trx", symbol: "TRX", provider: "gemini", what: "TRX on Gemini" },
  ]);
  assert.deepEqual(excludedPairs({ ...listing, sources: [priceSource({})] }), []);
});

test("one coin's sources list every provider in order; an excluded one keeps reporting and says why and by whom", () => {
  const lines = sourceLines(listing, "trx", NOW);
  assert.deepEqual(lines.map((line) => [line.name, line.mark, line.price, line.updated]), [
    ["Kraken", "counting", "$0.2501", "6 s ago"],
    ["Bitfinex", "excluded", "$0.2552", "11 s ago"],
    ["Bitstamp", "none", "—", "—"],
    ["Gemini", "excluded", "$0.2501", "1 h ago"],
    ["BTSE", "silent", "—", "—"],
  ]);
  const facts = (name: string) => lines.find((line) => line.name === name)!.facts.map((fact) => `${fact.k}: ${fact.v}`);
  assert.deepEqual(facts("Kraken"), ["Market: TRXUSD", "Last answer: 5 s ago", "Next poll: in 54 s"]);
  // Near its peers since 11:50: the collector returns it at 12:20, owner-visible here.
  assert.deepEqual(facts("Bitfinex"), ["Reason: Far from its peers", "Peers: $2.9200, median of 3", "Off by: 204 bps",
    "Returns: in 16 min", `Changed: ${formatConsoleDateTime("2026-11-20T14:12:00Z")}`, "By: System"]);
  assert.deepEqual(facts("Gemini"), ["Reason: quoting a dead market", `Changed: ${formatConsoleDateTime("2026-11-21T10:00:00Z")}`, "By: Operator"]);
  assert.deepEqual(facts("Bitstamp"), ["Market: Not listed"]);
  assert.deepEqual(facts("BTSE"), ["Market: TRX-USD", "Last answer: Never", "Next poll: Due"]);
  assert.equal(lines[2].source, undefined, "an unmapped provider has a switch to flip");
  assert.deepEqual(sourceLines(listing, "usdx", NOW).map((line) => line.mark), ["none", "none", "none", "none", "none"]);
});

test("the Prices page enables at once, asks for a reason before it disables, and shows each door only to its key", () => {
  const page = readFileSync(new URL("../custom/Rates.vue", import.meta.url), "utf8");
  assert.match(page, /const mayConfigure = computed\(\(\) => can\(core\.adminUser, "custom:rate_sources\.configure"\)\);/);
  assert.match(page, /<button v-if="mayConfigure" type="button" class="s-btn" :class="\{ 's-btn-primary': index === 0 \}"[^>]*@click="setEnabled\(pair\.code, pair\.provider, true, ENABLE_REASON\)">/);
  assert.match(page, /<p v-else class="s-muted m-0">Ask an admin to enable<\/p>/);
  assert.match(page, /<button v-if="mayConfigure && line\.source" type="button" role="switch"/);
  assert.match(page, /<span v-else-if="line\.source" class="s-muted">\{\{ line\.source\.enabled \? "On" : "Off" \}\}<\/span>/);
  // The switch enables at once; on an enabled source it opens the row's reason instead.
  const flip = page.slice(page.indexOf("function flip("), page.indexOf("const get ="));
  assert.match(flip, /if \(!line\.source\.enabled\) \{\s*void setEnabled\(selected\.value\.code, line\.provider, true, ENABLE_REASON\);\s*return;\s*\}/);
  assert.match(flip, /asking\.value = asking\.value === line\.provider \? "" : line\.provider;/);
  assert.match(page, /:disabled="!reason\.trim\(\) \|\| pending !== null" @click="setEnabled\(selected\.code, line\.provider, false, reason\.trim\(\)\)"/);
  // Never optimistic: the change is read back from the backend.
  assert.match(page, /\n  await read\(true\);\n\}/);
  assert.match(page, /<p v-if="testnet" class="prices-foot">At mainnet prices<\/p>/);
});
test("changing a source is audited under the console prefix before the backend is asked", async (t) => {
  type Handler = RouteHandler;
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

  useBackend({ url: "http://localhost:8080", key: "rates-source-test-key" });
  t.after(() => {
    useBackend(null);
  });
  const confirmed = { ...disabledSource, enabled: true, reason: "operator review", changed_by: "ops@example.com" };
  const fetchMock = t.mock.method(globalThis, "fetch", async (...[url, options]: Parameters<typeof fetch>) => {
    order.push("fetch");
    assert.equal(new URL(String(url)).pathname, "/api/v1/admin/rates/sources");
    assert.equal(options?.method, "POST");
    assert.equal(new Headers(options?.headers).get("Authorization"), "Bearer rates-source-test-key");
    // The backend's code field: the console's own command keeps coin_code.
    assert.deepEqual(JSON.parse(String(options?.body)), { code: body.coin_code, provider: body.provider, enabled: body.enabled, reason: body.reason });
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

  // Prices reads the pair again; the console takes only that the change landed.
  assert.deepEqual(await invoke(configurer), { statusCode: 200, result: {} });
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
