import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { SET_PASSWORD_PAGE } from "../firstPassword.js";

import {
  PLATE,
  SEED_CUSTODY_WARNING,
  deploymentModeLabel,
  resolveDeploymentMode,
  runtimeModeMeta,
  testnetPlate,
} from "./deploymentMode.js";

const source = (file: string) => readFileSync(new URL(file, import.meta.url), "utf8");

test("testnet and an unreadable mode carry the plate; exactly mainnet carries none", () => {
  for (const meta of [{ mode: "testnet" }, { mode: " Testnet " }, {}, undefined, null, { mode: 1 }, { mode: "main" }]) {
    assert.equal(testnetPlate(meta as never), "Testnet · test coins, not real money", JSON.stringify(meta));
  }
  for (const meta of [{ mode: "mainnet" }, { mode: " MAINNET " }]) assert.equal(testnetPlate(meta), "");
  assert.deepEqual(PLATE, { mode: "Testnet", note: "test coins, not real money" });
});

test("the plate is the S plate: a note named Environment with its words; mainnet keeps its pill, and every mode the seeds pill", () => {
  const badge = source("./ModeBadge.vue");
  assert.match(badge, /<div v-if="plate" class="console-plate" role="note" aria-label="Environment">\s*<strong>\{\{ PLATE\.mode \}\}<\/strong><span aria-hidden="true">·<\/span><span>\{\{ PLATE\.note \}\}<\/span>/);
  assert.match(badge, /v-if="mainnet"[^>]*>\{\{ deploymentModeLabel\('mainnet'\) \}\}<\/span>/);
  assert.match(badge, /const mainnet = computed\(\(\) => resolveDeploymentMode\(props\.meta\) === "mainnet"\);/);
  // The seeds pill and the span around it render whatever the mode: custody is the same on every network.
  const pill = badge.slice(badge.indexOf("</div>"), badge.indexOf("Seeds on server</span></span>"));
  assert.match(pill, /^<\/div>\s*<span class="inline-flex items-center gap-2">/);
  assert.match(pill, /role="note"\s*:title="SEED_CUSTODY_WARNING"\s*:aria-label="SEED_CUSTODY_WARNING"\s*><svg class="sm:hidden" [^>]*aria-hidden="true">/);
  // A phone's bar holds the title and one button: there the pill shows its key alone, named by its aria-label.
  assert.match(pill, /<\/svg><span class="max-sm:hidden">$/);
  assert.equal(pill.match(/v-if/g)?.length, 1, "only the Mainnet pill is conditional");
  // The plate is fixed above everything; the shell moves down only while it is on the page.
  const css = source("./console.css");
  assert.match(css, /html\.dark:has\(\.console-plate\) \{ --console-plate: 32px; \}/);
  for (const part of ["#af-header-nav", ".sidebar-container", ".af-content-wrapper"]) {
    assert.match(css, new RegExp(`html\\.dark ${part.replace(".", "\\.")}[^{]*\\{[^}]*var\\(--console-plate\\)`), part);
  }
});

test("the header plate is on every page with the console's chrome, from the mode the server sends at run time", async () => {
  const { admin } = await import("../index.js");
  const header = (admin.config.customization.globalInjections?.header ?? []) as { file?: string; meta?: { mode?: unknown } }[];
  const badge = header.find((injection) => String(injection.file).endsWith("ModeBadge.vue"));
  assert.ok(badge, "the header injection lost its mode badge");
  assert.equal(resolveDeploymentMode(badge.meta), "testnet", "the bundling config's mode, which the server replaces at run time");
  // Every page of ours, each of which can show dollars, has the header; only the sign-in steps go without: the plugin's,
  // and the first password's (firstPassword.ts), which shows no money and comes before any session.
  let ours = 0;
  for (const page of admin.config.customization.customPages ?? []) {
    if (typeof page.component === "string" || String(page.component.file).startsWith("@@/plugins/")) continue;
    if (page.path === SET_PASSWORD_PAGE) continue;
    ours += 1;
    const meta = (page.component.meta ?? {}) as { sidebarAndHeader?: unknown };
    assert.notEqual(meta.sidebarAndHeader, "none", `${page.path} hides the header and its plate`);
  }
  assert.ok(ours >= 10, `premise: found only ${ours} of the console's pages`);

  const badgeSource = source("./ModeBadge.vue");
  assert.match(badgeSource, /const plate = computed\(\(\) => testnetPlate\(props\.meta\)\);/);
  assert.match(badgeSource, /<div v-if="plate" class="console-plate"/);
  assert.doesNotMatch(badgeSource, /route\.meta|import\.meta\.env/);
});

