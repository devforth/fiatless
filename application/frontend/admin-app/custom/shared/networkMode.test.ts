import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import test from "node:test";

import {
  DYNAMIC_EVM_NETWORK,
  MAINNET_NETWORK,
  NETWORK_MODE_ENUM,
  NETWORK_MODE_FIELD,
  NO_BLOCKCHAIN,
  inDeploymentMode,
  inModeBlockchainIds,
  isMainnetNetwork,
  modeBlockchainFilterValue,
  requestedNetworkMode,
} from "./networkMode.js";

// The catalog internal/builtins/seed.go seeds: a mainnet and a testnet per family.
const CATALOG = [
  { id: "tron-main", network: "MAINNET" },
  { id: "tron-nile", network: "NILE" },
  { id: "eth-main", network: "MAINNET" },
  { id: "eth-sepolia", network: "SEPOLIA" },
  { id: "bsc-main", network: "MAINNET" },
  { id: "bsc-test", network: "TESTNET" },
  { id: "btc-main", network: "MAINNET" },
  { id: "btc-signet", network: "SIGNET" },
  { id: "sol-main", network: "MAINNET" },
  { id: "sol-devnet", network: "DEVNET" },
  { id: "xrpl-main", network: "MAINNET" },
  { id: "xrpl-test", network: "TESTNET" },
];

test("each mode keeps its own half of the catalog", () => {
  assert.deepEqual(inModeBlockchainIds("mainnet", CATALOG), [
    "tron-main",
    "eth-main",
    "bsc-main",
    "btc-main",
    "sol-main",
    "xrpl-main",
  ]);
  assert.deepEqual(inModeBlockchainIds("testnet", CATALOG), [
    "tron-nile",
    "eth-sepolia",
    "bsc-test",
    "btc-signet",
    "sol-devnet",
    "xrpl-test",
  ]);
  const mainnet = inModeBlockchainIds("mainnet", CATALOG);
  const testnet = inModeBlockchainIds("testnet", CATALOG);
  assert.equal(mainnet.length + testnet.length, CATALOG.length);
  assert.equal(new Set([...mainnet, ...testnet]).size, CATALOG.length);
});

test("an unfamiliar network reads as a testnet, never as mainnet", () => {
  const rows = [
    { id: "holesky", network: "HOLESKY" },
    { id: "regtest", network: "REGTEST" },
    { id: "lowercase", network: "mainnet" },
    { id: "mixed", network: "Mainnet" },
    { id: "padded", network: " MAINNET" },
    { id: "trailing", network: "MAINNET " },
    { id: "empty", network: "" },
    { id: "missing" },
    { id: "nulled", network: null },
    { id: "numeric", network: 1 },
  ];
  assert.deepEqual(inModeBlockchainIds("mainnet", rows), []);
  assert.deepEqual(
    inModeBlockchainIds("testnet", rows),
    rows.map((row) => row.id),
  );
  assert.ok(!isMainnetNetwork("mainnet"));
  assert.ok(!isMainnetNetwork(" MAINNET"));
  assert.ok(isMainnetNetwork(MAINNET_NETWORK));
});

test("an EVM network added in the settings is the deployment's own in either mode", () => {
  const added = { id: "evm-80002", network: DYNAMIC_EVM_NETWORK };
  assert.deepEqual(inModeBlockchainIds("mainnet", [...CATALOG, added]), [
    ...inModeBlockchainIds("mainnet", CATALOG),
    added.id,
  ]);
  assert.deepEqual(inModeBlockchainIds("testnet", [...CATALOG, added]), [
    ...inModeBlockchainIds("testnet", CATALOG),
    added.id,
  ]);
  assert.deepEqual(modeBlockchainFilterValue("mainnet", [added]), [added.id]);
  for (const mainnet of [true, false]) assert.equal(inDeploymentMode("EVM", mainnet), true);
  // Exactly that spelling: any other name stays a testnet's.
  for (const other of ["evm", " EVM", "EVM ", "Evm", null])
    assert.equal(inDeploymentMode(other, true), false, String(other));
});

