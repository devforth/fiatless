import assert from "node:assert/strict";
import test from "node:test";

import {
  APPROVAL_MODES,
  approvalHomeLine,
  approvalSettingsDecision,
  approvalSettingsOf,
  limitError,
  limitsText,
  parseApprovalSettings,
  parsePayoutDecision,
  payoutDecisionRefusal,
  toApprovalSettingsRequest,
  toPayoutDecisionRequest,
  type ApprovalSettings,
} from "./payoutApproval.js";

const ID = "6c1f9a52-3d4e-4f60-8a71-92b3c4d5e6f7";
const AUDIT = "0b8f7c0e-1f2a-4d3b-9c4d-5e6f7a8b9c0d";

const shipped: ApprovalSettings = {
  mode: "auto",
  destination_24h_usd: "5000",
  install_hour_usd: "10000",
  install_day_usd: "25000",
  install_hour_payouts: 60,
  install_day_payouts: 500,
  new_destinations_24h_usd: "1000",
  known_after_days: 3,
  defaults: true,
  rates_enabled: true,
  by: null,
  at: null,
};

const form = {
  mode: "auto",
  destination_24h_usd: "5000",
  install_hour_usd: "10000.5",
  install_day_usd: "25000",
  install_hour_payouts: 60,
  install_day_payouts: 500,
  new_destinations_24h_usd: "1000",
  known_after_days: 3,
  reason: " a new treasury policy ",
};

test("the settings the door sends are the backend's rules, and the audit row records every value it checks", () => {
  const parsed = parseApprovalSettings(form);
  assert.ok(parsed.ok, JSON.stringify(parsed));
  assert.deepEqual(approvalSettingsDecision(parsed.value), { ...form, reason: "a new treasury policy" });
  assert.deepEqual(toApprovalSettingsRequest(parsed.value, AUDIT), {
    ...form,
    reason: "a new treasury policy",
    console_audit_event_id: AUDIT,
  });
  for (const [what, change, error] of [
    ["an unknown mode", { mode: "sometimes" }, "Pick a mode"],
    ["a tenth of a cent", { install_hour_usd: "1.001" }, "USD an hour: Dollars above 0, with cents at most"],
    ["zero dollars", { install_day_usd: "0" }, "USD in 24 hours: Dollars above 0, with cents at most"],
    [
      "10^15 dollars",
      { destination_24h_usd: "1000000000000000" },
      "USD to one address in 24 hours: Dollars above 0, with cents at most",
    ],
    ["no payouts", { install_hour_payouts: 0 }, "Payouts an hour: A whole number from 1"],
    ["a fraction of a payout", { install_day_payouts: 1.5 }, "Payouts in 24 hours: A whole number from 1"],
    [
      "no budget for new addresses",
      { new_destinations_24h_usd: "0" },
      "USD to new addresses in 24 hours: Dollars above 0, with cents at most",
    ],
    [
      "a year and a day",
      { known_after_days: 366 },
      "Days after a confirmed payout until an address is known: Days from 1 to 365",
    ],
    ["no reason", { reason: " " }, "A reason is required"],
  ] as const) {
    const refused = parseApprovalSettings({ ...form, ...change });
    assert.ok(!refused.ok && refused.error === error, `${what}: ${JSON.stringify(refused)}`);
  }
});

test("a limit field says what is wrong with it, and nothing for a right one", () => {
  assert.equal(limitError("usd", "25000.50"), "");
  assert.equal(limitError("usd", "-1"), "Dollars above 0, with cents at most");
  assert.equal(limitError("count", "60"), "");
  assert.equal(limitError("count", "1000000001"), "A whole number from 1");
  assert.equal(limitError("days", "3"), "");
  assert.equal(limitError("days", "0"), "Days from 1 to 365");
  assert.equal(limitError("days", "1000"), "Days from 1 to 365");
});

test("a decision names a payout and carries a reason; refusals read as what to do next", () => {
  const decided = parsePayoutDecision(ID.toUpperCase(), true, { reason: "finance checked" });
  assert.ok(decided.ok);
  assert.deepEqual(decided.value, { withdrawal_id: ID, approve: true, reason: "finance checked" });
  assert.deepEqual(toPayoutDecisionRequest(decided.value, AUDIT), {
    reason: "finance checked",
    console_audit_event_id: AUDIT,
  });
  assert.deepEqual(parsePayoutDecision("not-a-payout", false, { reason: "x" }), {
    ok: false,
    error: "A payout id is required",
  });
  assert.match(
    payoutDecisionRefusal(409, { error: { code: "payout_not_awaiting_approval", message: "m" } }),
    /no longer waits/,
  );
  assert.match(payoutDecisionRefusal(409, { error: { code: "recovery_open", message: "m" } }), /recovery is open/);
});

test("Home's quiet line names what holds payouts first, then unreviewed defaults, else nothing", () => {
  assert.equal(limitsText(shipped), "10,000 USD an hour, 25,000 USD in 24 hours, 5,000 USD to one address in 24 hours");
  assert.equal(
    approvalHomeLine(shipped),
    "Payout limits: defaults (Auto within limits; 10,000 USD an hour, 25,000 USD in 24 hours, 5,000 USD to one address in 24 hours).",
  );
  assert.equal(approvalHomeLine({ ...shipped, defaults: false }), "");
  assert.equal(
    approvalHomeLine({ ...shipped, defaults: false, rates_enabled: false }),
    "Prices are off: payouts wait for approval, except USDT and USDC.",
  );
  assert.equal(approvalHomeLine({ ...shipped, mode: "off", rates_enabled: false, defaults: false }), "");
  assert.equal(approvalHomeLine(null), "");
  assert.deepEqual(approvalSettingsOf({ ...shipped, unknown: 1 }), shipped);
  assert.equal(approvalSettingsOf({ mode: "sometimes" }), null);
  assert.deepEqual(APPROVAL_MODES.map((mode) => mode.value).sort(), ["auto", "manual", "off"]);
});
