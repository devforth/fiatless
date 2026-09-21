import assert from "node:assert/strict";
import test from "node:test";
import { auditDay, auditFilters, auditSentence } from "./auditEvents.js";

test("audit filters search the full log, escape literal search and include the full final day", () => {
  const filters = auditFilters({ find: "50%_", who: "automation", what: "payouts", from: "2026-09-14", to: "2026-09-16" });
  assert.equal(filters[0].subFilters?.[0].value, "%50\\%\\_%");
  assert.equal(filters[1].operator, "nin");
  assert.ok(filters[2].subFilters?.some(filter => filter.value === "admin_console.withdrawals.%"));
  assert.equal(filters[4].value, new Date("2026-09-17T00:00:00").toISOString());
  assert.equal(filters[4].operator, "lt");
});

test("audit sentences preserve unknown actions and only state the recorded action", () => {
  assert.equal(auditSentence({ actor_type: "admin_user", action: "withdrawal.submit" }), "An operator submitted a payout.");
  assert.equal(auditSentence({ actor_type: "worker", action: "future.action" }), "A worker recorded “future.action”.");
  assert.equal(auditDay("2026-09-16T12:00:00", new Date("2026-09-17T12:00:00")), "Yesterday — 16 Sept 2026");
  assert.equal(auditDay(null), "Date unavailable");
});
