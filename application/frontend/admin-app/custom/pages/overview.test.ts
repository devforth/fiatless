import { mountPage, settle } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

test("Home's approval line follows what needs a person, and only once Home has read it", async () => {
  const answer = globalThis.fetch;
  let release = () => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  globalThis.fetch = async (input, init) => {
    if (String(input).includes("/overview/attention")) await held;
    return answer(input, init);
  };
  try {
    const page = await mountPage("pages/Overview.vue", {
      keys: ["withdrawals:list", "custom:payout_limits.configure"],
      routes: {
        "GET /payout-approval": { body: { mode: "auto", rates_enabled: false } },
        "GET /overview/attention": { status: 500, body: { error: "down" } },
      },
    });
    const html = () => page.html();
    assert.doesNotMatch(html(), /Every payout waits for approval/, "the line showed before Home read what waits");

    release();
    await settle();
    assert.match(html(), /Could not read payouts\./);
    const line = html().indexOf("Every payout waits for approval: prices are off.");
    assert.ok(line > 0, "no approval line once Home has read");
    assert.ok(line > html().indexOf('id="home-attention"'), "the approval line comes before what needs a person");
  } finally {
    globalThis.fetch = answer;
  }
});
