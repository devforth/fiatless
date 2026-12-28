import assert from "node:assert/strict";
import test from "node:test";

import {
  intervalText,
  notRunningText,
  sweepMark,
  sweepNow,
  sweepNowText,
  sweepWhat,
  SweepRefusedError,
  type SweepRow,
} from "./sweeps.js";

const answer = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

test("a sweep refusal is the backend's envelope: its code is the reason, its message the words", async (t) => {
  let next = answer(200, {});
  const asked: { url: string; init?: RequestInit }[] = [];
  t.mock.method(globalThis, "fetch", async (url: string, init?: RequestInit) => {
    asked.push({ url, init });
    return next;
  });
  const sweep = (reply: Response) => {
    next = reply;
    return sweepNow("n1");
  };
  const refused = await sweep(
    answer(409, {
      error: { code: "lane_disabled", message: "No sweep lane runs for this network." },
      request_id: "r1",
    }),
  ).then(
    () => null,
    (error: unknown) => error,
  );
  assert.ok(refused instanceof SweepRefusedError, String(refused));
  assert.equal(refused.reason, "lane_disabled");
  assert.equal(refused.message, "No sweep lane runs for this network.");
  assert.equal(asked[0].url, "/admin/api/sweeps/sessions");
  assert.equal(asked[0].init?.body, JSON.stringify({ network_id: "n1" }));

  // Any other refusal shows the backend's words with its code, or the console's own sentence; never [object Object].
  await assert.rejects(
    sweep(answer(400, { error: { code: "invalid_request", message: "invalid network id" }, request_id: "r1" })),
    { message: "invalid network id (invalid_request)" },
  );
  await assert.rejects(sweep(answer(403, { error: "Your role does not hold custom:sweeps.run" })), {
    message: "Your role does not hold custom:sweeps.run",
  });
  await assert.rejects(sweep(new Response("bad gateway", { status: 502 })), {
    message: "The request failed with status 502",
  });
  assert.deepEqual(await sweep(answer(200, { sessions: [] })), { sessions: [] });
});

// A lane left out for a reason names it in a few words; with none, the deployment runs no lane.
test("a lane left out says why in a few words", () => {
  assert.equal(
    notRunningText("no wallet-history lane is composed: every deposit wallet stays pending"),
    "Not running: no wallet-history lane is composed",
  );
  assert.equal(notRunningText(null), "Not running in this deployment");
  assert.equal(notRunningText(""), "Not running in this deployment");
});

// The pace in the fewest words, none set reading as no interval.
test("auto sweep's interval reads in plain units", () => {
  assert.equal(intervalText(null), "No interval");
  assert.equal(intervalText(0), "No interval");
  assert.equal(intervalText(1), "Every minute");
  assert.equal(intervalText(45), "Every 45 minutes");
  assert.equal(intervalText(60), "Every hour");
  assert.equal(intervalText(180), "Every 3 hours");
  assert.equal(intervalText(1440), "Every day");
  assert.equal(intervalText(10080), "Every 7 days");
});

const row = (overrides: Partial<SweepRow>): SweepRow => ({
  id: "s1",
  network_id: "n1",
  kind: "sweep",
  asset_id: "usdt",
  asset_key: "erc20:0xdac1",
  symbol: "USDT",
  amount: "12.5",
  fee: null,
  status: "queued",
  sent: false,
  failure_code: null,
  waiting_code: null,
  after_withdrawal_id: null,
  created_at: "2026-12-01T08:00:00Z",
  completed_at: null,
  ...overrides,
});
const mark = (overrides: Partial<SweepRow>) => {
  const { word, tone, icon, reason } = sweepMark(row(overrides));
  return [word, tone, icon, reason];
};

