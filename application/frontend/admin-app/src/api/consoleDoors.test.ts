import test from "node:test";
import assert from "node:assert/strict";

import { initConsoleDoorsApi } from "./consoleDoors.js";
import { harness, session, type Row } from "./testHarness.js";
import {
  CAPABILITY_DOOR,
  CLEAR_HALT_DOOR,
  DOOR_REFUSAL_CODES,
  END_PAYOUT_DOOR,
  HOLD_SENDS_DOOR,
  RELEASE_PAYOUT_DOOR,
  RETRY_HISTORY_DOOR,
  SKIP_UNREADABLE_DOOR,
  doorRefusal,
} from "../../custom/shared/consoleDoors.js";
import { REBIND_DOOR } from "../../custom/shared/treasuryBinding.js";

const ID = "4d1f8e2a-6b3c-4a5d-9e7f-1a2b3c4d5e6f";
const REASON = "Checked on the explorer: the node is synced again";

// One door: its route, key, the request it takes, and what its audit row and backend call must carry.
type Door = {
  route: string;
  key: string;
  params: Row;
  body: Row;
  action: string;
  targetType: string;
  after: Row;
  backendPath: string;
  // What the backend gets, where it names the recorded decision otherwise.
  sent?: Row;
};
const BLOCK = "0000000004515fa0c7d1c2b3a4958677685940312233445566778899aabbccdd";
const TRANSACTION = "9c78f385c7d1c2b3a4958677685940312233445566778899aabbccddeeff0011";
const DOORS: Door[] = [
  {
    route: "POST /networks/:networkId/clear-halt",
    key: CLEAR_HALT_DOOR,
    params: { networkId: ID },
    body: { reason: REASON },
    action: "admin_console.scanners.clear_halt",
    targetType: "blockchain",
    after: { reason: REASON },
    backendPath: `/api/v1/admin/networks/${ID}/clear-halt`,
  },
  {
    route: "POST /assets/:assetId/capability",
    key: CAPABILITY_DOOR,
    params: { assetId: ID },
    body: { capability: "deposit", enabled: false, reason: REASON },
    action: "admin_console.assets.capability",
    targetType: "chain_asset",
    after: { capability: "deposit", enabled: false, reason: REASON },
    backendPath: `/api/v1/admin/assets/${ID}/capability`,
  },
  {
    route: "POST /payout-sends",
    key: HOLD_SENDS_DOOR,
    params: {},
    body: { held: true, reason: REASON },
    action: "admin_console.payouts.hold",
    targetType: "payout_sends",
    after: { held: true, reason: REASON },
    backendPath: "/api/v1/admin/payout-sends",
  },
  // The trail redacts a key that names a hash, and the backend compares the row: the row's keys name none.
  {
    route: "POST /networks/:networkId/skip-unreadable",
    key: SKIP_UNREADABLE_DOOR,
    params: { networkId: ID },
    body: { block: BLOCK, transaction: TRANSACTION, nothing_left_own_addresses: true, reason: REASON },
    action: "admin_console.scanners.skip_unreadable",
    targetType: "blockchain",
    after: { block: BLOCK, transaction: TRANSACTION, nothing_left_own_addresses: true, reason: REASON },
    backendPath: `/api/v1/admin/networks/${ID}/skip-unreadable`,
    sent: { block_hash: BLOCK, tx_hash: TRANSACTION, nothing_left_own_addresses: true, reason: REASON },
  },
  {
    route: "POST /wallets/:walletId/resume-history",
    key: RETRY_HISTORY_DOOR,
    params: { walletId: ID },
    body: { reason: REASON },
    action: "admin_console.history.resume",
    targetType: "wallet",
    after: { reason: REASON },
    backendPath: `/api/v1/admin/wallets/${ID}/resume-history`,
  },
  {
    route: "POST /networks/:networkId/deposit-index",
    key: REBIND_DOOR,
    params: { networkId: ID },
    body: { index: 412, reason: REASON },
    action: "admin_console.deposit_index.raise",
    targetType: "blockchain",
    after: { index: 412, reason: REASON },
    backendPath: `/api/v1/admin/networks/${ID}/deposit-index`,
  },
  {
    route: "POST /withdrawals/:withdrawalId/release",
    key: RELEASE_PAYOUT_DOOR,
    params: { withdrawalId: ID },
    body: { reason: REASON },
    action: "admin_console.payouts.release_repeated",
    targetType: "withdrawal",
    after: { reason: REASON },
    backendPath: `/api/v1/admin/payouts/${ID}/release`,
  },
  {
    route: "POST /withdrawals/:withdrawalId/paid-by",
    key: END_PAYOUT_DOOR,
    params: { withdrawalId: ID },
    body: { transaction: ` ${TRANSACTION}\n`, reason: REASON },
    action: "admin_console.withdrawals.paid_by",
    targetType: "withdrawal",
    after: { transaction: TRANSACTION, reason: REASON },
    backendPath: `/api/v1/admin/payouts/${ID}/paid-by`,
    sent: { tx_hash: TRANSACTION, reason: REASON },
  },
  {
    route: "POST /withdrawals/:withdrawalId/fail",
    key: END_PAYOUT_DOOR,
    params: { withdrawalId: ID },
    body: { checked_not_paid: true, not_paid_by: [TRANSACTION], reason: REASON },
    action: "admin_console.withdrawals.fail",
    targetType: "withdrawal",
    after: { checked_not_paid: true, not_paid_by: [TRANSACTION], reason: REASON },
    backendPath: `/api/v1/admin/payouts/${ID}/fail`,
  },
  {
    route: "POST /withdrawals/:withdrawalId/fill-nonce-gap",
    key: END_PAYOUT_DOOR,
    params: { withdrawalId: ID },
    body: { nonce: " 5 ", reason: REASON },
    action: "admin_console.withdrawals.fill_nonce_gap",
    targetType: "withdrawal",
    after: { nonce: "5", reason: REASON },
    backendPath: `/api/v1/admin/payouts/${ID}/fill-nonce-gap`,
  },
];

