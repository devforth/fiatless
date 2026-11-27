import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

import { initSweepsApi, sweepPolicyAudit, sweepSessionAudit, sweepSwitchAudit } from "./sweeps.js";
import { CONSOLE_API_BASE } from "./fiatless.js";
import { buildConsoleAuditRow } from "../consoleAudit.js";
import { caseTabsFor } from "../custom/cases.js";
import { sweepCaseLine } from "../custom/sweeps.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const ASSET = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";

const BLOCKCHAINS_SHOW = "blockchains:show";
const SWEEPS_RUN = "custom:sweeps.run";

const session = (role: unknown, permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role },
  permissions,
});

const operator = session("operator", [BLOCKCHAINS_SHOW, SWEEPS_RUN]);
const observer = session("observer", [BLOCKCHAINS_SHOW]);

type Handler = (req: unknown, res: unknown) => Promise<void>;

// Routes are captured, not served, and the order of the audit and backend calls is recorded.
function harness(audit: { ok: boolean; error?: string } = { ok: true }) {
  const routes = new Map<string, Handler>();
  const order: string[] = [];
  const rows: Array<Record<string, unknown>> = [];
  const fetched: Array<{ url: string; method?: string; body?: string }> = [];
  const app = {
    get: (path: string, handler: Handler) => routes.set(`GET ${path}`, handler),
    post: (path: string, handler: Handler) => routes.set(`POST ${path}`, handler),
  };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    resource: () => ({
      async create(record: Record<string, unknown>) {
        order.push("audit");
        rows.push(record);
        return audit;
      },
    }),
  };
  initSweepsApi(app as never, admin as never);
  const fetchStub = async (url: string, init?: { method?: string; body?: string }) => {
    order.push("proxy");
    fetched.push({ url, method: init?.method, body: init?.body });
    return new Response(JSON.stringify({ network_id: NETWORK, sessions: [] }), {
      status: 200,
      headers: { "content-type": "application/json" },
    });
  };
  return { routes, order, rows, fetched, fetchStub };
}

function response() {
  const captured: { status?: number; body?: unknown; sent?: string } = {};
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
      captured.sent = body.toString();
      return res;
    },
    end() {
      return res;
    },
  };
  return { captured, res };
}

async function withProxy<T>(stub: typeof fetch, run: () => Promise<T>, mode = "testnet"): Promise<T> {
  const realFetch = globalThis.fetch;
  const realKey = process.env.FIATLESS_API_KEY;
  const realMode = process.env.MODE;
  globalThis.fetch = stub;
  process.env.FIATLESS_API_KEY = "console-service-key";
  process.env.MODE = mode;
  try {
    return await run();
  } finally {
    globalThis.fetch = realFetch;
    if (realKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = realKey;
    if (realMode === undefined) delete process.env.MODE;
    else process.env.MODE = realMode;
  }
}

test("the sweep routes are exactly seven, all under the console prefix", () => {
  const { routes } = harness();
  assert.deepEqual(
    [...routes.keys()].sort(),
    [
      `GET ${CONSOLE_API_BASE}/sweeps/assets`,
      `GET ${CONSOLE_API_BASE}/sweeps/cases`,
      `GET ${CONSOLE_API_BASE}/sweeps/sessions`,
      `POST ${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`,
      `POST ${CONSOLE_API_BASE}/sweeps/networks/:networkId`,
      `POST ${CONSOLE_API_BASE}/sweeps/networks/:networkId/interval`,
      `POST ${CONSOLE_API_BASE}/sweeps/sessions`,
    ].sort(),
  );
});

test("sweep now is audited against the human before the backend is called", async () => {
  const h = harness();
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/sessions`)!(
      { adminUser: operator, body: { network_id: NETWORK } },
      res,
    ),
  );
  assert.deepEqual(h.order, ["audit", "proxy"], "the audit row must land before the proxy call");
  assert.equal(h.rows.length, 1);
  assert.equal(h.rows[0].action, "admin_console.sweeps.run");
  assert.equal(h.rows[0].actor_id, "ops@example.com");
  assert.equal(h.rows[0].target_type, "blockchain");
  assert.equal(h.rows[0].target_id, NETWORK);
  assert.equal(h.fetched.length, 1);
  assert.ok(h.fetched[0].url.endsWith("/api/v1/sweeps/sessions"), h.fetched[0].url);
  assert.equal(h.fetched[0].method, "POST");
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), { network_id: NETWORK });
  assert.equal(captured.status, 200);
});

test("a sweep the audit trail cannot record is not attempted", async () => {
  const h = harness({ ok: false, error: "audit_events is full" });
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/sessions`)!(
      { adminUser: operator, body: { network_id: NETWORK } },
      res,
    ),
  );
  assert.deepEqual(h.order, ["audit"], "the proxy ran after the audit was refused");
  assert.equal(captured.status, 503);
  assert.match(String((captured.body as { error: string }).error), /^This change could not be recorded/);
});

