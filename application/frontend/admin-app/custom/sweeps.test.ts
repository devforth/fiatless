import assert from "node:assert/strict";
import test from "node:test";

import { answerOf, intervalText, SweepRefusedError } from "./sweeps.js";

const answer = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

test("a sweep refusal is the backend's envelope: its code is the reason, its message the words", async () => {
  const refused = await answerOf(answer(409, { error: { code: "lane_disabled", message: "No sweep lane runs for this network." }, request_id: "r1" }))
    .then(() => null, (error: unknown) => error);
  assert.ok(refused instanceof SweepRefusedError, String(refused));
  assert.equal(refused.reason, "lane_disabled");
  assert.equal(refused.message, "No sweep lane runs for this network.");

  // Any other refusal shows the backend's words with its code, or the console's own sentence; never [object Object].
  await assert.rejects(answerOf(answer(400, { error: { code: "invalid_request", message: "invalid network id" }, request_id: "r1" })),
    { message: "invalid network id (invalid_request)" });
  await assert.rejects(answerOf(answer(403, { error: "Your role does not hold custom:sweeps.run" })),
    { message: "Your role does not hold custom:sweeps.run" });
  await assert.rejects(answerOf(new Response("bad gateway", { status: 502 })), { message: "The request failed with status 502" });
  assert.deepEqual(await answerOf(answer(200, { sessions: [] })), { sessions: [] });
});

// SWEEP-INTERVAL: the pace in the fewest words, none set reading as no interval.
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