// Every door's answer reads as done but the hold's, which the page shows: one body serves them all.
const HELD = { held: true, reason: REASON, by: "ops@example.com", at: "2026-12-03T10:00:00Z", queued: 0, signing: 0 };

const doors = (body: unknown = HELD, status = 200) =>
  harness(initConsoleDoorsApi, { backend: () => Response.json(body, { status }) });

const pressing = (door: Door, permissions: string[], body: unknown = door.body) => ({
  adminUser: session(permissions),
  params: door.params,
  body,
});

test("the audit row comes first and names the person; the backend gets exactly what it recorded and the row's id", async () => {
  for (const door of DOORS) {
    const h = doors();
    const forged = {
      ...door.body,
      reason: `  ${REASON}  `,
      console_audit_event_id: "forged",
      by: "someone@else",
      status: "confirmed",
    };
    const reply = await h.call(door.route, pressing(door, [door.key], forged));
    assert.equal(reply.status, 200, door.route);
    assert.equal(reply.headers["Cache-Control"], "no-store");
    assert.deepEqual(h.order, ["audit", "backend"], `${door.route}: the audit row must land before the backend call`);
    const [row] = h.audited;
    assert.deepEqual(
      [row.action, row.actor_type, row.actor_id, row.target_type],
      [door.action, "admin_user", "ops@example.com", door.targetType],
    );
    assert.equal(row.target_id, door.params[Object.keys(door.params)[0]] ?? "every network");
    assert.deepEqual(row.after_state, door.after, door.route);
    assert.equal(h.fetched[0].path, door.backendPath);
    assert.equal(h.fetched[0].method, "POST");
    // The backend refuses unknown fields, compares these with the row, and finds the person through the row's id.
    assert.deepEqual(h.fetched[0].body, { ...(door.sent ?? door.after), console_audit_event_id: row.id }, door.route);
  }
});

test("the keys of the older release's doors end no payout", async () => {
  const old = ["custom:withdrawals.fail", "custom:withdrawals.fail_consumed_nonce", "custom:cases.resolve"];
  for (const door of DOORS.filter((each) => each.key === END_PAYOUT_DOOR)) {
    const h = doors();
    assert.equal((await h.call(door.route, pressing(door, old))).status, 403, door.route);
    assert.deepEqual(h.order, []);
  }
});

