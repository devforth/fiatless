import test from "node:test";
import assert from "node:assert/strict";

import { initTreasuryApi } from "./treasury.js";
import { harness, session, type Row } from "./testHarness.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const ASSET = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";
const READ = "GET /treasury";
const COUNT = "POST /treasury/counts";
const DOOR = "custom:treasury.count";
const BALANCES = "custom:balances.read";

const counting = (body: Row, permissions = [DOOR]) => ({ adminUser: session(permissions), body });
const valid = {
  network_id: NETWORK,
  chain_asset_id: ASSET,
  position: 120,
  expected_gap: "0.00136473",
  reason: "Faucet top-up",
};
// What the backend takes: the asset alone names the network.
const sent = { asset_id: ASSET, position: 120, expected_gap: "0.00136473", reason: "Faucet top-up" };
// What the dialog posts: the backend's fields and the amount typed back.
const typed = { ...valid, typed_amount: "0.00136473" };

const treasury = (body: unknown = { id: "count" }, status = 201) =>
  harness(initTreasuryApi, { backend: () => Response.json(body, { status }) });

test("the read is the backend's treasury overview, field by field, never cached", async () => {
  const asset = {
    asset_id: ASSET,
    symbol: "BTC",
    decimals: 8,
    custody: {
      amount: "1.5",
      treasury: "1",
      deposits: "0.5",
      staked: null,
      deposits_complete: true,
      position: 120,
      block_hash: "00ab",
      read_at: "2026-11-24T10:00:00Z",
      source: "node",
      verifying: "1.75",
    },
    counted: "1.499999999999999999",
    gap: "0.000000000000000001",
    gap_state: "countable",
    not_settled_reason: null,
    ledger: { confirmed: "1.4", held: "0", available: "1.4" },
    payable: "1.39",
    transfer_refusal: null,
    funding: { automatic: false, reason: "needs_count", counted_since: null, last_count: null },
  };
  const unread = { network_id: NETWORK, name: "Signet before its identity", namespace: null, assets: [] };
  const overview = {
    networks: [{ network_id: NETWORK, name: "Bitcoin Signet", namespace: "bip122", assets: [asset] }, unread],
  };
  const h = treasury({ ...overview, unknown_field: "dropped" }, 200);
  const reply = await h.call(READ, { adminUser: session([BALANCES]) });
  assert.equal(reply.status, 200);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  // The console's words: whether the ledger counts by itself, and a family not known yet as no family.
  const read = {
    networks: [
      {
        ...overview.networks[0],
        assets: [
          { ...asset, funding: { counted: false, reason: "needs_count", counted_since: null, last_count: null } },
        ],
      },
      { ...unread, namespace: "" },
    ],
  };
  assert.deepEqual(
    reply.body,
    read,
    "the exact amounts or a field changed on the way, or a field nobody reads rode along",
  );
  assert.equal(h.fetched.length, 1);
  assert.equal(h.fetched[0].url.pathname, "/api/v1/admin/treasury");
  assert.equal(h.fetched[0].method, "GET");
  assert.deepEqual(h.order, ["backend"], "a read writes no audit row");
});

test("a Count records the person first, then sends that record's id with exactly the backend's fields", async () => {
  const h = treasury();
  const reply = await h.call(
    COUNT,
    counting({
      ...valid,
      reason: "  Faucet top-up  ",
      typed_amount: " 0.001364730 ",
      console_audit_event_id: "forged",
      created_by: "someone",
    }),
  );
  assert.equal(reply.status, 201);
  assert.deepEqual(h.order, ["audit", "backend"], "the audit row must land before the backend call");

  assert.equal(h.audited.length, 1);
  const row = h.audited[0];
  assert.equal(row.action, "admin_console.treasury.count");
  assert.equal(row.actor_type, "admin_user");
  assert.equal(row.actor_id, "ops@example.com");
  assert.equal(row.target_type, "chain_asset");
  assert.equal(row.target_id, ASSET);
  assert.deepEqual(row.after_state, {
    network_id: NETWORK,
    position: 120,
    expected_gap: "0.00136473",
    reason: "Faucet top-up",
  });

  assert.equal(h.fetched.length, 1);
  assert.equal(h.fetched[0].url.pathname, "/api/v1/admin/treasury/counts");
  assert.equal(h.fetched[0].method, "POST");
  // The backend refuses unknown fields and takes the person from this audit row, so both matter; the asset names its network.
  assert.deepEqual(h.fetched[0].body, { ...sent, console_audit_event_id: row.id });
  assert.match(String(row.id), /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);

  const again = await h.call(COUNT, counting(typed));
  assert.equal(again.status, 201);
  assert.notEqual(h.audited[1].id, row.id, "every Count gets its own audit row");
  assert.equal(h.fetched[1].body.console_audit_event_id, h.audited[1].id);
});

