import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import {
  assetRows,
  assetsText,
  capabilityMark,
  deploymentLine,
  standardName,
  type Deployment,
  type AssetQuery,
  type DeploymentsResponse,
} from "./coinDeployments.js";

const source = (file: string) => readFileSync(new URL(`./${file}`, import.meta.url), "utf8");

const deployment = (over: Partial<Deployment>): Deployment => ({
  id: "a",
  coin_id: "usdt",
  network_id: "nile",
  network_name: "Tron",
  network: "NILE",
  chain_code: "tron",
  standard: "tron_trc20",
  decimals: 6,
  identity: { contract_address: "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf" },
  state: "active",
  deposit: true,
  withdraw: true,
  sweep: true,
  ...over,
});

// Counts all differ (USDT on three networks, USDC on two, BTC on one, a coin on none), so no total passes by chance.
const catalog: DeploymentsResponse = {
  coins: [
    { id: "usdt", code: "usdt", name: "Tether USD", symbol: "USDT" },
    { id: "btc", code: "btc", name: "Bitcoin", symbol: "BTC" },
    { id: "usdc", code: "usdc", name: "USD Coin", symbol: "USDC" },
    { id: "new", code: "dai", name: "Dai", symbol: "DAI" },
  ],
  deployments: [
    deployment({ id: "usdt-nile" }),
    deployment({
      id: "usdt-sepolia",
      network_id: "sepolia",
      network_name: "Ethereum",
      network: "SEPOLIA",
      chain_code: "ethereum",
      standard: "evm_erc20",
      identity: { contract_address: "0x05d70000000000000000000000000000decaf002" },
      sweep: false,
    }),
    deployment({
      id: "usdt-bsc",
      network_id: "bsc",
      network_name: "BNB Smart Chain",
      network: "TESTNET",
      chain_code: "bsc",
      standard: "evm_erc20",
      decimals: 18,
      identity: { contract_address: "0x05d700000000000000000000000000000b5c0de03" },
      state: "pending_validation",
      deposit: false,
      withdraw: false,
      sweep: false,
    }),
    deployment({
      id: "btc-signet",
      coin_id: "btc",
      network_id: "signet",
      network_name: "Bitcoin",
      network: "SIGNET",
      chain_code: "bitcoin",
      standard: "native",
      decimals: 8,
      identity: { kind: "native" },
    }),
    deployment({
      id: "usdc-sepolia",
      coin_id: "usdc",
      network_id: "sepolia",
      network_name: "Ethereum",
      network: "SEPOLIA",
      chain_code: "ethereum",
      standard: "evm_erc20",
      identity: { contract_address: "0x05dc0000000000000000000000000000c0ffee01" },
    }),
    deployment({
      id: "usdc-sepolia-bridged",
      coin_id: "usdc",
      network_id: "sepolia",
      network_name: "Ethereum",
      network: "SEPOLIA",
      chain_code: "ethereum",
      standard: "evm_erc20",
      identity: { contract_address: "0x05dc0000000000000000000000000000c0ffee02" },
      deposit: false,
    }),
  ],
};
const prices = new Map<string, string | null>([
  ["usdt", "$1.0001"],
  ["btc", "$96,004.50"],
  ["usdc", null],
]);
const sources = new Map([
  ["usdt", 4],
  ["btc", 1],
  ["usdc", 0],
]);
const all: AssetQuery = { search: "", pricing: "all", descending: false };

test("a capability on every network is a grey check and no word, on none says Off, and on some says how many", () => {
  assert.deepEqual(capabilityMark("Sweeps", 3, 3), { label: "Sweeps", word: "", quiet: "On", on: true });
  assert.deepEqual(capabilityMark("Sweeps", 0, 3), { label: "Sweeps", word: "Off", quiet: "", on: false });
  assert.deepEqual(capabilityMark("Sweeps", 2, 3), { label: "Sweeps", word: "2 of 3", quiet: "", on: true });
  assert.deepEqual(capabilityMark("Sweeps", 0, 0), { label: "Sweeps", word: "—", quiet: "", on: false });
});

test("a standard reads as its chain calls it, and one this console does not know keeps its spelling", () => {
  assert.equal(standardName("evm_erc20", "ethereum"), "ERC-20");
  assert.equal(standardName("evm_erc20", "bsc"), "BEP-20");
  assert.equal(standardName("tron_trc20", "tron"), "TRC-20");
  assert.equal(standardName("solana_spl", "solana"), "SPL");
  assert.equal(standardName("native", "bitcoin"), "");
  assert.equal(standardName("something_new", "tron"), "something_new");
});

