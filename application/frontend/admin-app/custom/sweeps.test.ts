import assert from "node:assert/strict";
import test from "node:test";

import { answerOf, SweepRefusedError } from "./sweeps.js";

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