test("a malformed network id reaches neither the audit trail nor the backend", async () => {
  const h = harness();
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/sessions`)!(
      { adminUser: operator, body: { network_id: "tron' OR 1=1" } },
      res,
    ),
  );
  assert.deepEqual(h.order, []);
  assert.equal(captured.status, 400);
});

// Round 30 F10's class: Go reads a member under any case, so a variant was audited as one network and swept another.
test("a member the backend would read under another name is refused before anything is recorded or sent", async () => {
  const h = harness();
  for (const [route, params, body] of [
    ["sessions", {}, { network_id: NETWORK, NETWORK_ID: ASSET }],
    ["sessions", {}, { network_id: NETWORK, project: "x" }],
    ["assets/:chainAssetId", { chainAssetId: ASSET }, { sweep_enabled: false, Sweep_Enabled: true, reason: "stop" }],
    ["assets/:chainAssetId", { chainAssetId: ASSET }, { sweep_enabled: "false", reason: "stop" }],
  ] as const) {
    const { captured, res } = response();
    await withProxy(h.fetchStub as never, () =>
      h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/${route}`)!({ adminUser: operator, params, body }, res));
    assert.equal(captured.status, 400, JSON.stringify(body));
    assert.match(String((captured.body as { error?: unknown }).error), /^This request takes a JSON object of /);
  }
  assert.deepEqual(h.order, [], "a refused body was recorded or sent");
});

