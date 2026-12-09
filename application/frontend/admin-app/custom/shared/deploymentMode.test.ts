import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { SET_PASSWORD_PAGE } from "../../src/firstPassword.js";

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

test("the shell moves down only while the plate is on the page", () => {
  // The plate is fixed above everything; the shell moves down only while it is on the page.
  // One line with upper-case hex, whatever Prettier's layout.
  const css = source("../console.css")
    .replace(/\s+/g, " ")
    .replace(/#[0-9a-f]{6}\b/gi, (hex) => hex.toUpperCase());
  assert.match(css, /html\.dark:has\(\.console-plate\) \{ --console-plate: 32px; \}/);
  for (const part of ["#af-header-nav", ".sidebar-container", ".af-content-wrapper"]) {
    assert.match(css, new RegExp(`html\\.dark ${part.replace(".", "\\.")}[^{]*\\{[^}]*var\\(--console-plate\\)`), part);
  }
});

test("the header plate is on every page with the console's chrome, from the mode the server sends at run time", async () => {
  const { admin } = await import("../../src/index.js");
  const header = (admin.config.customization.globalInjections?.header ?? []) as {
    file?: string;
    meta?: { mode?: unknown };
  }[];
  const badge = header.find((injection) => String(injection.file).endsWith("ModeBadge.vue"));
  assert.ok(badge, "the header injection lost its mode badge");
  assert.equal(
    resolveDeploymentMode(badge.meta),
    "testnet",
    "the bundling config's mode, which the server replaces at run time",
  );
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
});

test("the sign-in page carries no prompt sentence and nothing under its button", async () => {
  const { admin } = await import("../../src/index.js");
  assert.equal(admin.config.auth?.loginPromptHTML, undefined);
  assert.deepEqual(admin.config.customization.loginPageInjections?.underLoginButton ?? [], []);
});

test("a page reads the mode the login panel's meta carries at run time, and warns without it", () => {
  const config = (meta: unknown) =>
    ({
      loginPageInjections: { panelHeader: [{ file: "@@/Other.vue" }, { file: "@@/components/LoginMode.vue", meta }] },
    }) as never;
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
