import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  ADDRESSES_UNRESOLVED,
  ADDRESS_ANNOTATIONS,
  addressIdentity,
  counterpartyField,
  foreignKeyOf,
  shortAddress,
} from "./addressDisplay.js";

const TRON = "TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o";

test("an address is shortened at both ends", () => {
  assert.equal(shortAddress(TRON), "TEYN11…mq9o");
  assert.ok(shortAddress(TRON).startsWith(TRON.slice(0, 6)));
  assert.ok(shortAddress(TRON).endsWith(TRON.slice(-4)));
});

test("a value short enough to show whole keeps its characters", () => {
  for (const value of ["", "T", "TEYN11aTrR9"]) {
    assert.equal(shortAddress(value), value);
  }
  assert.equal(shortAddress(null), "");
  assert.equal(shortAddress(undefined), "");
  assert.equal(shortAddress(12345), "");
});

test("an annotated address is ours and links to its wallet", () => {
  const identity = addressIdentity(
    { sender_address: TRON, [ADDRESS_ANNOTATIONS.sender_address]: "w-1" },
    "sender_address",
  );
  assert.equal(identity.kind, "ours");
  assert.equal(identity.walletId, "w-1");
  assert.equal(identity.full, TRON);
  assert.equal(identity.short, "TEYN11…mq9o");
});

test("an address the hook did not claim is external, and carries no link", () => {
  const identity = addressIdentity(
    { recipient_address: TRON, [ADDRESS_ANNOTATIONS.recipient_address]: null },
    "recipient_address",
  );
  assert.equal(identity.kind, "external");
  assert.equal(identity.walletId, null);
});

test("an unresolved lookup is neither ours nor external", () => {
  const identity = addressIdentity(
    { sender_address: TRON, [ADDRESSES_UNRESOLVED]: true },
    "sender_address",
  );
  assert.equal(identity.kind, "unknown");
  assert.equal(identity.walletId, null);
  // Unresolved wins even over an annotation that happens to be present.
  assert.equal(
    addressIdentity(
      { sender_address: TRON, [ADDRESS_ANNOTATIONS.sender_address]: "w-1", [ADDRESSES_UNRESOLVED]: true },
      "sender_address",
    ).kind,
    "unknown",
  );
});

test("a missing address is unknown rather than an empty external row", () => {
  for (const record of [{}, { sender_address: "" }, { sender_address: null }, null, undefined]) {
    const identity = addressIdentity(record as Record<string, unknown>, "sender_address");
    assert.equal(identity.kind, "unknown");
    assert.equal(identity.short, "");
    assert.equal(identity.walletId, null);
  }
});

test("a column with no annotation key cannot be claimed as ours", () => {
  const identity = addressIdentity({ some_other_address: TRON, _sender_wallet_id: "w-1" }, "some_other_address");
  assert.equal(identity.kind, "external");
  assert.equal(identity.walletId, null);
});

test("a foreign-resource column yields its primary key in either shape", () => {
  assert.equal(foreignKeyOf({ blockchain_id: "bc-1" }, "blockchain_id"), "bc-1");
  assert.equal(
    foreignKeyOf({ blockchain_id: { label: "🔗 Tron (NILE)", pk: "bc-1" } }, "blockchain_id"),
    "bc-1",
  );
});

test("a foreign key that is absent or malformed is null, never a label", () => {
  for (const record of [
    {},
    { blockchain_id: null },
    { blockchain_id: "" },
    { blockchain_id: {} },
    { blockchain_id: { label: "🔗 Tron (NILE)" } },
    { blockchain_id: { label: "x", pk: "" } },
    { blockchain_id: { pk: 7 } },
    { blockchain_id: 7 },
    null,
    undefined,
  ]) {
    assert.equal(foreignKeyOf(record as Record<string, unknown>, "blockchain_id"), null, JSON.stringify(record));
  }
});

test("a reverted or zero movement names no counterparty, so a token contract never reads as its recipient", () => {
  const erc20 = { sender_address: "0xdepositor", recipient_address: "0xtokencontract" };
  assert.equal(counterpartyField({ ...erc20, state: "reverted", wallet_amount: "0" }), null);
  assert.equal(counterpartyField({ ...erc20, state: "reverted", wallet_amount: "10" }), null);
  assert.equal(counterpartyField({ ...erc20, state: "confirmed", wallet_amount: "0.000" }), null);
  assert.equal(counterpartyField({ ...erc20, state: "confirmed", wallet_amount: null }), null);
  assert.equal(counterpartyField({ ...erc20, state: "confirmed", wallet_amount: "10" }), "sender_address");
  assert.equal(counterpartyField({ ...erc20, state: "detected", wallet_amount: "-10" }), "recipient_address");
  const cell = readFileSync(new URL("./TransactionCounterparty.vue", import.meta.url), "utf8");
  assert.match(cell, /const field = computed\(\(\) => counterpartyField\(props\.record\)\);/);
  assert.match(cell, /<span v-if="!field" [^>]*>—<\/span>\s*<template v-else>\s*<span [^>]*>\{\{ credit \? 'from' : 'to' \}\}<\/span>/);
  assert.doesNotMatch(cell, /isPositiveExactDecimal/, "the cell decides direction itself");
});