test("only a session holding custom:sweeps.run may sweep; a reader is refused before anything is recorded", async () => {
  const h = harness();
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/sessions`)!(
      { adminUser: observer, body: { network_id: NETWORK } },
      res,
    ),
  );
  assert.deepEqual(h.order, []);
  assert.equal(captured.status, 403);
  assert.deepEqual(captured.body, { error: `Your role does not hold ${SWEEPS_RUN}` });
});

test("a sweep policy is audited with its thresholds and reason, then forwarded to that asset", async () => {
  const h = harness();
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`)!(
      {
        adminUser: operator,
        params: { chainAssetId: ASSET },
        body: { sweep_enabled: true, minimum_sweep_amount: "10", retain_amount: "0.5", reason: "consolidate above 10" },
      },
      res,
    ),
  );
  assert.deepEqual(h.order, ["audit", "proxy"]);
  assert.equal(h.rows[0].action, "admin_console.sweeps.policy");
  assert.equal(h.rows[0].target_type, "chain_asset");
  assert.equal(h.rows[0].target_id, ASSET);
  assert.deepEqual(h.rows[0].after_state, {
    sweep_enabled: true, minimum_sweep_amount: "10", retain_amount: "0.5", reason: "consolidate above 10",
  });
  assert.ok(h.fetched[0].url.endsWith(`/api/v1/sweeps/assets/${ASSET}`), h.fetched[0].url);
  assert.equal(captured.status, 200);

  const bad = response();
  await withProxy(h.fetchStub as never, () =>
    h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`)!(
      { adminUser: operator, params: { chainAssetId: "../wallets" }, body: { sweep_enabled: true, reason: "x" } },
      bad.res,
    ),
  );
  assert.equal(bad.captured.status, 400);
  assert.equal(h.rows.length, 1, "a malformed asset id was audited");
});

test("a sweep policy's reason must pass the backend's reason rule before anything is recorded or sent", async () => {
  const h = harness();
  const post = (body: Record<string, unknown>) => {
    const { captured, res } = response();
    return withProxy(h.fetchStub as never, () =>
      h.routes.get(`POST ${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`)!(
        { adminUser: operator, params: { chainAssetId: ASSET }, body },
        res,
      )).then(() => captured);
  };
  // Empty, blank, a bidi override, a zero-width space, a control character, a lone surrogate, too long, not text.
  for (const reason of ["", "   ", "pay \u202Eout", "a\u200Bb", "a\u0007b", "half \uD800", "x".repeat(201), 42, null, undefined]) {
    const refused = await post({ sweep_enabled: false, reason });
    assert.equal(refused.status, 400, JSON.stringify(reason));
    assert.deepEqual(refused.body, { error: "A reason is required: 1 to 200 printable characters" });
  }
  assert.deepEqual(h.order, [], "a refused reason was recorded or sent");

  // Trimmed, and counted in characters: 200 of them, each two UTF-16 units, still pass.
  for (const [given, kept] of [["  fee spike  ", "fee spike"], ["😀".repeat(200), "😀".repeat(200)]]) {
    const accepted = await post({ sweep_enabled: true, minimum_sweep_amount: "10", reason: given });
    assert.equal(accepted.status, 200, given);
    assert.equal((h.rows.at(-1)!.after_state as { reason: unknown }).reason, kept);
    assert.equal(JSON.parse(h.fetched.at(-1)!.body ?? "{}").reason, kept, "the backend got another reason than the one recorded");
  }
  assert.deepEqual(h.order, ["audit", "proxy", "audit", "proxy"]);
});

// The owner's call: a person controls sweeping on mainnet too. Each route reads or writes as on testnet.
test("on mainnet every sweep route reads and writes sweeping, a write's audit row first", async () => {
  const h = harness();
  for (const [route, req, write] of [
    [`GET ${CONSOLE_API_BASE}/sweeps/sessions`, { adminUser: operator, query: { network_id: NETWORK } }, false],
    [`GET ${CONSOLE_API_BASE}/sweeps/assets`, { adminUser: operator, query: { network_id: NETWORK } }, false],
    [`POST ${CONSOLE_API_BASE}/sweeps/sessions`, { adminUser: operator, body: { network_id: NETWORK } }, true],
    [`POST ${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`, {
      adminUser: operator, params: { chainAssetId: ASSET },
      body: { sweep_enabled: true, minimum_sweep_amount: "10", retain_amount: "0", reason: "consolidate above 10" },
    }, true],
    [`POST ${CONSOLE_API_BASE}/sweeps/networks/:networkId`, {
      adminUser: operator, params: { networkId: NETWORK }, body: { enabled: false, reason: "fee spike" },
    }, true],
  ] as const) {
    h.order.length = 0;
    const { captured, res } = response();
    await withProxy(h.fetchStub as never, () => h.routes.get(route)!(req, res), "mainnet");
    assert.equal(captured.status, 200, route);
    assert.deepEqual(h.order, write ? ["audit", "proxy"] : ["proxy"], route);
  }
  const listed = async () => new Response(JSON.stringify({ cases: [], total: 0 }), {
    status: 200, headers: { "content-type": "application/json" },
  });
  const cases = response();
  await withProxy(listed as never, () => h.routes.get(`GET ${CONSOLE_API_BASE}/sweeps/cases`)!(
    { adminUser: session("operator", ["outbound_reconciliation_cases:list"]), query: {} }, cases.res), "mainnet");
  assert.deepEqual(cases.captured.body, { cases: [], total: 0 });
});

const SWITCH = `POST ${CONSOLE_API_BASE}/sweeps/networks/:networkId`;

async function pressSwitch(h: ReturnType<typeof harness>, adminUser: unknown, params: unknown, body: unknown) {
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () => h.routes.get(SWITCH)!({ adminUser, params, body }, res));
  return captured;
}

test("the auto sweep switch is audited with its verdict and reason, then forwarded to that network", async () => {
  const h = harness();
  const answered = await pressSwitch(h, operator, { networkId: NETWORK }, { enabled: false, reason: "  fee spike  " });
  assert.equal(answered.status, 200);
  assert.deepEqual(h.order, ["audit", "proxy"], "the audit row must land before the proxy call");
  assert.equal(h.rows.length, 1);
  assert.equal(h.rows[0].action, "admin_console.sweeps.switch");
  assert.equal(h.rows[0].actor_id, "ops@example.com");
  assert.equal(h.rows[0].target_type, "blockchain");
  assert.equal(h.rows[0].target_id, NETWORK);
  assert.deepEqual(h.rows[0].after_state, { auto_sweep: false, reason: "fee spike" });
  assert.ok(h.fetched[0].url.endsWith(`/api/v1/sweeps/networks/${NETWORK}`), h.fetched[0].url);
  assert.equal(h.fetched[0].method, "POST");
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), { enabled: false, reason: "fee spike" });
});

test("only custom:sweeps.run turns auto sweep; a reader is refused before anything is recorded or sent", async () => {
  const h = harness();
  const refused = await pressSwitch(h, observer, { networkId: NETWORK }, { enabled: false, reason: "fee spike" });
  assert.equal(refused.status, 403);
  assert.deepEqual(refused.body, { error: `Your role does not hold ${SWEEPS_RUN}` });
  assert.deepEqual(h.order, []);
});

test("a switch the audit trail cannot record is not attempted", async () => {
  const h = harness({ ok: false, error: "audit_events is full" });
  const answered = await pressSwitch(h, operator, { networkId: NETWORK }, { enabled: true, reason: "fees are back" });
  assert.deepEqual(h.order, ["audit"], "the proxy ran after the audit was refused");
  assert.equal(answered.status, 503);
  assert.match(String((answered.body as { error: string }).error), /^This change could not be recorded/);
});

test("a switch with a stray field, no verdict, a bad reason or a bad network reaches neither the trail nor the backend", async () => {
  const h = harness();
  for (const [params, body] of [
    [{ networkId: NETWORK }, { enabled: false, reason: "x", network_id: NETWORK }],
    [{ networkId: NETWORK }, { enabled: false, Enabled: true, reason: "x" }],
    [{ networkId: NETWORK }, { enabled: "false", reason: "x" }],
    [{ networkId: NETWORK }, { reason: "which way" }],
    [{ networkId: NETWORK }, { enabled: false, reason: "pay \u202Eout" }],
    [{ networkId: NETWORK }, { enabled: false, reason: "x".repeat(201) }],
    [{ networkId: NETWORK }, { enabled: false }],
    [{ networkId: NETWORK }, ["enabled"]],
    [{ networkId: "../assets" }, { enabled: false, reason: "x" }],
  ] as const) {
    const refused = await pressSwitch(h, operator, params, body);
    assert.equal(refused.status, 400, JSON.stringify([params, body]));
  }
  assert.deepEqual(h.order, [], "a refused switch was recorded or sent");
});

const INTERVAL = `POST ${CONSOLE_API_BASE}/sweeps/networks/:networkId/interval`;
const pacer = session("operator", [BLOCKCHAINS_SHOW, "custom:sweeps.interval"]);

async function pressInterval(h: ReturnType<typeof harness>, adminUser: unknown, params: unknown, body: unknown) {
  const { captured, res } = response();
  await withProxy(h.fetchStub as never, () => h.routes.get(INTERVAL)!({ adminUser, params, body }, res));
  return captured;
}

// SWEEP-INTERVAL: its own key, audited before the backend's switch route takes the interval alone.
test("the auto sweep interval is audited with its minutes and reason, then forwarded alone", async () => {
  const h = harness();
  const answered = await pressInterval(h, pacer, { networkId: NETWORK }, { interval_minutes: 90, reason: " fees " });
  assert.equal(answered.status, 200);
  assert.deepEqual(h.order, ["audit", "proxy"], "the audit row must land before the proxy call");
  assert.equal(h.rows[0].action, "admin_console.sweeps.interval");
  assert.deepEqual(h.rows[0].after_state, { interval_minutes: 90, reason: "fees" });
  assert.ok(h.fetched[0].url.endsWith(`/api/v1/sweeps/networks/${NETWORK}`), h.fetched[0].url);
  assert.deepEqual(JSON.parse(h.fetched[0].body ?? "{}"), { interval_minutes: 90, reason: "fees" });

  const refused = await pressInterval(harness(), operator, { networkId: NETWORK }, { interval_minutes: 90, reason: "x" });
  assert.equal(refused.status, 403, "custom:sweeps.run alone set the interval");
  for (const body of [{ interval_minutes: -1, reason: "x" }, { interval_minutes: 10081, reason: "x" },
    { interval_minutes: 1.5, reason: "x" }, { interval_minutes: "60", reason: "x" }, { interval_minutes: 60 },
    { interval_minutes: 60, enabled: true, reason: "x" }]) {
    const bad = harness();
    assert.equal((await pressInterval(bad, pacer, { networkId: NETWORK }, body)).status, 400, JSON.stringify(body));
    assert.deepEqual(bad.order, [], "a refused interval was recorded or sent");
  }
});

test("the reads forward the network id and need only blockchains:show", async () => {
  const h = harness();
  for (const path of ["sessions", "assets"]) {
    const { captured, res } = response();
    await withProxy(h.fetchStub as never, () =>
      h.routes.get(`GET ${CONSOLE_API_BASE}/sweeps/${path}`)!(
        { adminUser: observer, query: { network_id: NETWORK } },
        res,
      ),
    );
    assert.equal(captured.status, 200, path);
    assert.ok(h.fetched.at(-1)!.url.endsWith(`/api/v1/sweeps/${path}?network_id=${NETWORK}`), h.fetched.at(-1)!.url);

    const refused = response();
    await withProxy(h.fetchStub as never, () =>
      h.routes.get(`GET ${CONSOLE_API_BASE}/sweeps/${path}`)!(
        { adminUser: observer, query: { network_id: "1 OR 1=1" } },
        refused.res,
      ),
    );
    assert.equal(refused.captured.status, 400, path);
  }
  assert.equal(h.rows.length, 0, "a read wrote an audit row");
});

test("the audit builders name the target and never the service key", () => {
  const session = sweepSessionAudit(operator as never, { network_id: NETWORK, extra: "ignored" });
  assert.equal(session.targetId, NETWORK);
  assert.deepEqual(session.metadata.submitted_fields, ["network_id", "extra"]);
  assert.equal(sweepSessionAudit(operator as never, {}).targetId, "unspecified");
  const row = buildConsoleAuditRow(session as never);
  assert.equal(row.action, "admin_console.sweeps.run");

  const policy = sweepPolicyAudit(operator as never, ASSET, { sweep_enabled: false, reason: "fee spike" });
  assert.equal(policy.targetType, "chain_asset");
  assert.deepEqual(policy.after, { sweep_enabled: false, minimum_sweep_amount: null, retain_amount: null, reason: "fee spike" });
  assert.equal(sweepPolicyAudit(operator as never, ASSET, { sweep_enabled: false }).after.reason, null);

  const turned = sweepSwitchAudit(operator as never, NETWORK, { enabled: true, reason: "fees are back" });
  assert.equal(buildConsoleAuditRow(turned as never).action, "admin_console.sweeps.switch");
  assert.deepEqual(turned.after, { auto_sweep: true, reason: "fees are back" });
  assert.deepEqual(turned.metadata.submitted_fields, ["enabled", "reason"]);
});

const CASE_READER = session("observer", ["outbound_reconciliation_cases:list"]);
const LEG = "4c2b1a09-8f7e-4d6c-9b5a-3e2d1c0b9a88";
const sweepCase = (reason: string, lastCode: string | null) => ({
  id: "1f2e3d4c-5b6a-4978-8a9b-0c1d2e3f4a5b", network_id: NETWORK, chain_name: "Ethereum", network: "sepolia",
  leg_id: LEG, leg_kind: "native_transfer", symbol: "ETH", reason, last_code: lastCode,
  attention_requested_at: "2026-09-26T08:00:00Z", age_seconds: 5400,
});

async function readCases(adminUser: unknown, answer: unknown, status = 200) {
  const h = harness();
  const { captured, res } = response();
  const stub = async (url: string, init?: { method?: string }) => {
    h.fetched.push({ url, method: init?.method });
    return new Response(JSON.stringify(answer), { status, headers: { "content-type": "application/json" } });
  };
  await withProxy(stub as never, () => h.routes.get(`GET ${CONSOLE_API_BASE}/sweeps/cases`)!({ adminUser, query: {} }, res));
  return { ...captured, fetched: h.fetched, audited: h.rows };
}

test("sweep cases are for whoever reads payout cases, and nobody else", async () => {
  for (const permissions of [[BLOCKCHAINS_SHOW, SWEEPS_RUN, "outbound_reconciliation_cases:show"], []]) {
    const refused = await readCases(session("operator", permissions), { cases: [], total: 0 });
    assert.equal(refused.status, 403);
    assert.deepEqual(refused.body, { error: "Your role does not hold outbound_reconciliation_cases:list" });
    assert.deepEqual(refused.fetched, []);
  }
  const read = await readCases(CASE_READER, { cases: [], total: 0 });
  assert.equal(read.status, undefined, "answered with the default 200");
  assert.deepEqual(read.body, { cases: [], total: 0 });
  assert.equal(read.fetched.length, 1);
  assert.equal(new URL(read.fetched[0].url).pathname + new URL(read.fetched[0].url).search, "/api/v1/sweeps/cases");
  assert.equal(read.fetched[0].method, "GET");
  assert.deepEqual(read.audited, [], "a read wrote an audit row");
});

test("a sweep case leaves the console with its listed fields only, never an address or a hash", async () => {
  const planted = {
    ...sweepCase("nonce_consumed_elsewhere", "nonce_consumed_elsewhere"),
    source_address: "0x52908400098527886e0f7030069857d2e4169ee7",
    destination_address: "0xtreasury00000000000000000000000000000000",
    tx_hash: "0xfeedfeedfeed",
  };
  // The backend sends the oldest hundred; total says how many wait in all.
  const read = await readCases(CASE_READER, { cases: [planted], total: 130, treasury: "0xtreasury" });
  assert.deepEqual(read.body, { cases: [sweepCase("nonce_consumed_elsewhere", "nonce_consumed_elsewhere")], total: 130 });
  assert.doesNotMatch(JSON.stringify(read.body), /0x5290|0xtreasury|0xfeed/);
});

test("a backend that cannot list the cases is a state, not rows", async () => {
  // A refusal that happens to carry a list is still a refusal.
  for (const [answer, status] of [[{ error: "private detail" }, 500], [{ detail: "no list" }, 200], [null, 404], [{ cases: [], total: 0 }, 503]] as const) {
    const read = await readCases(CASE_READER, answer, status);
    assert.equal(read.status, status === 200 ? 502 : status);
    assert.deepEqual(read.body, { error: "Sweep cases are unavailable" });
  }
});

test("the Cases page reads sweep cases in both modes, and only for a case reader", () => {
  const sweepsTab = (...permissions: string[]) => caseTabsFor({ permissions }).some((tab) => tab.id === "sweeps");
  assert.equal(sweepsTab("outbound_reconciliation_cases:list"), true);
  assert.equal(sweepsTab("outbound_canonical_reorg_cases:list", "deposit_gaps:list", "custom:balances.read"), false);
  // Both modes mount the sweep routes: the tab follows the key alone, and its read never asks the mode.
  const page = readFileSync(new URL("../custom/Cases.vue", import.meta.url), "utf8");
  const read = page.slice(page.indexOf("async sweeps(which)"), page.indexOf("async function readNetworks"));
  assert.match(read, /json\("\/admin\/api\/sweeps\/cases"\)/);
  assert.doesNotMatch(read, /mode/i);
});

test("both modes read sweeping, with no mode note; the Networks list reads no sweep route", () => {
  // The owner dropped the Sweeping column: sweeping shows on the network page, so the list never asks.
  const page = readFileSync(new URL("../custom/Blockchains.vue", import.meta.url), "utf8");
  assert.match(page, /const modeMeta = computed\(\(\) => runtimeModeMeta\(core\.config\)\);/);
  assert.doesNotMatch(page, /loadSweep|sweeps\/|Sweeping|sweepingLabel/);
  for (const file of ["../custom/Blockchains.vue", "../custom/NetworkDetail.vue", "../custom/AssetsPanel.vue", "../custom/sweeps.ts"]) {
    assert.doesNotMatch(readFileSync(new URL(file, import.meta.url), "utf8"), /sweepNote|serverSweepPolicyNote/, file);
  }
});

test("the network page reads sweeping in both modes and puts Sweep now and Auto sweep in its header", () => {
  const page = readFileSync(new URL("../custom/NetworkDetail.vue", import.meta.url), "utf8");
  // Whoever may open the page reads its sweeping, whatever the mode.
  assert.match(page, /\bsweep: \(\) => can\(user\.value, "blockchains:show"\) && loadSweepAssets\(id\.value\)/);
  assert.match(page, /<SweepPanel v-if="can\(user, 'blockchains:show'\)"/);
  // Sweep now needs the key and a lane that opens now; the last sweep and what waits stand beside it.
  assert.match(page, /const sweepNow = computed\(\(\) => maySweep\.value && sweep\.value\?\.opens_now === true\);/);
  assert.match(page, /const maySweep = computed\(\(\) => can\(user\.value, "custom:sweeps\.run"\)\);/);
  assert.match(page, /<span v-if="sweepNow" class="network-last[^"]*">\{\{ sweepLine \}\}<\/span>/);
  assert.match(page, /<span v-if="sweepNow" class="inline-flex"><SweepNow /, "Sweep now shows where no session can open");
  assert.match(page, /<AutoSweep :network-id="id" :admin-user="user" :state="sweep" @changed="refresh\('sweep'\)" \/>/);
  assert.match(page, /<LiveUpdates :topics="\['sweeps'\]" @change="refresh\('sweep'\)" \/>/, "the switch misses the sweeps topic");
  // Both sit in the top bar with the page's other buttons.
  const bar = page.slice(page.indexOf(":to=\"`#${TOP_ACTIONS_ID}`\""), page.indexOf("</Teleport>", page.indexOf("TOP_ACTIONS_ID")));
  assert.match(bar, /<SweepNow /);
  assert.match(bar, /<AutoSweep /);
});

// The switch is drawn for custom:sweeps.run alone, says when no lane runs here, and always asks for a reason.
test("the Auto sweep switch renders only for custom:sweeps.run and posts its verdict with a reason", () => {
  const view = readFileSync(new URL("../custom/AutoSweep.vue", import.meta.url), "utf8");
  assert.match(view, /const mayRun = computed\(\(\) => can\(props\.adminUser, "custom:sweeps\.run"\)\);/);
  assert.match(view, /^  <div v-if="mayRun && state"/m);
  assert.match(view, /<Dialog v-if="state\.lane_enabled"/);
  assert.match(view, /role="switch" :aria-checked="state\.auto_sweep" aria-label="Auto sweep"/);
  assert.match(view, /disabled\s+aria-describedby="auto-sweep-not-running"/);
  assert.match(view, />Not running in this deployment</);
  assert.match(view, /setSweepSwitch\(props\.networkId, !props\.state\.auto_sweep, reason\.value\)/);
  assert.match(view, /disabled: pending\.value \|\| !reason\.value\.trim\(\)/, "the switch posts without a reason");
});

test("each reason reads as words, with the last code beside it when it says more", () => {
  const line = (reason: string, last: string | null) => sweepCaseLine(sweepCase(reason, last));
  assert.deepEqual(line("max_fee_below_base_fee", "max_fee_below_base_fee"), {
    leg: "Transfer · ETH", reason: "No block takes it at its signed fee", lastCode: "", waited: "1 h",
  });
  assert.equal(line("nonce_consumed_elsewhere", "nonce_consumed_elsewhere").reason, "Another transaction took its nonce");
  assert.deepEqual(line("reconciliation_attempts_exhausted", "reconciliation_lookup_failed"), {
    leg: "Transfer · ETH", reason: "Reconciliation ran out of attempts", lastCode: "Last: reconciliation lookup failed", waited: "1 h",
  });
  // A code nobody worded yet still shows, as words; an Object key is no wording.
  assert.equal(line("reappearance_timed_out", null).reason, "reappearance timed out");
  assert.equal(line("constructor", null).reason, "constructor");
  assert.equal(sweepCaseLine({ ...sweepCase("x", null), leg_kind: "__proto__" }).leg, "  proto   · ETH");
  assert.equal(sweepCaseLine({ ...sweepCase("x", null), leg_kind: "gas_top_up", symbol: "USDT" }).leg, "Gas top-up · USDT");
  assert.equal(sweepCaseLine({ ...sweepCase("x", null), age_seconds: 59 }).waited, "0 min");
  assert.equal(sweepCaseLine({ ...sweepCase("x", null), age_seconds: 3 * 86400 }).waited, "3 d");
});
