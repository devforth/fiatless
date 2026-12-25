import test from "node:test";
import assert from "node:assert/strict";

import { FEE_POLICY_DOOR, FEE_POLICY_SQL, initEvmFeesApi } from "./evmFees.js";
import { harness, session, type Row } from "./testHarness.js";
import { FEE_POLICY_DOOR as DIALOG_DOOR } from "../../custom/lib/feeLimits.js";
import { CONSOLE_AUDIT_ACTION_PREFIX } from "../consoleAudit.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const ROUTE = "/networks/:networkId/fee-policy";
const limits = {
  maximum_gas_limit: 200000,
  maximum_fee_per_gas_atomic: "50000000000",
  maximum_total_fee_atomic: "5000000000000000",
  change_reason: "fees on Ethereum rose",
};

const fees = (rows: Row[] = []) =>
  harness(initEvmFeesApi, {
    query: () => rows,
    backend: () => Response.json({ revision: 2, status: "pending_restart" }),
    stepUp: true,
  });
const door = (body: unknown, networkId = NETWORK) => ({
  adminUser: session([FEE_POLICY_DOOR]),
  params: { networkId },
  body,
});

test("the door reads and sets one network's limits under the console prefix, with the dialog's key", () => {
  assert.deepEqual([...fees().routes.keys()].sort(), [`GET ${ROUTE}`, `POST ${ROUTE}`]);
  assert.equal(FEE_POLICY_DOOR, DIALOG_DOOR);
  assert.match(FEE_POLICY_SQL, /FROM public\.evm_fee_policies/);
  assert.match(FEE_POLICY_SQL, /ORDER BY revision DESC/);
  // The form starts from the estimation the newest revision holds.
  for (const column of [
    "gas_headroom",
    "base_fee_headroom",
    "slow_fee_multiplier",
    "normal_fee_multiplier",
    "fast_fee_multiplier",
  ]) {
    assert.match(FEE_POLICY_SQL, new RegExp(`\\b${column}_bps\\b`), column);
  }
});

test("the newest revision is read in wei as text, and a role without the network page reads nothing", async () => {
  const newest = {
    revision: "2",
    maximum_gas_limit: "200000",
    maximum_fee_per_gas_atomic: "50000000000",
    maximum_total_fee_atomic: "5000000000000000",
    created_at: "2026-11-25T00:00:00Z",
  };
  const h = fees([newest]);
  const read = await h.call(`GET ${ROUTE}`, {
    adminUser: session(["blockchains:show"]),
    params: { networkId: NETWORK },
  });
  assert.equal(read.status, 200);
  assert.deepEqual(read.body, { policy: newest });
  assert.deepEqual(h.queries[0].params, [NETWORK]);
  const refused = await h.call(`GET ${ROUTE}`, {
    adminUser: session(["custom:reference.read", FEE_POLICY_DOOR]),
    params: { networkId: NETWORK },
  });
  assert.equal(refused.status, 403);
  assert.equal(h.queries.length, 1, "a refused read reached the database");
  const none = fees([]);
  assert.deepEqual(
    (await none.call(`GET ${ROUTE}`, { adminUser: session(["blockchains:show"]), params: { networkId: NETWORK } }))
      .body,
    { policy: null },
  );
});

test("the person is on record before the service key asks the backend, with what they asked for", async () => {
  const h = fees();
  const answer = await h.call(`POST ${ROUTE}`, door(limits));
  assert.equal(answer.status, 200);
  assert.deepEqual(h.order, ["audit", "backend"]);
  assert.equal(h.audited[0].action, `${CONSOLE_AUDIT_ACTION_PREFIX}fee_policy.configure`);
  assert.equal(h.audited[0].target_id, NETWORK);
  assert.deepEqual(h.audited[0].after_state, limits);
  assert.equal(h.fetched[0].url.pathname, `/api/v1/networks/${NETWORK}/fee-policy`);
  assert.deepEqual(h.fetched[0].body, { ...limits, console_audit_event_id: h.audited[0].id });
});

// The backend takes the estimation's settings only with the console's row, so this door is the only way to them.
test("the estimation's settings go to the backend as sent, recorded with the ceilings", async () => {
  const h = fees();
  const estimation = { ...limits, base_fee_headroom_bps: 15000, fast_fee_multiplier_bps: 13000 };
  const answer = await h.call(`POST ${ROUTE}`, door(estimation));
  assert.equal(answer.status, 200);
  assert.deepEqual(h.audited[0].after_state, estimation);
  assert.deepEqual(h.fetched[0].body, { ...estimation, console_audit_event_id: h.audited[0].id });
});

test("a body the backend would read differently, or a network id that is no uuid, never leaves the console", async () => {
  const h = fees();
  for (const body of [
    { ...limits, maximum_gas_limit: "200000" },
    { ...limits, maximum_fee_per_gas_atomic: 50000000000 },
    { ...limits, gas_headroom_bps: "15000" },
    { ...limits, base_fee_headroom_bps: null },
    { ...limits, MAXIMUM_TOTAL_FEE_ATOMIC: "1" },
  ]) {
    const answer = await h.call(`POST ${ROUTE}`, door(body));
    assert.equal(answer.status, 400, JSON.stringify(body));
  }
  const id = await h.call(`POST ${ROUTE}`, door(limits, "x OR 1=1"));
  assert.equal(id.status, 400);
  assert.deepEqual(h.order, []);
});
