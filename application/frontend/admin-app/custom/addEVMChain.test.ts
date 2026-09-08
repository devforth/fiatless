import assert from "node:assert/strict";
import test from "node:test";

import {
  DEFAULT_EVM_SLIP44,
  buildCreateEVMChainPayload,
  describeStagingResult,
  explorerUrlOf,
  nativeDecimalsOf,
  type RegistryChain,
} from "./addEVMChain.js";

// Real entries from chainid.network as the backend serialises them: Base has
// no slip44 in the registry, which arrives as 0 because EVMChain.Slip44 is a
// plain uint32; Polygon lists 966; every testnet lists 1.
const base: RegistryChain = {
  name: "Base",
  chain: "ETH",
  chain_id: 8453,
  native_currency: { name: "Ether", symbol: "ETH", decimals: 18 },
  slip44: 0,
  explorers: ["https://basescan.org", "https://base.blockscout.com"],
};
const polygon: RegistryChain = {
  name: "Polygon Mainnet",
  chain: "Polygon",
  chain_id: 137,
  native_currency: { name: "POL", symbol: "POL", decimals: 18 },
  slip44: 966,
  explorers: ["http://polygonscan.com", "https://polygonscan.com"],
};
const profiles = {
  signer_profile: " evm-hot-a ",
  node_profile: "base-node",
  indexer_profile: "base-indexer",
  slip44: DEFAULT_EVM_SLIP44,
};

test("the payload is the backend's CreateEVMChainRequestBody, coin type 60 whatever the registry says", () => {
  const built = buildCreateEVMChainPayload(base, profiles);
  assert.ok("payload" in built, JSON.stringify(built));
  assert.deepEqual(built.payload, {
    name: "Base",
    symbol: "ETH",
    chain_id: 8453,
    explorer_url: "https://basescan.org",
    native_name: "Ether",
    native_symbol: "ETH",
    native_decimals: 18,
    slip44: 60,
    signer_profile: "evm-hot-a",
    node_profile: "base-node",
    indexer_profile: "base-indexer",
  });
  // The registry's 0 (absent) and 966 (Polygon) never leak into the request:
  // the coin type is the operator's field, defaulted to 60.
  assert.equal(DEFAULT_EVM_SLIP44, 60);
  const forPolygon = buildCreateEVMChainPayload(polygon, profiles);
  assert.ok("payload" in forPolygon);
  assert.equal(forPolygon.payload.slip44, 60);
  assert.equal(forPolygon.payload.symbol, "POL", "chains.symbol is the native symbol, as for the built-ins");
  // An explicit override is sent as typed.
  const overridden = buildCreateEVMChainPayload(polygon, { ...profiles, slip44: 966 });
  assert.ok("payload" in overridden);
  assert.equal(overridden.payload.slip44, 966);
});

test("only an absolute HTTPS explorer is sent; the backend refuses anything else", () => {
  assert.equal(explorerUrlOf(polygon), "https://polygonscan.com");
  assert.equal(explorerUrlOf({ ...polygon, explorers: ["http://polygonscan.com"] }), "");
  assert.equal(explorerUrlOf({ ...polygon, explorers: null }), "");
  assert.equal(explorerUrlOf({ ...polygon, explorers: undefined }), "");
});

test("what the dialog can see is wrong is refused before a round trip, and nothing else is", () => {
  assert.deepEqual(buildCreateEVMChainPayload(undefined, profiles), { error: "Select a chain from the registry." });
  assert.deepEqual(
    buildCreateEVMChainPayload({ ...base, native_currency: { symbol: "X", decimals: 6 } }, profiles),
    { error: "Dynamic EVM v1 supports native assets with exactly 18 decimals; the registry lists 6." },
  );
  // No decimals declared: the payload states 18 explicitly, as the backend requires.
  assert.equal(nativeDecimalsOf({ ...base, native_currency: null }), null);
  const undeclared = buildCreateEVMChainPayload({ ...base, native_currency: null }, profiles);
  assert.ok("payload" in undeclared);
  assert.equal(undeclared.payload.native_decimals, 18);
  assert.equal(undeclared.payload.native_name, "Base");
  assert.equal(undeclared.payload.native_symbol, "ETH");

  for (const [field, label] of [
    ["signer_profile", "signer profile"],
    ["node_profile", "node profile"],
    ["indexer_profile", "indexer profile"],
  ] as const) {
    assert.deepEqual(buildCreateEVMChainPayload(base, { ...profiles, [field]: "   " }), { error: `${label} is required.` });
  }
  for (const slip44 of [-1, 1.5, 2 ** 31, Number.NaN]) {
    assert.deepEqual(buildCreateEVMChainPayload(base, { ...profiles, slip44 }), {
      error: "slip44 must be an integer between 0 and 2147483647.",
    });
  }
  // The backend's own rules (reserved chain ids, profile existence, node
  // identity) are not restated here: the dialog sends and shows the answer.
  assert.ok("payload" in buildCreateEVMChainPayload({ ...base, chain_id: 1 }, profiles));
});

test("202 pending_restart is staged-not-live, and every other answer quotes the backend's reason", () => {
  const staged = describeStagingResult(
    202,
    { id: "6f0c4a2e-1d2b-5c3f-8a9b-0c1d2e3f4a5b", status: "pending_restart", config_digest: "ab" },
    "Base",
  );
  assert.equal(staged.ok, true);
  assert.match(staged.message, /^Base is staged as blockchain 6f0c4a2e-1d2b-5c3f-8a9b-0c1d2e3f4a5b \(pending_restart\)\./);
  assert.match(staged.message, /restart the Fiatless backend/);

  // The exact text the backend test pins for a profile the catalog lacks.
  const refused = describeStagingResult(
    400,
    { error: 'Invalid dynamic EVM configuration: dynamic EVM signer profile "missing-signer" is unavailable for testnet', request_id: "r1" },
    "Base",
  );
  assert.deepEqual(refused, {
    ok: false,
    message: 'Base was not staged: Invalid dynamic EVM configuration: dynamic EVM signer profile "missing-signer" is unavailable for testnet',
  });
  assert.deepEqual(describeStagingResult(409, { error: "Dynamic EVM configuration conflicts with the existing chain" }, "Base"), {
    ok: false,
    message: "Base was not staged: Dynamic EVM configuration conflicts with the existing chain",
  });
  // A 200 without pending_restart is not a success the dialog recognises.
  assert.equal(describeStagingResult(200, { id: "x" }, "Base").ok, false);
  assert.deepEqual(describeStagingResult(502, null, "Base"), { ok: false, message: "Base was not staged: HTTP 502" });
  assert.deepEqual(describeStagingResult(503, { error: "" }, "Base"), { ok: false, message: "Base was not staged: HTTP 503" });
});
