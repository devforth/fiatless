import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

import { SWEEP_FIELDS, initSweepsApi, sweepPolicyAudit, sweepSessionAudit, sweepSwitchAudit } from "./sweeps.js";
import { harness, session, type Row } from "./testHarness.js";
import { buildConsoleAuditRow } from "../consoleAudit.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const ASSET = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";

const BLOCKCHAINS_SHOW = "blockchains:show";
const SWEEPS_RUN = "custom:sweeps.run";

const operator = session([BLOCKCHAINS_SHOW, SWEEPS_RUN]);
const observer = session([BLOCKCHAINS_SHOW]);

const sweeping = () =>
  harness(initSweepsApi, { backend: () => Response.json({ network_id: NETWORK, sessions: [], sweeps: [] }) });

test("sweep now is audited against the human before the backend is called", async () => {
  const h = sweeping();
  const captured = await h.call("POST /sweeps/sessions", { adminUser: operator, body: { network_id: NETWORK } });
  assert.deepEqual(h.order, ["audit", "backend"], "the audit row must land before the proxy call");
  assert.equal(h.audited.length, 1);
  assert.equal(h.audited[0].action, "admin_console.sweeps.run");
  assert.equal(h.audited[0].actor_id, "ops@example.com");
  assert.equal(h.audited[0].target_type, "blockchain");
  assert.equal(h.audited[0].target_id, NETWORK);
  assert.equal(h.fetched.length, 1);
  assert.equal(h.fetched[0].url.pathname, "/api/v1/sweeps/sessions");
  assert.equal(h.fetched[0].method, "POST");
  assert.deepEqual(h.fetched[0].body, { network_id: NETWORK });
  assert.equal(captured.status, 200);
});

test("a malformed network id reaches neither the audit trail nor the backend", async () => {
  const h = sweeping();
  const captured = await h.call("POST /sweeps/sessions", { adminUser: operator, body: { network_id: "tron' OR 1=1" } });
  assert.deepEqual(h.order, []);
  assert.equal(captured.status, 400);
});

// Go reads a member under any case, so a variant was audited as one network and swept another.
test("a member the backend would read under another name is refused before anything is recorded or sent", async () => {
  const h = sweeping();
  for (const [route, params, body] of [
    ["sessions", {}, { network_id: NETWORK, NETWORK_ID: ASSET }],
    ["sessions", {}, { network_id: NETWORK, project: "x" }],
    ["assets/:chainAssetId", { chainAssetId: ASSET }, { sweep_enabled: false, Sweep_Enabled: true, reason: "stop" }],
    ["assets/:chainAssetId", { chainAssetId: ASSET }, { sweep_enabled: "false", reason: "stop" }],
  ] as const) {
    const captured = await h.call(`POST /sweeps/${route}`, { adminUser: operator, params, body });
    assert.equal(captured.status, 400, JSON.stringify(body));
    assert.match(captured.body.error, /^This request takes a JSON object of /);
  }
  assert.deepEqual(h.order, [], "a refused body was recorded or sent");
});

test("a sweep policy is audited with its thresholds and reason, then forwarded to that asset", async () => {
  const h = sweeping();
  const captured = await h.call("POST /sweeps/assets/:chainAssetId", {
    adminUser: operator,
    params: { chainAssetId: ASSET },
    body: { sweep_enabled: true, minimum_sweep_amount: "10", retain_amount: "0.5", reason: "consolidate above 10" },
  });
  assert.deepEqual(h.order, ["audit", "backend"]);
  assert.equal(h.audited[0].action, "admin_console.sweeps.policy");
  assert.equal(h.audited[0].target_type, "chain_asset");
  assert.equal(h.audited[0].target_id, ASSET);
  assert.deepEqual(h.audited[0].after_state, {
    sweep_enabled: true,
    minimum_sweep_amount: "10",
    retain_amount: "0.5",
    reason: "consolidate above 10",
  });
  assert.equal(h.fetched[0].url.pathname, `/api/v1/sweeps/assets/${ASSET}`);
  assert.equal(captured.status, 200);

  const bad = await h.call("POST /sweeps/assets/:chainAssetId", {
    adminUser: operator,
    params: { chainAssetId: "../wallets" },
    body: { sweep_enabled: true, reason: "x" },
  });
  assert.equal(bad.status, 400);
  assert.equal(h.audited.length, 1, "a malformed asset id was audited");
});

