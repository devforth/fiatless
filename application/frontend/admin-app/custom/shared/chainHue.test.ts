import assert from "node:assert/strict";
import test from "node:test";

import { CONSOLE_COLORS } from "../../src/theme.js";
import { chainDot, chainHue, networkTitle } from "./chainHue.js";

test("a network reads as people say it: chain, then the testnet's name; mainnet is the chain alone", () => {
  assert.equal(networkTitle("Bitcoin", "SIGNET"), "Bitcoin Signet");
  assert.equal(networkTitle("Binance Smart Chain", "TESTNET"), "BSC Testnet");
  assert.equal(networkTitle("Ethereum", "MAINNET"), "Ethereum");
  assert.equal(networkTitle("XRPL", "testnet"), "XRPL Testnet");
  assert.equal(networkTitle("Tron", null), "Tron");
  assert.equal(networkTitle("Polygon Amoy", "EVM"), "Polygon Amoy");
});

test("every chain dot is a theme token, and a chain without a hue gets the muted grey", () => {
  for (const name of ["Bitcoin", "Ethereum", "Solana", "Tron", "XRPL", "Binance Smart Chain"]) {
    const token = chainDot(name).replace(/^bg-/, "");
    assert.ok(Object.hasOwn(CONSOLE_COLORS, token), `${name}: ${token}`);
    assert.equal(chainHue(name).replace(/^text-/, ""), token);
  }
  assert.equal(chainDot("Polygon"), "bg-consoleTextDim");
  assert.equal(chainDot(undefined), "bg-consoleTextDim");
});
