import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { CHAT_MARKUP, CHAT_WORDING, closedByDefault, mayAsk } from "./assistantGate.js";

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

test("the header toggle and the chat say Assistant, by keys the vendor's components still translate", async () => {
  assert.equal(CHAT_WORDING.Agent, "Assistant");
  for (const wording of Object.values(CHAT_WORDING)) assert.doesNotMatch(wording, /agent|update records/i);
  const vendor = (file: string) =>
    readFile(new URL(`../node_modules/@adminforth/agent/dist/custom/${file}`, import.meta.url), "utf8");
  const components = (await Promise.all(["ChatSurface.vue", "conversation_area/SystemMessageRenderer.vue",
    "conversation_area/ConversationArea.vue"].map(vendor))).join("\n");
  assert.match(await vendor("ChatSurface.vue"), /\{\{ \$t\('Agent'\) \}\}/, "the header toggle no longer reads $t('Agent')");
  for (const key of Object.keys(CHAT_WORDING)) {
    assert.ok(components.includes(`$t('${key}')`), `no vendor component translates '${key}' any more`);
  }
  const gate = await readFile(new URL("./AssistantGate.vue", import.meta.url), "utf8");
  assert.match(gate, /^mergeLocaleMessage\(locale\.value, CHAT_WORDING\);$/m);
});

test("the key is the one the agent's store reads", async () => {
  const store = await readFile(
    new URL("../node_modules/@adminforth/agent/dist/custom/composables/useAgentStore.ts", import.meta.url),
    "utf8",
  );
  assert.ok(store.includes("`${coreStore.config.brandName || 'adminforth'}-${key}`"), "the store's key prefix changed");
  assert.ok(store.includes("getLocalStorageItem('isChatOpen')"), "the store no longer reads isChatOpen");
});

test("the chat's markdown profile drops page styles, forms and links to other sites, and keeps console links", () => {
  for (const tag of ["style", "form", "input", "iframe"]) assert.ok(CHAT_MARKUP.FORBID_TAGS.includes(tag), tag);
  for (const attribute of ["style", "action", "formaction"]) assert.ok(CHAT_MARKUP.FORBID_ATTR.includes(attribute), attribute);
  for (const url of ["/admin/resource/withdrawals/show/a1", "/admin/resource/withdrawals/show/a1#attempts", "#history"]) {
    assert.match(url, CHAT_MARKUP.ALLOWED_URI_REGEXP, url);
  }
  // A query string can open a create form prefilled by whoever wrote the text the model read.
  const prefilled = `/admin/resource/admin_users/create?values=${Buffer.from('{"role":"security_admin"}').toString("base64")}`;
  for (const url of ["https://attacker.invalid/p", "//attacker.invalid/p", "/\\attacker.invalid/p", "javascript:alert(1)",
    "data:text/html,x", "mailto:a@b.c", "admin/resource", prefilled, "/admin/resource/withdrawals?filter__status__eq=x", "/admin?"]) {
    assert.doesNotMatch(url, CHAT_MARKUP.ALLOWED_URI_REGEXP, url);
  }
});

test("the one query a chat link keeps is Receive's coin and network ids, which only choose what the page shows", () => {
  const coin = "9b1c0de5-3f7a-4e2b-8c6d-1a2b3c4d5e6f", network = "6E0B6D56-AADA-4742-9834-E30FA25E13CE";
  for (const url of [`/admin/receive?coin=${coin}`, `/admin/receive?network=${network}`, `/admin/receive?coin=${coin}&network=${network}`]) {
    assert.match(url, CHAT_MARKUP.ALLOWED_URI_REGEXP, url);
  }
  for (const url of [`/admin/receive?coin=${coin}&values=e30`, `/admin/receive?values=e30&coin=${coin}`, `/admin/receive?coin=USDT`,
    `/admin/receive?network=${network}&coin=${coin}`, `/admin/receive?coin=${coin}#x`, `/admin/receive/?coin=${coin}`,
    `/admin/resource/admin_users/create?coin=${coin}`, `/admin/resource/withdrawals/create?network=${network}`, `//admin/receive?coin=${coin}`]) {
    assert.doesNotMatch(url, CHAT_MARKUP.ALLOWED_URI_REGEXP, url);
  }
});

test("the profile is set on the DOMPurify the chat sanitizes with, before the chat can render", async () => {
  const gate = await readFile(new URL("./AssistantGate.vue", import.meta.url), "utf8");
  assert.match(gate, /defineAsyncComponent\(async \(\) => \{\s*const \[\{ default: purify \}, surface\] = await Promise\.all\(\[\s*import\("dompurify"\),\s*import\("@@\/plugins\/AdminForthAgentPlugin\/ChatSurface\.vue"\),\s*\]\);\s*purify\.setConfig\(CHAT_MARKUP\);\s*return surface;/);
  // setConfig holds only while the renderer calls the same package's sanitize and never clears it.
  const renderer = await readFile(new URL("../node_modules/@adminforth/agent/dist/custom/markdown/renderMarkdown.ts", import.meta.url), "utf8");
  assert.match(renderer, /^import DOMPurify from 'dompurify';$/m);
  assert.match(renderer, /DOMPurify\.sanitize\(html\)/);
  assert.doesNotMatch(renderer, /clearConfig|createDOMPurify/);
  for (const manifest of ["adminforth/dist/spa/package.json", "@adminforth/agent/dist/custom/package.json"]) {
    const { dependencies } = JSON.parse(await readFile(new URL(`../node_modules/${manifest}`, import.meta.url), "utf8"));
    assert.match(dependencies.dompurify, /^\^3\./, `${manifest}: one DOMPurify major for the bundle`);
  }
});
