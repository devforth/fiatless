import assert from "node:assert/strict";
import test from "node:test";
import { ACCOUNT_LIMIT, ADDRESS_LIMIT, FAMILIAR_FOR, LoginLimit, MAX_KEYS, tooManyFailures } from "./loginLimit.js";

const MINUTE = 60_000;

function limitAt(start = Date.parse("2026-12-01T00:00:00Z")) {
  const clock = { now: start };
  const limit = new LoginLimit(() => clock.now);
  // One request object per try, as AdminForth makes one per sign-in.
  const fail = (account: string, address: string | null) => {
    const request = {};
    const wait = limit.attempt(account, address, request);
    return { wait, held: wait === 0 ? limit.failed(request) : null };
  };
  const pass = (account: string, address: string | null) => {
    const request = {};
    const wait = limit.attempt(account, address, request);
    if (wait === 0) limit.succeeded(request);
    return wait;
  };
  return { clock, limit, fail, pass };
}

test("the rules are the ones the docs give", () => {
  assert.deepEqual(ADDRESS_LIMIT, { free: 5, firstWait: 15 * MINUTE, maxWait: 15 * MINUTE, forget: 15 * MINUTE });
  assert.deepEqual(ACCOUNT_LIMIT, { free: 10, firstWait: 1_000, maxWait: 15 * MINUTE, forget: 24 * 60 * MINUTE });
  assert.equal(FAMILIAR_FOR, 30 * 24 * 60 * MINUTE);
});

test("an address that fails five times at an account waits 15 minutes; other addresses and accounts do not", () => {
  const { clock, fail, pass } = limitAt();
  for (let failure = 1; failure <= 4; failure += 1) {
    assert.deepEqual(fail("owner@example.com", "198.51.100.7"), { wait: 0, held: null }, `failure ${failure} was held`);
  }
  const fifth = fail("owner@example.com", "198.51.100.7");
  assert.equal(fifth.wait, 0);
  assert.deepEqual(fifth.held, { address: "198.51.100.7", addressFailures: 5, accountFailures: 5, waitMs: 15 * MINUTE });

  assert.equal(pass("owner@example.com", "198.51.100.7"), 15 * MINUTE, "a sixth try from that address went through");
  assert.equal(pass("owner@example.com", "203.0.113.9"), 0, "another address was held by this one's failures");
  assert.equal(pass("other@example.com", "198.51.100.7"), 0, "another account was held from this address");

  clock.now += 15 * MINUTE - 1;
  assert.equal(pass("owner@example.com", "198.51.100.7"), 1);
  clock.now += 1;
  assert.equal(pass("owner@example.com", "198.51.100.7"), 0, "the wait outlasted 15 minutes");
});

test("a correct password clears its address, so the owner's own typos never pile up", () => {
  const { fail, pass } = limitAt();
  for (let failure = 1; failure <= 4; failure += 1) fail("owner@example.com", "198.51.100.7");
  assert.equal(pass("owner@example.com", "198.51.100.7"), 0);
  for (let failure = 1; failure <= 4; failure += 1) {
    assert.deepEqual(fail("owner@example.com", "198.51.100.7"), { wait: 0, held: null }, `failure ${failure} after a sign-in was held`);
  }
});

test("after ten failures from anywhere, an unfamiliar address waits 1 s, doubling to 15 minutes, and never for good", () => {
  const { clock, fail, pass } = limitAt();
  for (let failure = 1; failure <= 9; failure += 1) {
    assert.deepEqual(fail("owner@example.com", `192.0.2.${failure}`), { wait: 0, held: null }, `failure ${failure} was held`);
  }
  assert.deepEqual(fail("owner@example.com", "192.0.2.10").held, { address: "192.0.2.10", addressFailures: 1, accountFailures: 10, waitMs: 1_000 });

  const waits: number[] = [];
  for (let address = 11; address <= 26; address += 1) {
    const wait = pass("owner@example.com", `192.0.2.${address}`);
    assert.ok(wait > 0, `try ${address} was not held`);
    // A try refused while held does not count, so waiting the time out always lets the next one through.
    assert.equal(pass("owner@example.com", `192.0.2.${address}`), wait, "a held try lengthened the wait");
    waits.push(wait);
    clock.now += wait;
    assert.equal(fail("owner@example.com", `192.0.2.${address}`).wait, 0, `the wait before try ${address} never ended`);
  }
  assert.deepEqual(waits.slice(0, 11), [1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 900].map((seconds) => seconds * 1_000));
  assert.deepEqual(new Set(waits.slice(10)), new Set([15 * MINUTE]), "the wait grew past 15 minutes");
});