test("a malformed Count reaches neither the audit trail nor the backend", async () => {
  const h = treasury();
  for (const body of [
    { ...typed, network_id: "tron' OR 1=1" },
    { ...typed, position: -1 },
    { ...typed, position: "120" },
    { ...typed, expected_gap: "0.0" },
    { ...typed, expected_gap: "-0.5" },
    { ...typed, reason: "" },
    { ...typed, reason: "line\nbreak" },
    { ...typed, reason: "я".repeat(201) },
    {},
  ]) {
    const reply = await h.call(COUNT, counting(body));
    assert.equal(reply.status, 400, JSON.stringify(body));
    assert.equal(typeof (reply.body as { error?: unknown }).error, "string");
  }
  assert.deepEqual(h.order, []);
});

test("a Count needs the amount typed back, and the typed amount never reaches the backend", async () => {
  const h = treasury();
  const untyped = await h.call(COUNT, counting(valid));
  assert.equal(untyped.status, 400);
  assert.deepEqual(untyped.body, { error: "Type the amount exactly as shown to count it" });
  const mistyped = await h.call(COUNT, counting({ ...valid, typed_amount: "0.0013647" }));
  assert.equal(mistyped.status, 400);
  assert.deepEqual(h.order, []);

  const reply = await h.call(COUNT, counting({ ...valid, typed_amount: "0.001364730" }));
  assert.equal(reply.status, 201);
  assert.deepEqual(h.order, ["audit", "backend"]);
  assert.equal("typed_amount" in h.fetched[0].body, false);
});

test("starting to count is the same door: its own key, a reason, the audit row first, and no typing", async () => {
  const start = { ...valid, expected_gap: "0" };
  const refused = treasury();
  assert.equal((await refused.call(COUNT, counting(start, [BALANCES]))).status, 403);
  assert.equal((await refused.call(COUNT, counting({ ...start, reason: " " }))).status, 400);
  assert.deepEqual(refused.order, []);

  const h = treasury();
  const reply = await h.call(COUNT, counting(start));
  assert.equal(reply.status, 201);
  assert.deepEqual(h.order, ["audit", "backend"]);
  // The backend binds the start to this row: same action, network, position and a gap of 0.
  assert.equal(h.audited[0].action, "admin_console.treasury.count");
  assert.deepEqual(h.audited[0].after_state, {
    network_id: NETWORK,
    position: 120,
    expected_gap: "0",
    reason: "Faucet top-up",
  });
  assert.deepEqual(h.fetched[0].body, {
    ...sent,
    expected_gap: "0",
    console_audit_event_id: h.audited[0].id,
  });
});

test("a refusal comes back as the backend wrote it, status and all", async () => {
  const refusal = {
    error: {
      code: "not_settled",
      message: "the reading's position is not settled: payout_unsettled",
      not_settled_reason: "payout_unsettled",
    },
    request_id: "r1",
  };
  const h = treasury(refusal, 409);
  const reply = await h.call(COUNT, counting(typed));
  assert.equal(reply.status, 409);
  assert.deepEqual(reply.body, {
    error: { code: "not_settled", message: refusal.error.message, rule: "payout_unsettled" },
  });
});
