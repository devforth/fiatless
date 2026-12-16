import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { CHAT_WORDING, closedByDefault, mayAsk } from "./assistantGate.js";

function memoryStorage() {
  const values = new Map<string, string>();
  return {
    values,
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => void values.set(key, value),
  };
}

test("the chat renders only for holders of the assistant door", () => {
  assert.equal(mayAsk({ permissions: ["custom:assistant.use"] }), true);
  assert.equal(mayAsk({ permissions: ["*"] }), true);
  assert.equal(mayAsk({ permissions: ["withdrawals:list", "custom:balances.read"] }), false);
  assert.equal(mayAsk(null), false);
});

test("the chat panel starts closed, and a user's own choice survives", () => {
  const storage = memoryStorage();
  closedByDefault(storage, "Fiatless");
  assert.equal(storage.values.get("Fiatless-isChatOpen"), "false");
  storage.values.set("Fiatless-isChatOpen", "true");
  closedByDefault(storage, "Fiatless");
  assert.equal(storage.values.get("Fiatless-isChatOpen"), "true");
  closedByDefault(storage, undefined);
  assert.equal(storage.values.get("adminforth-isChatOpen"), "false");
});

test("the header toggle and the chat say Assistant, by keys the vendor's components still translate", async () => {
  assert.equal(CHAT_WORDING.Agent, "Assistant");
  for (const wording of Object.values(CHAT_WORDING)) assert.doesNotMatch(wording, /agent|update records/i);
  const vendor = (file: string) =>
    readFile(new URL(`../../node_modules/@adminforth/agent/dist/custom/${file}`, import.meta.url), "utf8");
  const components = (
    await Promise.all(
      [
        "ChatSurface.vue",
        "conversation_area/SystemMessageRenderer.vue",
        "conversation_area/ConversationArea.vue",
        "conversation_area/ContinueOfferRenderer.vue",
      ].map(vendor),
    )
  ).join("\n");
  assert.match(
    await vendor("ChatSurface.vue"),
    /\{\{ \$t\('Agent'\) \}\}/,
    "the header toggle no longer reads $t('Agent')",
  );
  for (const key of Object.keys(CHAT_WORDING)) {
    assert.ok(components.includes(`$t('${key}')`), `no vendor component translates '${key}' any more`);
  }
});

test("the key is the one the agent's store reads", async () => {
  const store = await readFile(
    new URL("../../node_modules/@adminforth/agent/dist/custom/composables/useAgentStore.ts", import.meta.url),
    "utf8",
  );
  assert.ok(store.includes("`${coreStore.config.brandName || 'adminforth'}-${key}`"), "the store's key prefix changed");
  assert.ok(store.includes("getLocalStorageItem('isChatOpen')"), "the store no longer reads isChatOpen");
});