test("a sweep policy's reason must pass the backend's reason rule before anything is recorded or sent", async () => {
  const h = sweeping();
  const post = (body: Row) =>
    h.call("POST /sweeps/assets/:chainAssetId", { adminUser: operator, params: { chainAssetId: ASSET }, body });
  // Empty, blank, a bidi override, a zero-width space, a control character, a lone surrogate, too long, not text.
  for (const reason of [
    "",
    "   ",
    "pay \u202Eout",
    "a\u200Bb",
    "a\u0007b",
    "half \uD800",
    "x".repeat(201),
    42,
    null,
    undefined,
  ]) {
    const refused = await post({ sweep_enabled: false, reason });
    assert.equal(refused.status, 400, JSON.stringify(reason));
    assert.deepEqual(refused.body, { error: "A reason is required: 1 to 200 printable characters" });
  }
  assert.deepEqual(h.order, [], "a refused reason was recorded or sent");

  // Trimmed, and counted in characters: 200 of them, each two UTF-16 units, still pass.
  for (const [given, kept] of [
    ["  fee spike  ", "fee spike"],
    ["😀".repeat(200), "😀".repeat(200)],
  ]) {
    const accepted = await post({ sweep_enabled: true, minimum_sweep_amount: "10", reason: given });
    assert.equal(accepted.status, 200, given);
    assert.equal((h.audited.at(-1)!.after_state as { reason: unknown }).reason, kept);
    assert.equal(h.fetched.at(-1)!.body.reason, kept, "the backend got another reason than the one recorded");
  }
  assert.deepEqual(h.order, ["audit", "backend", "audit", "backend"]);
});

// A person controls sweeping on mainnet too. Each route reads or writes as on testnet.
test("on mainnet every sweep route reads and writes sweeping, a write's audit row first", async (t) => {
  const mode = process.env.MODE;
  process.env.MODE = "mainnet";
  t.after(() => (mode === undefined ? delete process.env.MODE : (process.env.MODE = mode)));
  const h = sweeping();
  for (const [route, req, write] of [
    ["GET /sweeps", { adminUser: operator, query: { network_id: NETWORK } }, false],
    ["GET /sweeps/assets", { adminUser: operator, query: { network_id: NETWORK } }, false],
    ["POST /sweeps/sessions", { adminUser: operator, body: { network_id: NETWORK } }, true],
    [
      "POST /sweeps/assets/:chainAssetId",
      {
        adminUser: operator,
        params: { chainAssetId: ASSET },
        body: { sweep_enabled: true, minimum_sweep_amount: "10", retain_amount: "0", reason: "consolidate above 10" },
      },
      true,
    ],
    [
      "POST /sweeps/networks/:networkId",
      {
        adminUser: operator,
        params: { networkId: NETWORK },
        body: { enabled: false, reason: "fee spike" },
      },
      true,
    ],
  ] as const) {
    h.events.length = 0;
    const captured = await h.call(route, req);
    assert.equal(captured.status, 200, route);
    assert.deepEqual(h.order, write ? ["audit", "backend"] : ["backend"], route);
  }
});

const SWITCH = "POST /sweeps/networks/:networkId";

const pressSwitch = (h: ReturnType<typeof sweeping>, adminUser: unknown, params: unknown, body: unknown) =>
  h.call(SWITCH, { adminUser, params, body });

