import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import { HELD_REASON_CODES, heldRow, type HeldPayment } from "./heldPayments.js";

const PAYMENT: HeldPayment = {
  id: "5b0f6c1e-7a52-4f0b-9c3d-2e8a41d7f690",
  status: "waiting",
  reason: null,
  restored: false,
  amount: "5",
  symbol: "USDT",
  native: false,
  customer: "8842",
  network: "Tron",
  network_kind: "MAINNET",
  chain: "tron",
  at: "2026-12-28T10:00:00Z",
  confirmed: true,
  tx_hash: "ab".repeat(32),
  tx_url: null,
  destination: null,
};
const NOW = Date.parse("2026-12-28T12:00:00Z");

test("every reason the merchant is told has words here too", () => {
  const page = readFileSync(new URL("../../../docs-site/held-payments.md", import.meta.url), "utf8");
  const table = page.slice(page.indexOf("| `reason` |"), page.indexOf("| Any other |"));
  const told = [...table.matchAll(/`([a-z_]+)`/g)].map((match) => match[1]).filter((code) => code !== "reason");
  assert.ok(told.length >= 10, String(told.length));
  assert.deepEqual(
    told.filter((code) => !HELD_REASON_CODES.includes(code)),
    [],
  );
});

test("a held payment is answerable only while it waits and its transaction is confirmed", () => {
  const row = (fields: Partial<HeldPayment>) => heldRow({ ...PAYMENT, ...fields }, NOW);
  assert.deepEqual([row({}).word, row({}).why, row({}).answerable], ["Waiting", "", true]);
  assert.equal(row({ reason: "token_refused" }).why, "The token refused it");
  assert.equal(
    row({ status: "needs_approval", reason: "over the limit for one payout" }).why,
    "over the limit for one payout",
  );
  const destination = { address: "TPyNPixJNqQ5T2wtCvT7DE4D66JUrBn2Ew", tag: null };
  assert.equal(row({ status: "returned", destination }).why, "To TPyNPi…n2Ew");
  assert.equal(row({ confirmed: false }).answerable, false);
  assert.equal(row({ confirmed: false }).why, "Off the chain for now");
  for (const status of ["sending", "returned", "released"]) assert.equal(row({ status }).answerable, false, status);
});
