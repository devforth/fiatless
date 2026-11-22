import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

import { initSweepsApi, sweepPolicyAudit, sweepSessionAudit } from "./sweeps.js";
import { CONSOLE_API_BASE } from "./fiatless.js";
import { buildConsoleAuditRow } from "../consoleAudit.js";
import { serverSweepPolicyNote, showsSweepCases, sweepCaseLine } from "../custom/sweeps.js";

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

test("the sweep routes are exactly five, all under the console prefix", () => {
  const { routes } = harness();
  assert.deepEqual(
    [...routes.keys()].sort(),
    [
      `GET ${CONSOLE_API_BASE}/sweeps/assets`,
      `GET ${CONSOLE_API_BASE}/sweeps/cases`,
      `GET ${CONSOLE_API_BASE}/sweeps/sessions`,
      `POST ${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`,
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

test("on mainnet, whose backend mounts no sweep route, each one refuses before an audit row or a call, naming the terminal's commands", async () => {
  const h = harness();
  for (const [route, req] of [
    [`GET ${CONSOLE_API_BASE}/sweeps/sessions`, { adminUser: operator, query: { network_id: NETWORK } }],
    [`GET ${CONSOLE_API_BASE}/sweeps/assets`, { adminUser: operator, query: { network_id: NETWORK } }],
    [`GET ${CONSOLE_API_BASE}/sweeps/cases`, { adminUser: session("operator", ["outbound_reconciliation_cases:list"]), query: {} }],
    [`POST ${CONSOLE_API_BASE}/sweeps/sessions`, { adminUser: operator, body: { network_id: NETWORK } }],
    [`POST ${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`, {
      adminUser: operator, params: { chainAssetId: ASSET },
      body: { sweep_enabled: true, minimum_sweep_amount: "10", retain_amount: "0", reason: "consolidate above 10" },
    }],
  ] as const) {
    const { captured, res } = response();
    await withProxy(h.fetchStub as never, () => h.routes.get(route)!(req, res), "mainnet");
    assert.equal(captured.status, 403, route);
    assert.deepEqual(captured.body, {
      error: "On mainnet, sweep policies are set on the server with fiatless set-sweep-policy and " +
        "fiatless remove-sweep-policy, and sweeping runs on its own.",
    }, route);
  }
  assert.deepEqual(h.order, [], "a mainnet sweep route wrote an audit row or called the backend");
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

test("the page reads sweep cases off mainnet only, and only for a case reader", () => {
  assert.equal(showsSweepCases({ mode: "testnet" }, true), true);
  assert.equal(showsSweepCases({}, true), true, "an unset mode reads as testnet, as everywhere in the console");
  assert.equal(showsSweepCases({ mode: "mainnet" }, true), false);
  assert.equal(showsSweepCases({ mode: " MAINNET " }, true), false);
  assert.equal(showsSweepCases({ mode: "testnet" }, false), false);
});

test("mainnet's Networks page names the terminal's sweep-policy commands instead of failing to read sweeping", () => {
  const note = serverSweepPolicyNote({ mode: "mainnet" });
  assert.match(note, /fiatless set-sweep-policy/);
  assert.match(note, /fiatless remove-sweep-policy/);
  assert.equal(serverSweepPolicyNote({ mode: " MAINNET " }), note);
  // Testnet reads its sweeping as before, as does a mode the console cannot read.
  for (const meta of [{ mode: "testnet" }, {}, null, undefined, { mode: "main" }]) {
    assert.equal(serverSweepPolicyNote(meta), "", JSON.stringify(meta));
  }
  const page = readFileSync(new URL("../custom/Blockchains.vue", import.meta.url), "utf8");
  assert.match(page, /const modeMeta = computed\(\(\) => runtimeModeMeta\(core\.config\)\);/);
  assert.match(page, /const sweepNote = computed\(\(\) => serverSweepPolicyNote\(modeMeta\.value\)\);/);
  assert.match(page, /\bsweeps: \(\) => [^\n]*!sweepNote\.value && loadSweeps\(\),/, "mainnet still reads the unmounted sweep route");
  assert.match(page, /<p v-if="sweepNote"[^>]*>\{\{ sweepNote \}\}<\/p>/, "the note is not shown");
});

test("mainnet's network page reads no sweep route and shows the same note where its sweeping was", () => {
  const page = readFileSync(new URL("../custom/NetworkDetail.vue", import.meta.url), "utf8");
  assert.match(page, /const modeMeta = computed\(\(\) => runtimeModeMeta\(core\.config\)\);/);
  assert.match(page, /const sweepNote = computed\(\(\) => serverSweepPolicyNote\(modeMeta\.value\)\);/);
  assert.match(page, /\bsweep: \(\) => [^\n]*!sweepNote\.value && loadSweep\(\),/, "mainnet still reads /sweeps/assets");
  assert.match(page, /<SweepPanel v-if="[^"]*&& !sweepNote"/, "mainnet still reads /sweeps/sessions");
  assert.match(page, /<SweepNow v-if="sweep\?\.lane_enabled"/, "Sweep now shows without the sweep read");
  assert.match(page, /<AssetsPanel [^>]*:sweep-policy-note="sweepNote"/);
  const panel = readFileSync(new URL("../custom/AssetsPanel.vue", import.meta.url), "utf8");
  assert.match(panel, /<p v-if="sweepPolicyNote"[^>]*>\{\{ sweepPolicyNote \}\}<\/p>/, "the note is not shown");
  // No policy column, so no button that posts to the unmounted route.
  assert.match(panel, /<th v-if="!sweepPolicyNote"[^>]*>Sweep policy/);
  assert.match(panel, /<td v-if="!sweepPolicyNote"[^>]*>\s*<button v-if="maySweep/);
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