test("ten failures land at once: the eleventh parallel try is held before any password is checked", () => {
  const { limit } = limitAt();
  const waits = Array.from({ length: 12 }, (_, index) => limit.attempt("owner@example.com", `192.0.2.${index}`, {}));
  assert.deepEqual(waits.slice(0, 10), Array(10).fill(0));
  assert.deepEqual(waits.slice(10), [1_000, 1_000]);
});

test("an address the owner signed in from passes at once while an attacker's failures hold the account", () => {
  const { clock, fail, pass } = limitAt();
  assert.equal(pass("owner@example.com", "198.51.100.7"), 0);
  for (let failure = 1; failure <= 30; failure += 1) {
    clock.now += 15 * MINUTE;
    fail("owner@example.com", `192.0.2.${failure}`);
  }
  assert.equal(pass("owner@example.com", "203.0.113.50"), 15 * MINUTE, "an unfamiliar address was not held");
  assert.equal(pass("owner@example.com", "198.51.100.7"), 0, "the owner's usual address was held by failures from elsewhere");

  // The exemption is that address's alone, and its own limit still holds.
  for (let failure = 1; failure <= 5; failure += 1) fail("owner@example.com", "198.51.100.7");
  assert.equal(pass("owner@example.com", "198.51.100.7"), 15 * MINUTE, "the usual address escaped its own limit");
  assert.equal(pass("other@example.com", "198.51.100.7"), 0, "familiarity crossed to another account");
});

test("with no client address nothing becomes familiar", () => {
  const { fail, pass } = limitAt();
  assert.equal(pass("owner@example.com", null), 0);
  for (let failure = 1; failure <= 10; failure += 1) fail("owner@example.com", `192.0.2.${failure}`);
  assert.equal(pass("owner@example.com", null), 1_000);
});

test("an account's failures are forgotten after a quiet day, an address's familiarity after 30 days", () => {
  const { clock, fail, pass } = limitAt();
  assert.equal(pass("owner@example.com", "198.51.100.7"), 0);
  for (let failure = 1; failure <= 10; failure += 1) fail("owner@example.com", `192.0.2.${failure}`);
  clock.now += 24 * 60 * MINUTE - 1;
  assert.equal(fail("owner@example.com", "192.0.2.201").held?.accountFailures, 11, "the count was forgotten within a day");
  clock.now += 24 * 60 * MINUTE;
  assert.equal(fail("owner@example.com", "192.0.2.202").held, null, "the count outlasted a quiet day");

  clock.now = Date.parse("2026-12-01T00:00:00Z") + FAMILIAR_FOR - 1;
  for (let failure = 1; failure <= 10; failure += 1) fail("owner@example.com", `192.0.2.${failure}`);
  assert.equal(pass("owner@example.com", "198.51.100.7"), 0, "familiarity ended within 30 days");
  clock.now += FAMILIAR_FOR;
  for (let failure = 1; failure <= 10; failure += 1) fail("owner@example.com", `192.0.2.${failure}`);
  assert.ok(pass("owner@example.com", "198.51.100.7") > 0, "familiarity outlasted 30 days");
});

test("only a counted try is given back or reported: a held one, or a sign-in the limit never saw, changes nothing", () => {
  const { limit, fail } = limitAt();
  for (let failure = 1; failure <= 10; failure += 1) fail("owner@example.com", `192.0.2.${failure}`);
  const held = {};
  assert.ok(limit.attempt("owner@example.com", "192.0.2.99", held) > 0);
  assert.equal(limit.failed(held), null, "a held try was reported as a failure");
  // A passkey sign-in runs the confirmation hooks without a password try.
  limit.succeeded({});
  limit.succeeded(held);
  assert.ok(limit.attempt("owner@example.com", "192.0.2.99", {}) > 0, "an uncounted success gave a try back");
});

test("memory stays bounded: past MAX_KEYS names, the oldest count goes first", () => {
  const { fail, pass } = limitAt();
  for (let failure = 1; failure <= 10; failure += 1) fail("owner@example.com", `192.0.2.${failure}`);
  for (let name = 1; name < MAX_KEYS; name += 1) fail(`guess-${name}@example.com`, null);
  assert.equal(pass("owner@example.com", "203.0.113.1"), 1_000, "a count went before the map was full");
  fail("guess-last@example.com", null);
  assert.equal(pass("owner@example.com", "203.0.113.2"), 0, "the map grew past MAX_KEYS");
});

test("the refusal says how long to wait, in seconds under a minute", () => {
  assert.equal(tooManyFailures(1), "Too many failed sign-ins. Try again in 1 s.");
  assert.equal(tooManyFailures(59_001), "Too many failed sign-ins. Try again in 60 s.");
  assert.equal(tooManyFailures(MINUTE), "Too many failed sign-ins. Try again in 1 min.");
  assert.equal(tooManyFailures(15 * MINUTE), "Too many failed sign-ins. Try again in 15 min.");
});