// Every read that keeps one mode's networks, SQL or not, keeps the settings' EVM networks too.
test("every mode fence in the console keeps the EVM networks the settings add", () => {
  const root = new URL("../../", import.meta.url);
  const files = ["src", "custom"]
    .flatMap((dir) =>
      readdirSync(new URL(dir, root), { recursive: true, encoding: "utf8" }).map((name) => `${dir}/${name}`),
    )
    .filter(
      (name) => /\.(ts|vue)$/.test(name) && !/\.(test|e2e)\.ts$/.test(name) && !name.startsWith("custom/standin/"),
    );
  let fences = 0;
  for (const file of files) {
    const text = readFileSync(new URL(file, root), "utf8");
    for (const match of text.matchAll(/\(([a-z_.]*network) (?:=|IS NOT DISTINCT FROM) 'MAINNET'\)/g)) {
      fences += 1;
      assert.ok(
        text.slice(0, match.index).endsWith(`${match[1]} = 'EVM' OR `),
        `${file}: ${match[0]} without its 'EVM' arm`,
      );
    }
    if (file !== "custom/shared/networkMode.ts" && file !== "custom/shared/chainHue.ts") {
      assert.doesNotMatch(
        text,
        /["']MAINNET["']\s*[!=]==|[!=]==\s*["']MAINNET["']/,
        `${file} decides a network's mode without inDeploymentMode`,
      );
    }
  }
  assert.ok(fences >= 5, `premise: found ${fences} SQL fences`);
});

test("an empty answer is an answer, and a mode that is not a mode yields one", () => {
  assert.deepEqual(inModeBlockchainIds("" as never, CATALOG), []);
  assert.deepEqual(inModeBlockchainIds("MAINNET" as never, CATALOG), []);
  assert.deepEqual(inModeBlockchainIds(undefined as never, CATALOG), []);
  assert.deepEqual(inModeBlockchainIds("mainnet", []), []);
});

test("a row without a usable id is dropped rather than filtered on", () => {
  const rows = [
    { id: "keep", network: "MAINNET" },
    { id: "", network: "MAINNET" },
    { id: null, network: "MAINNET" },
    { network: "MAINNET" },
    { id: 7, network: "MAINNET" },
  ];
  assert.deepEqual(inModeBlockchainIds("mainnet", rows), ["keep"]);
});

test("the filter value is never empty, because an empty IN is a syntax error", () => {
  assert.deepEqual(modeBlockchainFilterValue("mainnet", []), [NO_BLOCKCHAIN]);
  assert.deepEqual(modeBlockchainFilterValue("testnet", []), [NO_BLOCKCHAIN]);
  assert.deepEqual(modeBlockchainFilterValue("" as never, CATALOG), [NO_BLOCKCHAIN]);
  assert.deepEqual(modeBlockchainFilterValue("mainnet", [{ id: "tron-nile", network: "NILE" }]), [NO_BLOCKCHAIN]);
  // A real uuid: a malformed sentinel would error on the uuid column.
  assert.match(NO_BLOCKCHAIN, /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/);
  assert.ok(!CATALOG.some((row) => row.id === NO_BLOCKCHAIN));
});

test("when blockchains do qualify, the filter carries exactly those", () => {
  assert.deepEqual(modeBlockchainFilterValue("mainnet", CATALOG), inModeBlockchainIds("mainnet", CATALOG));
  assert.deepEqual(modeBlockchainFilterValue("testnet", CATALOG), inModeBlockchainIds("testnet", CATALOG));
  assert.ok(!modeBlockchainFilterValue("testnet", CATALOG).includes(NO_BLOCKCHAIN));
});

test("the Network filter chooses the mode, and its absence chooses the deployment's", () => {
  const eq = (value: unknown) => [{ field: NETWORK_MODE_FIELD, operator: "eq", value }];
  assert.equal(requestedNetworkMode(eq("mainnet"), "testnet"), "mainnet");
  assert.equal(requestedNetworkMode(eq("testnet"), "mainnet"), "testnet");
  assert.equal(requestedNetworkMode([], "testnet"), "testnet");
  assert.equal(requestedNetworkMode(undefined, "mainnet"), "mainnet");
  assert.equal(requestedNetworkMode(null, "testnet"), "testnet");
  assert.equal(requestedNetworkMode([{ field: "symbol", operator: "eq", value: "mainnet" }], "testnet"), "testnet");
});

test("a Network value that is not a mode falls back rather than widening", () => {
  for (const value of ["", "MAINNET", "all", "Testnet", 1, null, undefined, {}, ["mainnet"]]) {
    assert.equal(
      requestedNetworkMode([{ field: NETWORK_MODE_FIELD, operator: "eq", value }], "testnet"),
      "testnet",
      `${JSON.stringify(value)} should fall back`,
    );
  }
});

test("the dropdown offers exactly the two modes the rest of the module knows", () => {
  assert.deepEqual(
    NETWORK_MODE_ENUM.map((option) => option.value),
    ["testnet", "mainnet"],
  );
  for (const option of NETWORK_MODE_ENUM) {
    assert.equal(
      requestedNetworkMode([{ field: NETWORK_MODE_FIELD, operator: "eq", value: option.value }], "testnet"),
      option.value,
    );
  }
});
