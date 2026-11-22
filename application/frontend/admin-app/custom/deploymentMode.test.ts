import assert from "node:assert/strict";
import test from "node:test";

import { deploymentModeLabel, resolveDeploymentMode, runtimeModeMeta, seedCustodyWarning } from "./deploymentMode.js";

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

test("the seed custody warning shows everywhere but exactly testnet", () => {
  for (const meta of [{ mode: "mainnet" }, { mode: " MAINNET " }, {}, undefined, null, { mode: 1 as never }, { mode: "main" }]) {
    const warning = seedCustodyWarning(meta);
    assert.match(warning, /wallet seed phrase/, JSON.stringify(meta));
    assert.match(warning, /external signer is planned/, JSON.stringify(meta));
  }
  assert.equal(seedCustodyWarning({ mode: "testnet" }), "");
  assert.equal(seedCustodyWarning({ mode: " Testnet " }), "");
});

test("the label follows the resolved mode", () => {
  assert.equal(deploymentModeLabel("mainnet"), "Mainnet");
  assert.equal(deploymentModeLabel("testnet"), "Testnet");
});
