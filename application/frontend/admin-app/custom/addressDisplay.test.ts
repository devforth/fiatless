import assert from "node:assert/strict";
import test from "node:test";

import {
  ADDRESSES_UNRESOLVED,
  ADDRESS_ANNOTATIONS,
  addressIdentity,
  foreignKeyOf,
  shortAddress,
} from "./addressDisplay.js";

const TRON = "TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o";

test("an address is shortened at both ends", () => {
  assert.equal(shortAddress(TRON), "TEYN11…mq9o");
  // Both ends, not a prefix: this deployment's own addresses share a derivation
  // prefix on several chains, so a leading run alone matches several of them.
  assert.ok(shortAddress(TRON).startsWith(TRON.slice(0, 6)));
  assert.ok(shortAddress(TRON).endsWith(TRON.slice(-4)));
});

test("a value short enough to show whole keeps its characters", () => {
  // An ellipsis that saves nothing costs a character and reads as truncation.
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
  // The failure that matters is calling one of our own wallets external: it
  // invites reading a sweep into the treasury as a payout to a stranger. When
  // the lookup could not run, the cell must say so instead of guessing.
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
  // Only the two counterparty columns are annotated. Any other column asking
  // this question gets "external", never a link built from a stray value.
  const identity = addressIdentity({ some_other_address: TRON, _sender_wallet_id: "w-1" }, "some_other_address");
  assert.equal(identity.kind, "external");
  assert.equal(identity.walletId, null);
});

test("a foreign-resource column yields its primary key in either shape", () => {
  // AdminForth rewrites such a column to { label, pk } before an
  // afterDatasourceResponse hook sees it. Reading it as a uuid returns
  // undefined and annotates nothing -- silently, which is how the chain logo
  // and the explorer link shipped empty once already.
  assert.equal(foreignKeyOf({ blockchain_id: "bc-1" }, "blockchain_id"), "bc-1");
  assert.equal(
    foreignKeyOf({ blockchain_id: { label: "🔗 Tron (NILE)", pk: "bc-1" } }, "blockchain_id"),
    "bc-1",
  );
});

test("a foreign key that is absent or malformed is null, never a label", () => {
  // Returning the label would look like a uuid to a Map lookup and miss every
  // time, which is the same silent nothing in a different costume.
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