test("the auto sweep switch is audited with its verdict and reason, then forwarded to that network", async () => {
  const h = sweeping();
  const answered = await pressSwitch(h, operator, { networkId: NETWORK }, { enabled: false, reason: "  fee spike  " });
  assert.equal(answered.status, 200);
  assert.deepEqual(h.order, ["audit", "backend"], "the audit row must land before the proxy call");
  assert.equal(h.audited.length, 1);
  assert.equal(h.audited[0].action, "admin_console.sweeps.switch");
  assert.equal(h.audited[0].actor_id, "ops@example.com");
  assert.equal(h.audited[0].target_type, "blockchain");
  assert.equal(h.audited[0].target_id, NETWORK);
  assert.deepEqual(h.audited[0].after_state, { auto_sweep: false, reason: "fee spike" });
  assert.equal(h.fetched[0].url.pathname, `/api/v1/sweeps/networks/${NETWORK}`);
  assert.equal(h.fetched[0].method, "POST");
  assert.deepEqual(h.fetched[0].body, { enabled: false, reason: "fee spike" });
});

test("a switch with a stray field, no verdict, a bad reason or a bad network reaches neither the trail nor the backend", async () => {
  const h = sweeping();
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

const INTERVAL = "POST /sweeps/networks/:networkId/interval";
const pacer = session([BLOCKCHAINS_SHOW, "custom:sweeps.interval"]);

const pressInterval = (h: ReturnType<typeof sweeping>, adminUser: unknown, params: unknown, body: unknown) =>
  h.call(INTERVAL, { adminUser, params, body });

// Its own key, audited before the backend's switch route takes the interval alone.
test("the auto sweep interval is audited with its minutes and reason, then forwarded alone", async () => {
  const h = sweeping();
  const answered = await pressInterval(h, pacer, { networkId: NETWORK }, { interval_minutes: 90, reason: " fees " });
  assert.equal(answered.status, 200);
  assert.deepEqual(h.order, ["audit", "backend"], "the audit row must land before the proxy call");
  assert.equal(h.audited[0].action, "admin_console.sweeps.interval");
  assert.deepEqual(h.audited[0].after_state, { interval_minutes: 90, reason: "fees" });
  assert.equal(h.fetched[0].url.pathname, `/api/v1/sweeps/networks/${NETWORK}`);
  assert.deepEqual(h.fetched[0].body, { interval_minutes: 90, reason: "fees" });

  const refused = await pressInterval(
    sweeping(),
    operator,
    { networkId: NETWORK },
    { interval_minutes: 90, reason: "x" },
  );
  assert.equal(refused.status, 403, "custom:sweeps.run alone set the interval");
  for (const body of [
    { interval_minutes: -1, reason: "x" },
    { interval_minutes: 10081, reason: "x" },
    { interval_minutes: 1.5, reason: "x" },
    { interval_minutes: "60", reason: "x" },
    { interval_minutes: 60 },
    { interval_minutes: 60, enabled: true, reason: "x" },
  ]) {
    const bad = sweeping();
    assert.equal((await pressInterval(bad, pacer, { networkId: NETWORK }, body)).status, 400, JSON.stringify(body));
    assert.deepEqual(bad.order, [], "a refused interval was recorded or sent");
  }
});

test("the reads forward the network id and need only blockchains:show", async () => {
  const h = sweeping();
  for (const path of ["", "/assets"]) {
    const captured = await h.call(`GET /sweeps${path}`, { adminUser: observer, query: { network_id: NETWORK } });
    assert.equal(captured.status, 200, path);
    assert.equal(h.fetched.at(-1)!.url.pathname, `/api/v1/sweeps${path}`);
    assert.equal(h.fetched.at(-1)!.url.search, `?network_id=${NETWORK}`);

    const refused = await h.call(`GET /sweeps${path}`, { adminUser: observer, query: { network_id: "1 OR 1=1" } });
    assert.equal(refused.status, 400, path);
  }
  assert.equal(h.audited.length, 0, "a read wrote an audit row");
});

test("the audit builders name the target and never the service key", () => {
  const session = sweepSessionAudit(operator as never, { network_id: NETWORK, extra: "ignored" });
  assert.equal(session.targetId, NETWORK);
  assert.deepEqual(session.metadata.submitted_fields, ["network_id", "extra"]);
  assert.equal(sweepSessionAudit(operator as never, {}).targetId, "unspecified");
  assert.deepEqual(session.after, { requested: "sweep_now" });
  const row = buildConsoleAuditRow(session as never);
  assert.equal(row.action, "admin_console.sweeps.run");

  const policy = sweepPolicyAudit(operator as never, ASSET, { sweep_enabled: false, reason: "fee spike" });
  assert.equal(policy.targetType, "chain_asset");
  assert.deepEqual(policy.after, {
    sweep_enabled: false,
    minimum_sweep_amount: null,
    retain_amount: null,
    reason: "fee spike",
  });
  assert.equal(sweepPolicyAudit(operator as never, ASSET, { sweep_enabled: false }).after.reason, null);

  const turned = sweepSwitchAudit(operator as never, NETWORK, { enabled: true, reason: "fees are back" });
  assert.equal(buildConsoleAuditRow(turned as never).action, "admin_console.sweeps.switch");
  assert.deepEqual(turned.after, { auto_sweep: true, reason: "fees are back" });
  assert.deepEqual(turned.metadata.submitted_fields, ["enabled", "reason"]);
});

// Whoever may open a network reads its sweeps: no field key covers them, so no customer address or hash leaves.
test("a sweep leaves the console with its listed fields and whether it was sent, never an address or a hash", async () => {
  const h = sweeping();
  const listed = {
    id: "1f2e3d4c-5b6a-4978-8a9b-0c1d2e3f4a5b",
    network_id: NETWORK,
    kind: "sweep",
    asset_id: ASSET,
    asset_key: "native",
    symbol: "TRX",
    amount: "35",
    fee: "1.1",
    status: "failed",
    failure_code: "sweep_stale",
    waiting_code: null,
    after_withdrawal_id: null,
    created_at: "2026-12-01T08:00:00Z",
    completed_at: "2026-12-01T08:01:00Z",
  };
  const planted = {
    ...listed,
    source_address: "TAcmeCustomerNiLe00000000000000042",
    destination_address: "TTreasuryAddr",
    tx_hash: "feedfeed",
  };
  const read = (body: unknown, status = 200) => {
    h.fakes.backend = () => Response.json(body, { status });
    return h.call("GET /sweeps", { adminUser: observer, query: { network_id: NETWORK } });
  };
  const sent = await read({ network_id: NETWORK, sweeps: [planted, { ...listed, id: "x", tx_hash: null }] });
  assert.deepEqual(sent.body, {
    network_id: NETWORK,
    sweeps: [
      { ...listed, sent: true },
      { ...listed, id: "x", sent: false },
    ],
  });
  assert.doesNotMatch(JSON.stringify(sent.body), /TAcme|TTreasury|feedfeed/);
  assert.deepEqual(Object.keys(sent.body.sweeps[0]).sort(), [...SWEEP_FIELDS, "sent"].sort());
  assert.equal(h.fetched.at(-1)!.url.pathname, `/api/v1/sweeps`);
  assert.equal(h.fetched.at(-1)!.url.search, `?network_id=${NETWORK}`);
  // A refusal that happens to carry a list is still a refusal.
  for (const [body, status] of [
    [{ error: "private detail" }, 500],
    [{ detail: "no list" }, 200],
    [{ sweeps: [] }, 503],
  ] as const) {
    const refused = await read(body, status);
    assert.equal(refused.status, status === 200 ? 502 : status);
    assert.deepEqual(refused.body, { error: "Sweeps are unavailable" });
  }
  assert.equal(h.audited.length, 0, "a read wrote an audit row");
});

test("the sweep helpers carry no mode note", () => {
  for (const file of ["../../custom/shared/sweeps.ts"]) {
    assert.doesNotMatch(readFileSync(new URL(file, import.meta.url), "utf8"), /sweepNote|serverSweepPolicyNote/, file);
  }
});