test("the sign-in page draws the plate on testnet only and keeps the Mainnet pill, with no art and no prompt sentence", async () => {
  const login = source("./LoginMode.vue");
  const chrome = source("./SignInChrome.vue");
  assert.match(login, /<SignInChrome :mode="mode" :target="modal" \/>/);
  // The plate is ModeBadge's, word for word, and only where the mode is not exactly mainnet.
  assert.match(chrome, /<div v-if="plate" class="console-plate" role="note" aria-label="Environment">\s*<strong>\{\{ PLATE\.mode \}\}<\/strong><span aria-hidden="true">·<\/span><span>\{\{ PLATE\.note \}\}<\/span>/);
  assert.match(chrome, /const plate = computed\(\(\) => testnetPlate\(\{ mode: props\.mode \}\)\);/);
  assert.match(chrome, /<span v-if="mode === 'mainnet'"[^>]*>\{\{ deploymentModeLabel\('mainnet'\) \}\}<\/span>/);
  assert.doesNotMatch(login, /LoginArt|Where you were/);
  // Forgot password? replaces loginPromptHTML's sentence, and only LoginMode.vue draws it: once, under the submit button.
  const { admin } = await import("../index.js");
  assert.equal(admin.config.auth?.loginPromptHTML, undefined);
  assert.deepEqual(admin.config.customization.loginPageInjections?.underLoginButton ?? [], []);
  assert.match(login, /aria-controls="fiatless-forgot-help"[\s\S]*>Forgot password\?<\/button>[\s\S]*>Ask an admin<\/span>/);
  // The second step's pages get the same frame from the injection every page carries.
  assert.match(source("./SessionEvidence.vue"), /<SignInCode v-if="CODE_STEP_PATHS\.includes\(route\.path\)" :mode="mode" \/>/);
});

test("the Prices page says testnet balances are valued at mainnet prices; the plate says the coins are not money", () => {
  const rates = source("./Rates.vue");
  assert.match(rates, /const testnet = computed\(\(\) => resolveDeploymentMode\(runtimeModeMeta\(core\.config\)\) !== "mainnet"\);/);
  assert.match(rates, /<p v-if="testnet" class="prices-foot">At mainnet prices<\/p>/);
  assert.doesNotMatch(rates, /no USD value/);
});

test("a page reads the mode the login panel's meta carries at run time, and warns without it", () => {
  const config = (meta: unknown) => ({ loginPageInjections: { panelHeader: [{ file: "@@/Other.vue" }, { file: "@@/LoginMode.vue", meta }] } }) as never;
  assert.equal(resolveDeploymentMode(runtimeModeMeta(config({ mode: "mainnet" }))), "mainnet");
  assert.equal(resolveDeploymentMode(runtimeModeMeta(config({ mode: "testnet" }))), "testnet");
  for (const missing of [undefined, null, {}, { loginPageInjections: {} }, config({}), config(null)]) {
    assert.equal(resolveDeploymentMode(runtimeModeMeta(missing as never)), "testnet", JSON.stringify(missing));
  }
});

test("a mainnet deployment resolves to mainnet", () => {
  assert.equal(resolveDeploymentMode({ mode: "mainnet" }), "mainnet");
  assert.equal(resolveDeploymentMode({ mode: "MAINNET" }), "mainnet");
  assert.equal(resolveDeploymentMode({ mode: " Mainnet " }), "mainnet");
});

test("a testnet deployment resolves to testnet", () => {
  assert.equal(resolveDeploymentMode({ mode: "testnet" }), "testnet");
});

test("the brand name is never consulted, whatever it says", () => {
  assert.equal(resolveDeploymentMode({ mode: "mainnet" } as never), "mainnet");
  assert.equal(resolveDeploymentMode({ brandName: "Fiatless mainnet" } as never), "testnet");
});

test("an absent or unreadable mode warns rather than reassures", () => {
  assert.equal(resolveDeploymentMode(undefined), "testnet");
  assert.equal(resolveDeploymentMode(null), "testnet");
  assert.equal(resolveDeploymentMode({}), "testnet");
  assert.equal(resolveDeploymentMode({ mode: undefined }), "testnet");
  assert.equal(resolveDeploymentMode({ mode: 1 as never }), "testnet");
  assert.equal(resolveDeploymentMode({ mode: {} as never }), "testnet");
  assert.equal(resolveDeploymentMode({ mode: "" }), "testnet");
  assert.equal(resolveDeploymentMode({ mode: "main" }), "testnet");
  assert.equal(resolveDeploymentMode({ mode: "mainnet-fork" }), "testnet");
});

test("the seed custody warning says what the API process holds", () => {
  assert.match(SEED_CUSTODY_WARNING, /wallet seed phrase/);
  assert.match(SEED_CUSTODY_WARNING, /external signer is planned/);
});

test("the label follows the resolved mode", () => {
  assert.equal(deploymentModeLabel("mainnet"), "Mainnet");
  assert.equal(deploymentModeLabel("testnet"), "Testnet");
});
