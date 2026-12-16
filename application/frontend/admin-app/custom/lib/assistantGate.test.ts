import assert from "node:assert/strict";
import { readFile, readdir } from "node:fs/promises";
import test from "node:test";
import { CHAT_MARKUP, CHAT_WORDING, closedByDefault, mayAsk } from "./assistantGate.js";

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
      ["ChatSurface.vue", "conversation_area/SystemMessageRenderer.vue", "conversation_area/ConversationArea.vue"].map(
        vendor,
      ),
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

test("the chat's markdown profile drops page styles, forms and links to other sites, and keeps console links", () => {
  for (const tag of ["style", "form", "input", "iframe"]) assert.ok(CHAT_MARKUP.FORBID_TAGS.includes(tag), tag);
  // srcset holds a list of URLs: an outside one passes behind a console path.
  for (const attribute of ["style", "action", "formaction", "srcset"])
    assert.ok(CHAT_MARKUP.FORBID_ATTR.includes(attribute), attribute);
  for (const url of [
    "/admin/resource/withdrawals/show/a1",
    "/admin/resource/withdrawals/show/a1#attempts",
    "#history",
  ]) {
    assert.match(url, CHAT_MARKUP.ALLOWED_URI_REGEXP, url);
  }
  // A query string can open a create form prefilled by whoever wrote the text the model read.
  const prefilled = `/admin/resource/admin_users/create?values=${Buffer.from('{"role":"security_admin"}').toString("base64")}`;
  for (const url of [
    "https://attacker.invalid/p",
    "//attacker.invalid/p",
    "/\\attacker.invalid/p",
    "javascript:alert(1)",
    "data:text/html,x",
    "mailto:a@b.c",
    "admin/resource",
    prefilled,
    "/admin/resource/withdrawals?filter__status__eq=x",
    "/admin?",
  ]) {
    assert.doesNotMatch(url, CHAT_MARKUP.ALLOWED_URI_REGEXP, url);
  }
});

test("the one query a chat link keeps is Receive's coin and network ids, which only choose what the page shows", () => {
  const coin = "9b1c0de5-3f7a-4e2b-8c6d-1a2b3c4d5e6f",
    network = "6E0B6D56-AADA-4742-9834-E30FA25E13CE";
  for (const url of [
    `/admin/receive?coin=${coin}`,
    `/admin/receive?network=${network}`,
    `/admin/receive?coin=${coin}&network=${network}`,
  ]) {
    assert.match(url, CHAT_MARKUP.ALLOWED_URI_REGEXP, url);
  }
  for (const url of [
    `/admin/receive?coin=${coin}&values=e30`,
    `/admin/receive?values=e30&coin=${coin}`,
    `/admin/receive?coin=USDT`,
    `/admin/receive?network=${network}&coin=${coin}`,
    `/admin/receive?coin=${coin}#x`,
    `/admin/receive/?coin=${coin}`,
    `/admin/resource/admin_users/create?coin=${coin}`,
    `/admin/resource/withdrawals/create?network=${network}`,
    `//admin/receive?coin=${coin}`,
  ]) {
    assert.doesNotMatch(url, CHAT_MARKUP.ALLOWED_URI_REGEXP, url);
  }
});

test("an answer keeps no button, hidden text, popover or media", () => {
  // The renderer's Copy button copies hidden text too, and a button is what opens a popover or runs a command.
  for (const tag of ["button", "img", "image", "picture", "source", "video", "audio", "track"]) {
    assert.ok(CHAT_MARKUP.FORBID_TAGS.includes(tag), tag);
  }
  for (const attribute of ["hidden", "popover", "popovertarget", "popovertargetaction", "command", "commandfor"]) {
    assert.ok(CHAT_MARKUP.FORBID_ATTR.includes(attribute), attribute);
  }
  // The renderer's code blocks would keep a "Copy" label that copies nothing.
  assert.deepEqual(CHAT_MARKUP.ADD_FORBID_CONTENTS, ["button"]);
});

test("an answer fetches nothing without a click: no table background, no feImage, no SVG reference to another file", () => {
  // Each keeps a console path past the link rule below, and the browser fetches it with the session as it draws.
  assert.ok(CHAT_MARKUP.FORBID_ATTR.includes("background"));
  for (const tag of [
    "feImage",
    "filter",
    "pattern",
    "linearGradient",
    "radialGradient",
    "textPath",
    "mpath",
    "tref",
    "altGlyph",
    "glyphRef",
    "animateColor",
    "animateMotion",
    "animateTransform",
    "mglyph",
  ]) {
    assert.ok(CHAT_MARKUP.FORBID_TAGS.includes(tag), tag);
  }
  // CSS url() needs a style attribute or element, and both are gone.
  assert.ok(CHAT_MARKUP.FORBID_ATTR.includes("style") && CHAT_MARKUP.FORBID_TAGS.includes("style"));
});