test("a deployment names its network, its contract or none for a native coin, its standard, decimals and capabilities", () => {
  const token = deploymentLine(catalog.deployments[2]);
  assert.equal(token.title, "BNB Smart Chain Testnet");
  assert.equal(token.chain, "BNB Smart Chain");
  assert.equal(token.contract, "0x05d700000000000000000000000000000b5c0de03");
  assert.equal(token.short, "0x05d7…de03");
  assert.equal(token.standard, "BEP-20");
  assert.equal(token.decimals, "18 decimals");
  // Admitted and not yet enabled: it waits on its network page, every capability off.
  assert.equal(token.pending, "Admitted");
  assert.deepEqual(
    token.caps.map((cap) => cap.word),
    ["Off", "Off", "Off"],
  );

  const native = deploymentLine(catalog.deployments[3]);
  assert.equal(native.title, "Bitcoin Signet");
  assert.equal(native.contract, null);
  assert.equal(native.pending, "");
  assert.deepEqual(
    native.caps.map((cap) => [cap.label, cap.word, cap.quiet]),
    [
      ["Deposits", "", "On"],
      ["Payouts", "", "On"],
      ["Sweeps", "", "On"],
    ],
  );
  // XRPL counts no decimals: none is shown rather than one made up.
  assert.equal(deploymentLine({ ...catalog.deployments[3], decimals: null }).decimals, "");
});

test("each asset is one row: its networks, each capability across them, its sources and its price", () => {
  const rows = assetRows(catalog, prices, sources, all);
  assert.deepEqual(
    rows.map((row) => row.coin.symbol),
    ["BTC", "DAI", "USDC", "USDT"],
  );
  const [btc, dai, usdc, usdt] = rows;

  // Two contracts of one coin on one network are two lines on one network; another coin's asset is left out.
  assert.deepEqual(
    usdc.lines.map((line) => line.id),
    ["usdc-sepolia", "usdc-sepolia-bridged"],
  );
  assert.equal(usdc.networks, "Ethereum Sepolia");
  assert.equal(usdc.single?.chain, "Ethereum");
  assert.deepEqual(
    usdt.lines.map((line) => line.title),
    ["BNB Smart Chain Testnet", "Ethereum Sepolia", "Tron Nile"],
  );
  assert.equal(usdt.networks, "3 networks");
  assert.equal(usdt.single, null);
  assert.equal(btc.networks, "Bitcoin Signet");
  assert.equal(btc.single?.chain, "Bitcoin");
  assert.equal(dai.networks, "No networks");

  assert.deepEqual(
    usdt.caps.map((cap) => cap.word),
    ["2 of 3", "2 of 3", "1 of 3"],
  );
  assert.deepEqual(
    usdc.caps.map((cap) => cap.word),
    ["1 of 2", "", ""],
  );
  assert.deepEqual(
    btc.caps.map((cap) => cap.word),
    ["", "", ""],
  );
  assert.deepEqual(
    dai.caps.map((cap) => cap.word),
    ["—", "—", "—"],
  );

  assert.deepEqual(
    rows.map((row) => row.source),
    ["1 source", "No source", "No source", "4 sources"],
  );
  assert.deepEqual(
    rows.map((row) => [row.price, row.priced]),
    [
      ["$96,004.50", true],
      ["—", false],
      ["—", false],
      ["$1.0001", true],
    ],
  );
  // Sources that could not be read are unknown, not none.
  assert.deepEqual(
    assetRows(catalog, prices, null, all).map((row) => row.source),
    ["—", "—", "—", "—"],
  );
  assert.equal(assetsText(rows), "4 assets on 4 networks");
});

test("one search finds a name, a symbol or a code; Priced and No price split on a current price; the order flips", () => {
  const symbols = (query: Partial<AssetQuery>) =>
    assetRows(catalog, prices, sources, { ...all, ...query }).map((row) => row.coin.symbol);
  assert.deepEqual(symbols({ search: "tether" }), ["USDT"]);
  assert.deepEqual(symbols({ search: " usdc " }), ["USDC"]);
  assert.deepEqual(symbols({ search: "DAI" }), ["DAI"]);
  assert.deepEqual(symbols({ search: "nothing" }), []);
  assert.deepEqual(symbols({ pricing: "priced" }), ["BTC", "USDT"]);
  assert.deepEqual(symbols({ pricing: "off" }), ["DAI", "USDC"]);
  assert.deepEqual(symbols({ descending: true }), ["USDT", "USDC", "DAI", "BTC"]);
  assert.equal(assetsText(assetRows(catalog, prices, sources, { ...all, search: "btc" })), "1 asset on 1 network");
});

test("the assets helpers read no field the merchant API is losing", () => {
  // The legacy tokens, the merchant asset catalog, and the fields the API review removes or moves.
  for (const file of ["coinDeployments.ts"]) {
    for (const removed of [
      "runtimeCatalog",
      "catalogResource",
      "/api/assets",
      "tokens",
      "capabilities",
      "asset_key",
      "observations",
      "collection_enabled",
      "source_count",
      "usable_for_quote",
      "quote_currency",
    ]) {
      assert.doesNotMatch(source(file), new RegExp(removed), `${file} reads ${removed}`);
    }
  }
});
