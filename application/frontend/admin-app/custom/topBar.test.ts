import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  badgeRefreshDelay,
  claimTitle,
  currentEntry,
  onTopBar,
  routeHeading,
  setTopBarReady,
  titleClaimed,
  topBarReady,
  vendorButtonNames,
} from "./topBar.js";

const LISTS: Record<string, string> = { blockchains: "Networks", withdrawals: "Payouts", deposit_wallets: "Customers" };
const listTitle = (id: string) => LISTS[id] ?? id;
const heading = (path: string, extra: { name?: string; meta?: Record<string, unknown> } = {}) => routeHeading({ path, ...extra }, listTitle);

test("the console's own pages: Home stands alone, Receive sits under Home", () => {
  assert.deepEqual(heading("/overview"), { title: "Home", parent: null });
  assert.deepEqual(heading("/receive"), { title: "Receive", parent: { label: "Home", to: "/overview" } });
  assert.deepEqual(heading("/cases"), { title: "Cases", parent: null });
  assert.deepEqual(heading("/rates"), { title: "Prices", parent: null });
  assert.deepEqual(heading("/webhooks"), { title: "Webhooks", parent: null });
  assert.deepEqual(heading("/webhooks/deliveries"), { title: "Deliveries", parent: { label: "Webhooks", to: "/webhooks" } });
});

test("a list is named after its list page, and a record leads back to that list", () => {
  assert.deepEqual(heading("/resource/blockchains", { name: "/resource/blockchains", meta: { title: "Networks" } }), { title: "Networks", parent: null });
  assert.deepEqual(heading("/resource/withdrawals", { name: "resource-list" }), { title: "Payouts", parent: null });
  // A custom record page names itself; an AdminForth one says Details until RecordHeading claims the title.
  assert.deepEqual(heading("/resource/withdrawals/show/1", { name: "/resource/withdrawals/show/:id", meta: { title: "Payout" } }),
    { title: "Payout", parent: { label: "Payouts", to: "/resource/withdrawals" } });
  assert.deepEqual(heading("/resource/coins/show/1", { name: "resource-show", meta: { title: "coins" } }),
    { title: "Details", parent: { label: "coins", to: "/resource/coins" } });
  assert.equal(heading("/resource/admin_users/create", { name: "resource-create" }).title, "Create");
  assert.equal(heading("/resource/admin_users/edit/1", { name: "resource-edit" }).title, "Edit");
});

test("the three case resources lead to their tab on Cases, and their old lists are Cases", () => {
  for (const resource of ["outbound_reconciliation_cases", "outbound_canonical_reorg_cases"]) {
    assert.deepEqual(heading(`/resource/${resource}`, { name: `/resource/${resource}`, meta: { title: "Cases", tab: "outgoing" } }), { title: "Cases", parent: null });
    assert.deepEqual(heading(`/resource/${resource}/show/1`).parent, { label: "Cases", to: "/cases?tab=outgoing" });
  }
  assert.deepEqual(heading("/resource/deposit_gaps/show/1").parent, { label: "Cases", to: "/cases?tab=gaps" });
});

test("the menu marks the entry a route belongs to: the page itself, or a page under it", () => {
  assert.deepEqual(currentEntry("/overview"), { path: "/overview", current: "page" });
  assert.deepEqual(currentEntry("/receive"), { path: "/receive", current: "page" });
  assert.deepEqual(currentEntry("/webhooks"), { path: "/webhooks", current: "page" });
  assert.deepEqual(currentEntry("/webhooks/deliveries"), { path: "/webhooks", current: "true" });
  assert.deepEqual(currentEntry("/resource/withdrawals"), { path: "/resource/withdrawals", current: "page" });
  assert.deepEqual(currentEntry("/resource/withdrawals/show/1"), { path: "/resource/withdrawals", current: "true" });
  assert.deepEqual(currentEntry("/resource/deposit_gaps/show/1"), { path: "/cases", current: "true" });
  assert.deepEqual(currentEntry("/resource/outbound_reconciliation_cases"), { path: "/cases", current: "page" });
  assert.equal(currentEntry("/login"), null);
});

