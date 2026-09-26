import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { closedByDefault, mayAsk } from "./assistantGate.js";

function memoryStorage() {
  const values = new Map<string, string>();
  return { values, getItem: (key: string) => values.get(key) ?? null, setItem: (key: string, value: string) => void values.set(key, value) };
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

test("the gate component renders the chat only for key holders, closed", async () => {
  const gate = await readFile(new URL("./AssistantGate.vue", import.meta.url), "utf8");
  assert.match(gate, /<component :is="chat" v-if="allowed"/);
  assert.match(gate, /const allowed = computed\(\(\) => mayAsk\(props\.adminUser\)\);/);
  assert.match(gate, /^\s*closedByDefault\(window\.localStorage, /m);
});

test("the key is the one the agent's store reads", async () => {
  const store = await readFile(
    new URL("../node_modules/@adminforth/agent/dist/custom/composables/useAgentStore.ts", import.meta.url),
    "utf8",
  );
  assert.ok(store.includes("`${coreStore.config.brandName || 'adminforth'}-${key}`"), "the store's key prefix changed");
  assert.ok(store.includes("getLocalStorageItem('isChatOpen')"), "the store no longer reads isChatOpen");
});