// Each sweep's status in words, styled as a payout's; never a planner's pass state.
test("a sweep reads Sweeping, Waiting for gas, Waiting with why, Done, Failed, or Cancelled when nothing left", () => {
  for (const status of ["queued", "signing", "broadcast", "confirming"]) {
    assert.deepEqual(
      mark({ status, sent: status !== "queued" && status !== "signing" }),
      ["Sweeping", "ok", "clock", ""],
      status,
    );
  }
  assert.deepEqual(mark({ waiting_code: "gas_top_up" }), ["Waiting for gas", "ok", "clock", ""]);
  assert.deepEqual(mark({ waiting_code: "treasury_requires_destination_tag" }), [
    "Waiting",
    "warn",
    "warning",
    "The treasury requires a destination tag",
  ]);
  // A code nobody has worded yet still says something, as words; an Object key is no wording.
  assert.deepEqual(mark({ waiting_code: "node_lagging_behind" }), [
    "Waiting",
    "warn",
    "warning",
    "Node lagging behind",
  ]);
  assert.deepEqual(mark({ waiting_code: "constructor" }), ["Waiting", "warn", "warning", "Constructor"]);
  assert.deepEqual(mark({ status: "confirmed", sent: true }), ["Done", "good", "check", ""]);
  assert.deepEqual(mark({ status: "failed", failure_code: "protocol_execution_failed", sent: true }), [
    "Failed",
    "bad",
    "cross",
    "Protocol execution failed",
  ]);
  assert.deepEqual(mark({ status: "failed", failure_code: "sweep_stale" }), [
    "Cancelled",
    "ok",
    "failed",
    "Its balance or fee moved; it is planned again",
  ]);
  assert.deepEqual(mark({ status: "failed", failure_code: "deposit_key_mismatch" }), [
    "Cancelled",
    "ok",
    "failed",
    "Its key derives another address",
  ]);
  // The wait words a queued row alone: a failed one names its failure.
  assert.deepEqual(mark({ status: "failed", failure_code: "gas_top_up_failed", waiting_code: "gas_top_up" }), [
    "Cancelled",
    "ok",
    "failed",
    "Its gas top-up failed",
  ]);
  // A top-up that found its gas at the deposit, and a Bitcoin run retired over dust, ended unsent.
  assert.deepEqual(mark({ kind: "gas_top_up", status: "failed", failure_code: "gas_already_there" }), [
    "Cancelled",
    "ok",
    "failed",
    "Gas was already there",
  ]);
  assert.deepEqual(mark({ kind: "consolidation", status: "failed", failure_code: "below_sweep_minimum" }), [
    "Cancelled",
    "ok",
    "failed",
    "Below the minimum",
  ]);
});

test("a gas top-up names the sweep it pays for, when the page holds that sweep", () => {
  const topUp = row({ id: "t1", kind: "gas_top_up", symbol: "TRX", asset_key: "native" });
  const sweep = row({ id: "s1", after_withdrawal_id: "t1" });
  assert.equal(sweepWhat(topUp, [sweep, topUp]), "Gas for USDT sweep");
  assert.equal(sweepWhat(topUp, [topUp]), "Gas top-up");
  assert.equal(sweepWhat(sweep, [sweep, topUp]), "USDT");
  assert.equal(sweepWhat(row({ kind: "consolidation", symbol: "BTC" }), []), "BTC");
  // Its money goes to a stranger's address, so it never reads as a sweep to one.
  const held = row({ kind: "held_payment", after_withdrawal_id: "t1" });
  assert.equal(sweepWhat(held, []), "Held payment sent to an address");
  assert.equal(sweepWhat(topUp, [held, topUp]), "Gas for USDT held payment");
  assert.deepEqual(mark({ kind: "held_payment", status: "broadcast", sent: true }), ["Sending", "ok", "clock", ""]);
  assert.equal(sweepWhat(row({ symbol: "", asset_key: "spl:mint" }), []), "spl:mint");
});

test("Sweep now says what it queued and, most first, why the rest waits", () => {
  const answer = (queued: number, reasons: { reason: string; count: number }[]) =>
    sweepNowText({ network_id: "n1", queued: Array.from({ length: queued }, (_, index) => "q" + index), reasons });
  assert.deepEqual(
    answer(2, [
      { reason: "below_minimum", count: 3 },
      { reason: "payment_waits", count: 2 },
      { reason: "used_before_fiatless", count: 1 },
    ]),
    {
      started: "Queued 2 transfers.",
      reasons: "Not swept: 3 below the minimum · 2 waiting for the shop's answer · 1 used before Fiatless",
    },
  );
  assert.deepEqual(answer(1, []), { started: "Queued 1 transfer.", reasons: "" });
  assert.deepEqual(answer(0, [{ reason: "in_flight", count: 4 }]), {
    started: "Nothing to sweep now.",
    reasons: "Not swept: 4 already sweeping",
  });
  assert.deepEqual(
    answer(0, [
      { reason: "fee_payer_short", count: 1 },
      { reason: "toString", count: 1 },
    ]),
    { started: "Nothing to sweep now.", reasons: "Not swept: 1 waiting for the treasury's SOL · 1 tostring" },
  );
});