test("one h1: the bar's own name yields while any page claims the title, and comes back when the last one leaves", () => {
  const seen: boolean[] = [];
  const off = onTopBar(() => seen.push(titleClaimed()));
  assert.equal(titleClaimed(), false);
  const first = claimTitle();
  const second = claimTitle();
  first();
  first();
  assert.equal(titleClaimed(), true, "a repeated release took the other page's claim");
  second();
  assert.equal(titleClaimed(), false);
  assert.deepEqual(seen, [true, true, true, false]);
  setTopBarReady(true);
  assert.equal(topBarReady(), true);
  setTopBarReady(false);
  off();
  claimTitle()();
  assert.equal(seen.length, 6, "a listener heard after it left");
});

test("a page heading moves into the bar once it is mounted: its Teleports remount when the bar becomes ready", () => {
  // Vue 3.5 resolves a Teleport's target once, at mount: one mounted before the bar keeps a null target, and enabling it
  // throws (insertBefore of null) and leaves the h1 in the page. The key makes it mount again with the bar there.
  for (const file of ["./PageHeader.vue", "./RecordHeading.vue"]) {
    const source = readFileSync(new URL(file, import.meta.url), "utf8");
    const teleports = source.match(/<Teleport [^>]*>/g) ?? [];
    assert.ok(teleports.length > 0, file);
    for (const teleport of teleports) {
      assert.match(teleport, /:key="`\w+-\$\{ready\}`"/, `${file}: ${teleport}`);
      assert.match(teleport, /:disabled="!ready"/, `${file}: ${teleport}`);
      assert.match(teleport, / defer /, `${file}: ${teleport}`);
    }
    assert.match(source, /const ready = ref\(topBarReady\(\)\);\nconst off = onTopBar\(\(\) => \{ ready\.value = topBarReady\(\); \}\);/, file);
  }
  const header = readFileSync(new URL("./ConsoleHeader.vue", import.meta.url), "utf8");
  assert.match(header, /onMounted\(\(\) => \{\n  setTopBarReady\(true\);/);
  assert.match(header, /<div :id="TOP_TITLE_ID" class="console-top-heading"><h1 v-if="!claimed">/);
});

test("AdminForth's account and phone menu buttons take the S names, through the vendor's own i18n keys", () => {
  assert.deepEqual(vendorButtonNames("security_admin"), { "Open user menu": "Account, signed in as a security admin", "Open sidebar": "Menu" });
  assert.equal(vendorButtonNames("operator")["Open user menu"], "Account, signed in as an operator");
  assert.equal(vendorButtonNames("merchant")["Open user menu"], "Account, signed in as a merchant");
  assert.equal(vendorButtonNames("observer")["Open user menu"], "Account, signed in as an observer");
  assert.equal(vendorButtonNames(undefined)["Open user menu"], "Account");
  // App.vue names both buttons by these keys; an upgrade that renames one fails here instead of in the shell.
  const app = readFileSync(new URL("../node_modules/adminforth/dist/spa/src/App.vue", import.meta.url), "utf8");
  for (const key of Object.keys(vendorButtonNames("operator"))) assert.ok(app.includes(`{{ $t('${key}') }}`), key);
  const header = readFileSync(new URL("./ConsoleHeader.vue", import.meta.url), "utf8");
  assert.match(header, /i18n\.mergeLocaleMessage\(locale, vendorButtonNames\(role\)\)/);
  // Signed out, the shell is gone: the next account's bar never starts from the last one's role.
  assert.match(header, /onBeforeUnmount\(\(\) => \{[^}]*nameVendorButtons\(undefined\);/);
});

test("the assistant's composer is one field: the console's textarea and focus rules skip its textarea, its box takes the ring", () => {
  const css = readFileSync(new URL("./console.css", import.meta.url), "utf8");
  const composer = "#adminforth-agent-chat-surface .af-agent-composer";
  const rule = (selector: string) => css.split("\n").filter((line) => line.startsWith(selector));
  assert.deepEqual(rule("html.dark textarea"), [
    `html.dark textarea:where(:not(${composer} *)) { font-size: 14px; border-radius: 8px; padding: 10px 12px; }`,
    `html.dark textarea:focus-visible:where(:not(${composer} *)),`,
  ]);
  assert.ok(css.includes(`html.dark :focus-visible:not(:where(.afcl-code-input-field, ${composer} textarea)) { outline: 2px solid #7FB3FF;`));
  assert.ok(css.includes(`html.dark ${composer}:focus-within { outline: 2px solid #7FB3FF; outline-offset: 0; border-color: #7FB3FF; }`));
  assert.ok(css.includes(`html.dark ${composer}:focus-within { box-shadow: none; }`));
  // The plugin's markup those rules name; an upgrade that renames it fails here instead of in the assistant.
  const plugin = (file: string) => readFileSync(new URL(`../node_modules/@adminforth/agent/dist/custom/${file}`, import.meta.url), "utf8");
  assert.ok(plugin("ChatSurface.vue").includes('id="adminforth-agent-chat-surface"'));
  const footer = plugin("ChatFooter.vue");
  assert.match(footer, /class="af-agent-composer [^"]*focus-within:/);
  assert.match(footer, /<textarea[\s\S]*?border-none[\s\S]*?focus:outline-none/);
});

test("on a phone the assistant's opener keeps its 44 px target, and a long title gives way", () => {
  const css = readFileSync(new URL("./console.css", import.meta.url), "utf8");
  assert.match(css, /html\.dark #af-header-nav button\.afcl-button\[aria-expanded\]:has\(> svg\) \{ width: 44px; flex: none;/);
});

test("a record page lies flat: no vendor shadow, the S edge on a secondary button but Edit and Delete, 44 px breadcrumb links", () => {
  const css = readFileSync(new URL("./console.css", import.meta.url), "utf8");
  const parent = String.raw`html\.dark :where\(\.af-resource-parent\) `;
  assert.match(css, new RegExp(String.raw`${parent}:is\(\.afcl-button, \.afcl-link-button, \.afcl-input, \[class~="dark:shadow-darkResourseFormShadow"\]\)\[class\] \{ box-shadow: none; \}`));
  assert.match(css, new RegExp(String.raw`${parent}:is\(\.afcl-button, \.afcl-link-button\)\[class~="dark:border-darkSecondaryContrast/\[0\.17\]"\]:where\(:not\(\.af-edit-button, \.af-delete-button\)\) \{ border-color: #2C3742; \}`));
  assert.match(css, new RegExp(String.raw`${parent}nav\[aria-label="Breadcrumb"\] a \{[^}]*min-inline-size: 44px; min-block-size: 44px; \}`));
  // The vendor markup those rules name; an upgrade that renames any of it fails here instead of on the page.
  const spa = (file: string) => readFileSync(new URL(`../node_modules/adminforth/dist/spa/src/${file}`, import.meta.url), "utf8");
  for (const [file, token] of [
    ["views/ResourceParent.vue", 'class="af-resource-parent'],
    ["afcl/Button.vue", "'afcl-button'"],
    ["afcl/LinkButton.vue", "'afcl-link-button'"],
    ["afcl/buttonStyles.ts", "dark:bg-darkSecondary dark:border-darkSecondaryContrast/[0.17]"],
    ["afcl/Input.vue", 'class="afcl-input '],
    ["components/GroupsTable.vue", "dark:shadow-darkResourseFormShadow"],
    ["components/Breadcrumbs.vue", 'aria-label="Breadcrumb"'],
  ]) assert.ok(spa(file).includes(token), `${file} lost ${token}`);
});

test("menu badges refresh at most once per 30 s, and a change inside the gap waits for its end", () => {
  assert.equal(badgeRefreshDelay(0, 100_000), 0);
  assert.equal(badgeRefreshDelay(100_000, 110_000), 20_000);
  assert.equal(badgeRefreshDelay(100_000, 130_000), 0);
});
