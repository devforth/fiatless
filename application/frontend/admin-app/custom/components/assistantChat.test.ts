import { mountPage, settle } from "../standin/mount.js";
import { configured, hooks } from "../standin/dompurify.js";
import { rendered } from "../standin/chatSurface.js";

import assert from "node:assert/strict";
import test from "node:test";
import { CHART_LEFT_OUT, CHAT_MARKUP } from "../lib/assistantGate.js";

test("the chat loads only for a holder of the assistant door, and DOMPurify has the chat's profile before it renders", async () => {
  await mountPage("components/AssistantGate.vue", {
    keys: [],
    props: { meta: {}, adminUser: { permissions: ["withdrawals:list"] } },
  });
  await settle();
  assert.deepEqual([configured.length, rendered.length], [0, 0], "the chat loaded for a role without the door");

  const page = await mountPage("components/AssistantGate.vue", {
    keys: [],
    props: { meta: {}, adminUser: { permissions: ["custom:assistant.use"] } },
  });
  await settle();
  assert.ok(page.find('section[aria-label="Assistant"]').exists(), "the chat did not render");
  assert.deepEqual(configured, [CHAT_MARKUP]);
  assert.deepEqual(rendered, [1], "the chat rendered before DOMPurify had its profile");

  // The box the renderer leaves for a chart it no longer draws says so in the answer's text.
  assert.deepEqual(
    hooks.map(([entry]) => entry),
    ["afterSanitizeAttributes"],
  );
  const chart = document.createElement("div");
  chart.className = "af-md-vega";
  const code = document.createElement("div");
  code.className = "af-md-code";
  code.textContent = "SELECT 1";
  for (const node of [chart, code]) hooks[0][1](node);
  assert.equal(chart.textContent, CHART_LEFT_OUT);
  assert.equal(code.textContent, "SELECT 1");
});
