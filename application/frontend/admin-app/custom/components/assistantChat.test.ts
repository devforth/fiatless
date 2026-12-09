import { mountPage, settle } from "../standin/mount.js";
import { configured } from "../standin/dompurify.js";
import { rendered } from "../standin/chatSurface.js";

import assert from "node:assert/strict";
import test from "node:test";
import { CHAT_MARKUP } from "../lib/assistantGate.js";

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
});
