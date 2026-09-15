import assert from "node:assert/strict";
import test from "node:test";

import {
  MAINNET_NETWORK,
  NETWORK_MODE_ENUM,
  NETWORK_MODE_FIELD,
  NO_BLOCKCHAIN,
  inModeBlockchainIds,
  isMainnetNetwork,
  modeBlockchainFilterValue,
  requestedNetworkMode,
} from "./networkMode.js";

// The twelve rows internal/constants/db_init.go seeds: one real network and
// one testnet for each of the six families.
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
  // The halves partition the catalog: no row is dropped by both modes and no
  // row is claimed by both. A spelling this module failed to classify would
  // otherwise be invisible on every console rather than visible on one.
  const mainnet = inModeBlockchainIds("mainnet", CATALOG);
  const testnet = inModeBlockchainIds("testnet", CATALOG);
  assert.equal(mainnet.length + testnet.length, CATALOG.length);
  assert.equal(new Set([...mainnet, ...testnet]).size, CATALOG.length);
});

test("an unfamiliar network reads as a testnet, never as mainnet", () => {
  // The direction of this failure is the whole point. A seventh testnet added
  // upstream must not need an edit here to be excluded from a mainnet console;
  // the cost of guessing wrong is that it hides on a testnet console, which is
  // recoverable, rather than presenting play money as real, which is not.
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

test("an empty answer is an answer, and a mode that is not a mode yields one", () => {
  // The caller turns [] into a filter matching nothing. These cases exist so
  // that a caller which instead skipped the filter on an empty list would be
  // skipping it here, on a console whose mode never parsed.
  assert.deepEqual(inModeBlockchainIds("" as never, CATALOG), []);
  assert.deepEqual(inModeBlockchainIds("MAINNET" as never, CATALOG), []);
  assert.deepEqual(inModeBlockchainIds(undefined as never, CATALOG), []);
  assert.deepEqual(inModeBlockchainIds("mainnet", []), []);
});

test("a row without a usable id is dropped rather than filtered on", () => {
  // An `in` filter carrying null or "" would either throw at the connector or
  // match a row with no id; neither belongs in a money screen's fence.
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
  // getFilterString in @adminforth/connector-postgres emits one placeholder
  // per element, so `IN ()` would reach Postgres and throw. A thrown query is
  // an error banner; this console wants an empty list instead, still fenced.
  assert.deepEqual(modeBlockchainFilterValue("mainnet", []), [NO_BLOCKCHAIN]);
  assert.deepEqual(modeBlockchainFilterValue("testnet", []), [NO_BLOCKCHAIN]);
  assert.deepEqual(modeBlockchainFilterValue("" as never, CATALOG), [NO_BLOCKCHAIN]);
  // A mainnet console whose catalog somehow holds only testnets shows nothing,
  // rather than falling back to showing them.
  assert.deepEqual(
    modeBlockchainFilterValue("mainnet", [{ id: "tron-nile", network: "NILE" }]),
    [NO_BLOCKCHAIN],
  );
  // The sentinel is a real uuid: a malformed one errors on a uuid column, which
  // is the error banner this exists to avoid.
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
  // No filter is the default, not "every network": an operator who clears the
  // box gets their own deployment back rather than the other network's money.
  assert.equal(requestedNetworkMode([], "testnet"), "testnet");
  assert.equal(requestedNetworkMode(undefined, "mainnet"), "mainnet");
  assert.equal(requestedNetworkMode(null, "testnet"), "testnet");
  // Other filters on the list are none of this function's business.
  assert.equal(
    requestedNetworkMode([{ field: "symbol", operator: "eq", value: "mainnet" }], "testnet"),
    "testnet",
  );
});

test("a Network value that is not a mode falls back rather than widening", () => {
  // A hand-written query string can carry anything. Every one of these must
  // land on the deployment's own network, never on "no constraint".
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
  // Each option resolves to itself, so picking one cannot silently fall back.
  for (const option of NETWORK_MODE_ENUM) {
    assert.equal(
      requestedNetworkMode([{ field: NETWORK_MODE_FIELD, operator: "eq", value: option.value }], "testnet"),
      option.value,
    );
  }
});
