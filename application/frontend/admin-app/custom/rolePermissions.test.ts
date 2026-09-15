import test from "node:test";
import assert from "node:assert/strict";

import {
  WILDCARD,
  adoptionOf,
  emissionFor,
  keysFrom,
  selectionFrom,
  signatureOf,
} from "./rolePermissions.js";

const CATALOG = ["chains:list", "chains:show", "wallets:list", "field:wallets.address"];

test("a stored value becomes keys in any spelling the connector returns", () => {
  assert.deepEqual(keysFrom(["a", "b"]), ["a", "b"]);
  assert.deepEqual(keysFrom('["a","b"]'), ["a", "b"]);
  assert.deepEqual(keysFrom(["a", 1, "", null, "b"]), ["a", "b"]);
  for (const nothing of [undefined, null, "", "not json", {}, 7, '{"a":1}']) {
    assert.deepEqual(keysFrom(nothing), [], JSON.stringify(nothing));
  }
});

test("the wildcard ticks the whole catalog and an unknown key ticks nothing", () => {
  assert.deepEqual([...selectionFrom([WILDCARD], CATALOG)].sort(), [...CATALOG].sort());
  assert.deepEqual([...selectionFrom(["chains:list"], CATALOG)], ["chains:list"]);
  // A key the catalog no longer contains is dropped: it grants nothing, and
  // carrying it back would make the form permanently unsaveable, because the
  // resource refuses an unknown key on write.
  assert.deepEqual([...selectionFrom(["chains:list", "treasury:drain"], CATALOG)], ["chains:list"]);
  assert.deepEqual([...selectionFrom([], CATALOG)], []);
});

/**
 * THE LOOP TEST. This editor emits its value and reads the same value back
 * through `record`, so one careless re-emit freezes the tab -- which is exactly
 * what the wildcard role's edit page did before these two functions returned
 * null instead of always answering.
 *
 * The cycle is driven here explicitly: emit, feed the emission back in as an
 * incoming value, and assert the second lap produces nothing.
 */
test("an emission fed back as an incoming value stops the cycle", () => {
  let echo: string | null = null;

  // Lap 1: a wildcard role arrives from the database.
  const first = adoptionOf([WILDCARD], echo, CATALOG);
  assert.ok(first, "the stored wildcard was not adopted");
  assert.equal(first.wildcard, true);
  assert.equal(first.selected.size, CATALOG.length);

  // The expansion is emitted, because the backend refuses to store `*`.
  const emission = emissionFor(first.selected, echo);
  assert.ok(emission, "the wildcard expansion was not emitted");
  assert.deepEqual(emission.keys, [...CATALOG].sort());
  echo = emission.echo;

  // Lap 2: that same value comes back through the record. Neither half may act
  // on it. Before the fix, `adoptionOf` returned null here but the caller
  // re-emitted anyway because `wildcard` was still true -- so both answers are
  // asserted, not just the first.
  assert.equal(adoptionOf(emission.keys, echo, CATALOG), null, "our own echo was adopted");
  assert.equal(emissionFor(first.selected, echo), null, "an unchanged selection was re-emitted");

  // And the same value in the other spelling is still recognised as the echo.
  assert.equal(adoptionOf(JSON.stringify(emission.keys), echo, CATALOG), null);
});

test("a real change still gets through, in both directions", () => {
  let echo: string | null = signatureOf(["chains:list"]);

  // The human unticks one box.
  const emission = emissionFor(new Set<string>(), echo);
  assert.ok(emission, "clearing the last permission was swallowed");
  assert.deepEqual(emission.keys, []);
  echo = emission.echo;
  // ...and clearing an already-empty selection is silence again.
  assert.equal(emissionFor(new Set<string>(), echo), null);

  // An outside change -- another tab saved the role, or the record loaded late.
  const adoption = adoptionOf(["wallets:list"], echo, CATALOG);
  assert.ok(adoption, "an outside change was mistaken for an echo");
  assert.deepEqual([...adoption.selected], ["wallets:list"]);
  assert.equal(adoption.wildcard, false);
  assert.deepEqual(adoption.strays, []);
});

test("the record loading late is an adoption, not an echo", () => {
  // The edit page mounts with no record, so the first value seen is undefined
  // and nothing has been emitted yet. A snapshot taken then must not become the
  // role's new grants when the real row arrives.
  let echo: string | null = null;
  const empty = adoptionOf(undefined, echo, CATALOG);
  assert.ok(empty);
  assert.equal(empty.selected.size, 0);

  // Nothing was emitted for it, so echo stays null...
  assert.equal(emissionFor(empty.selected, echo)?.keys.length, 0);
  // ...and the row that arrives afterwards is adopted in full.
  const late = adoptionOf(["chains:list", "chains:show"], echo, CATALOG);
  assert.ok(late, "the late-arriving record was ignored");
  assert.equal(late.selected.size, 2);
});

test("keys the catalog lost are named rather than silently carried", () => {
  const adoption = adoptionOf(["chains:list", "gone:list", "also_gone:show"], null, CATALOG);
  assert.ok(adoption);
  assert.deepEqual(adoption.strays.sort(), ["also_gone:show", "gone:list"]);
  assert.deepEqual([...adoption.selected], ["chains:list"]);
  // A wildcard role has no strays by construction: it holds everything.
  assert.deepEqual(adoptionOf([WILDCARD], null, CATALOG)?.strays, []);
});

test("the signature is order-independent, so a reordered array is the same value", () => {
  assert.equal(signatureOf(["b", "a"]), signatureOf(["a", "b"]));
  const echo = signatureOf(["a", "b"]);
  assert.equal(adoptionOf(["b", "a"], echo, ["a", "b"]), null);
});