test("a malformed request reaches neither the audit trail nor the backend", async () => {
  const malformed: [Door, Row, unknown][] = [];
  for (const door of DOORS) {
    for (const reason of [undefined, "", "   ", "line\nbreak", "я".repeat(201), 42]) {
      malformed.push([door, door.params, { ...door.body, reason }]);
    }
    if (Object.keys(door.params).length > 0) {
      const name = Object.keys(door.params)[0];
      for (const id of ["", `{${ID}}`, `${ID}/../../treasury/counts`, "not-a-uuid"])
        malformed.push([door, { [name]: id }, door.body]);
    }
  }
  const [, capability, sends] = DOORS;
  for (const capabilityName of [undefined, "withdraw", "Deposit"]) {
    malformed.push([capability, capability.params, { ...capability.body, capability: capabilityName }]);
  }
  for (const enabled of [undefined, "false", 0, null])
    malformed.push([capability, capability.params, { ...capability.body, enabled }]);
  for (const held of [undefined, "true", 1, null]) malformed.push([sends, sends.params, { ...sends.body, held }]);

  const skip = DOORS.find((door) => door.key === SKIP_UNREADABLE_DOOR)!;
  for (const field of ["block", "transaction"]) {
    for (const value of [undefined, "", "0".repeat(31), "0".repeat(89), `${BLOCK} `, "'; DROP TABLE", 42])
      malformed.push([skip, skip.params, { ...skip.body, [field]: value }]);
  }
  for (const value of [undefined, false, "true", 1])
    malformed.push([skip, skip.params, { ...skip.body, nothing_left_own_addresses: value }]);
  const raise = DOORS.find((door) => door.key === REBIND_DOOR)!;
  for (const index of [undefined, null, "412", 0, -1, 1.5, 2_147_483_648])
    malformed.push([raise, raise.params, { ...raise.body, index }]);
  const [paid, unpaid, fill] = DOORS.slice(-3);
  for (const nonce of [undefined, "", "05", "-1", "1.5", "0x5", "1e3", "5 6", 5, "1".repeat(20)])
    malformed.push([fill, fill.params, { ...fill.body, nonce }]);
  for (const transaction of [undefined, "", "0xabc", `${TRANSACTION} ${TRANSACTION}`, 42])
    malformed.push([paid, paid.params, { ...paid.body, transaction }]);
  for (const checked_not_paid of [undefined, false, "true", 1])
    malformed.push([unpaid, unpaid.params, { ...unpaid.body, checked_not_paid }]);
  for (const not_paid_by of [TRANSACTION, [42], [TRANSACTION, "0xabc"], null])
    malformed.push([unpaid, unpaid.params, { ...unpaid.body, not_paid_by }]);

  for (const [door, params, body] of malformed) {
    const h = doors();
    const reply = await h.call(door.route, { adminUser: session(["*"]), params, body });
    assert.equal(reply.status, 400, `${door.route} ${JSON.stringify([params, body])}`);
    assert.equal(typeof (reply.body as { error?: unknown }).error, "string");
    assert.deepEqual(h.order, []);
  }
});

test("who held sends is an email: payout readers see the hold, audit readers alone see who", async () => {
  const hold = {
    held: true,
    reason: "Backup",
    by: "ops@example.com",
    at: "2026-12-03T10:00:00Z",
    queued: 2,
    signing: 0,
  };
  const read = async (permissions: string[]) => {
    const h = doors(hold);
    const reply = await h.call("GET /payout-sends", { adminUser: session(permissions) });
    return { reply, h };
  };
  const refused = await read([HOLD_SENDS_DOOR, "audit_events:list"]);
  assert.equal(refused.reply.status, 403);
  assert.deepEqual(refused.h.order, []);

  const reader = await read(["withdrawals:list"]);
  assert.equal(reader.reply.status, 200);
  assert.deepEqual(reader.reply.body, { ...hold, by: null });
  assert.deepEqual(reader.h.order, ["backend"], "a read writes no audit row");
  assert.equal(reader.h.fetched[0].path, "/api/v1/admin/payout-sends");
  assert.equal(reader.h.fetched[0].method, "GET");

  assert.deepEqual((await read(["withdrawals:list", "audit_events:list"])).reply.body, hold);
  assert.deepEqual((await read(["*"])).reply.body, hold);
});

test("every refusal the backend names reads as what to do next; anything else as the backend said it", async () => {
  assert.equal(DOOR_REFUSAL_CODES.length, 16);
  for (const code of DOOR_REFUSAL_CODES) {
    assert.match(doorRefusal(409, { error: { code, message: "raw" } }), /^Nothing changed: /, code);
  }
  assert.match(
    doorRefusal(409, { error: { code: "earlier_payout_may_land", message: "raw" } }),
    /an earlier payout .* may still arrive.* goes out by itself, or fails if its attempts are spent/,
  );
  assert.equal(doorRefusal(409, { error: { code: "constructor", message: "raw" } }), "raw (constructor)");
  assert.equal(doorRefusal(400, { error: "A reason is required" }), "A reason is required");

  const refusal = {
    error: { code: "network_not_halted", message: "the network's scanner is not halted" },
    request_id: "r1",
  };
  const reply = await doors(refusal, 409).call(DOORS[0].route, pressing(DOORS[0], [CLEAR_HALT_DOOR]));
  assert.equal(reply.status, 409);
  assert.deepEqual(
    reply.body,
    { error: refusal.error },
    "the console answers the code and words, never the request id",
  );
});
