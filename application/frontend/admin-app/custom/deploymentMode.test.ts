import assert from "node:assert/strict";
import test from "node:test";

import { deploymentModeLabel, resolveDeploymentMode } from "./deploymentMode.js";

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

test("the label follows the resolved mode", () => {
  assert.equal(deploymentModeLabel("mainnet"), "Mainnet");
  assert.equal(deploymentModeLabel("testnet"), "Testnet");
});