test("the chat's DOMPurify is the locked 3.5.1, which takes whitespace out of a URL before the link rule reads it", async () => {
  // A browser drops a URL's tabs and newlines, so "/<tab>/attacker.invalid" opens another site. The rule alone passes
  // it: DOMPurify 3.5.1 tests ALLOWED_URI_REGEXP on the value without ATTR_WHITESPACE (_isValidAttribute's
  // compactValue). Check that again in a new DOMPurify before this pin moves.
  const split = "/\t/attacker.invalid/x";
  assert.match(split, CHAT_MARKUP.ALLOWED_URI_REGEXP);
  // eslint-disable-next-line no-control-regex -- DOMPurify 3.5.1's ATTR_WHITESPACE, control characters included
  const compact = split.replace(/[\u0000-\u0020\u00A0\u1680\u180E\u2000-\u2029\u205F\u3000]/g, "");
  assert.doesNotMatch(compact, CHAT_MARKUP.ALLOWED_URI_REGEXP);
  const lock = JSON.parse(
    await readFile(new URL("../../node_modules/adminforth/dist/spa/package-lock.json", import.meta.url), "utf8"),
  );
  assert.equal(lock.packages["node_modules/dompurify"]?.version, "3.5.1");
});

test("the chat's renderer sanitizes with the one DOMPurify the gate configures, and no vendor code changes it", async () => {
  // setConfig holds only while the renderer calls the same package's sanitize and nothing reconfigures or hooks it.
  const renderer = await readFile(
    new URL("../../node_modules/@adminforth/agent/dist/custom/markdown/renderMarkdown.ts", import.meta.url),
    "utf8",
  );
  assert.match(renderer, /^import DOMPurify from 'dompurify';$/m);
  assert.deepEqual(renderer.match(/\.sanitize\([^)]*\)/g), [".sanitize(html)"]);
  const modules = new URL("../../node_modules/", import.meta.url);
  const importers: string[] = [];
  const changes: string[] = [];
  // Every @adminforth package, and AdminForth's own SPA, which bundles the chat's DOMPurify.
  for (const tree of ["@adminforth/", "adminforth/dist/spa/"]) {
    for (const file of await readdir(new URL(tree, modules), { recursive: true })) {
      if (!/\.(?:[cm]?[jt]sx?|vue)$/.test(file)) continue;
      const source = await readFile(new URL(tree + file, modules), "utf8");
      if (/["']dompurify["']/i.test(source)) importers.push(tree + file);
      for (const found of source.matchAll(
        /\b(?:clearConfig|createDOMPurify|addHook|removeHooks?|removeAllHooks|forceKeepAttr|ADD_ATTR|ADD_TAGS)\b|(?<!function )\bsetConfig\s*\(|\bDOMPurify\s*\(/g,
      )) {
        changes.push(`${tree + file}: ${found[0]}`);
      }
    }
  }
  // The console's rich-text renderers pass a profile per call, which a set profile overrides; the console uses none.
  assert.deepEqual(importers.sort(), [
    "@adminforth/agent/dist/custom/markdown/renderMarkdown.ts",
    "adminforth/dist/spa/src/utils/protectAgainstXSS.ts",
  ]);
  assert.deepEqual(changes, [], "vendor code reconfigures, hooks or makes another DOMPurify");
  for (const manifest of ["adminforth/dist/spa/package.json", "@adminforth/agent/dist/custom/package.json"]) {
    const { dependencies } = JSON.parse(
      await readFile(new URL(`../../node_modules/${manifest}`, import.meta.url), "utf8"),
    );
    assert.match(dependencies.dompurify, /^\^3\./, `${manifest}: one DOMPurify major for the bundle`);
  }
});

// A model-written spec picks its own loader, actions and links (vega-embed's usermeta), and reads with the session.
test("an answer draws no chart: the profile strips the one marker the renderer embeds a chart into", async () => {
  assert.ok(CHAT_MARKUP.FORBID_ATTR.includes("data-af-md-vega"));
  const custom = new URL("../../node_modules/@adminforth/agent/dist/custom/", import.meta.url);
  const renderer = await readFile(new URL("markdown/renderMarkdown.ts", custom), "utf8");
  // A renamed marker would pass the forbid and draw charts again, so the test fails first.
  assert.match(renderer, /return `<div class="af-md-vega" data-af-md-vega="\$\{key\}"><\/div>`;/);
  assert.deepEqual(
    [...renderer.matchAll(/querySelectorAll(?:<\w+>)?\(([^)]*)\)/g)].map((found) => found[1]),
    ["'[data-af-md-vega]'"],
  );
  assert.equal(renderer.match(/\bembedChart\(/g)?.length, 2, "a chart embeds by a path other than the marked box");
  const loaders: string[] = [];
  for (const file of await readdir(custom, { recursive: true })) {
    const source = /\.(ts|js|vue)$/.test(file) ? await readFile(new URL(file, custom), "utf8") : "";
    if (/import\(\s*["']vega|^\s*import\s+(?!type\b)[^;'"]*from\s+["']vega/m.test(source)) loaders.push(file);
  }
  assert.deepEqual(loaders, ["markdown/renderMarkdown.ts"], "another part of the chat loads a chart library");
});
