import test from "node:test";
import assert from "node:assert/strict";

import {
  LIVE_TOPICS,
  TABLE_TOPICS,
  TOPIC_DEBOUNCE_MS,
  TOPIC_KEYS,
  liveTopicOf,
  liveTopicPath,
  topicsForTable,
} from "./liveTopics.js";

test("every topic has a debounce and at least one key that opens it", () => {
  for (const topic of LIVE_TOPICS) {
    assert.ok(TOPIC_DEBOUNCE_MS[topic] > 0, topic);
    assert.ok(TOPIC_KEYS[topic].length > 0, topic);
  }
});

test("every notifying table moves at least one known topic, and every topic is moved by some table", () => {
  const moved = new Set<string>();
  for (const [table, topics] of Object.entries(TABLE_TOPICS)) {
    assert.ok(topics.length > 0, table);
    for (const topic of topics) {
      assert.ok((LIVE_TOPICS as readonly string[]).includes(topic), `${table} -> ${topic}`);
      moved.add(topic);
    }
  }
  assert.deepEqual([...moved].sort(), [...LIVE_TOPICS].sort());
});

test("a topic path round-trips, and anything else is not a live topic", () => {
  for (const topic of LIVE_TOPICS) assert.equal(liveTopicOf(liveTopicPath(topic)), topic);
  assert.equal(liveTopicOf("/live/"), null);
  assert.equal(liveTopicOf("/live/secrets"), null);
  assert.equal(liveTopicOf("/opentopic/payments"), null);
  assert.equal(liveTopicOf("payments"), null);
});

test("an unknown table, or an inherited property name, moves nothing", () => {
  assert.deepEqual(topicsForTable("withdrawals"), ["payouts", "balances"]);
  // A sweep or a gas top-up moves the sweep pages alone: a payout page never wakes for one (migration 183).
  assert.deepEqual(topicsForTable("internal_moves"), ["sweeps"]);
  // A network's auto sweep moves its page like its policies do.
  assert.deepEqual(topicsForTable("chain_sweep_switches"), ["sweeps"]);
  assert.deepEqual(topicsForTable("admin_users"), []);
  assert.deepEqual(topicsForTable("constructor"), []);
  assert.deepEqual(topicsForTable("toString"), []);
});
