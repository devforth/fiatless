import { mountPage, settle } from "../standin/mount.js";
import { rendered } from "../standin/chatSurface.js";

import assert from "node:assert/strict";
import test from "node:test";

test("the chat loads only for a holder of the assistant door", async () => {
  await mountPage("components/AssistantGate.vue", {
    keys: [],
    props: { meta: {}, adminUser: { permissions: ["withdrawals:list"] } },
  });
  await settle();
  assert.equal(rendered, 0, "the chat loaded for a role without the door");

  const page = await mountPage("components/AssistantGate.vue", {
    keys: [],
    props: { meta: {}, adminUser: { permissions: ["custom:assistant.use"] } },
  });
  await settle();
  assert.ok(page.find('section[aria-label="Assistant"]').exists(), "the chat did not render");
  assert.equal(rendered, 1);
});
