import assert from "node:assert/strict";
import test from "node:test";
import { deploymentsFor, type CatalogToken } from "./coinDeployments.js";
import type { NetworkAsset } from "./addToken.js";

test("deployments preserve dormant networks and distinguish contracts of the same coin", () => {
  const tokens = [
    { id: "t1", coin_id: { pk: "coin" }, blockchain_id: { pk: "network" }, type: "ERC20", contract_address: "contract-a", decimals: 6 },
    { id: "t2", coin_id: "coin", blockchain_id: "dormant", type: "NATIVE", contract_address: null, decimals: 18 },
  ] as CatalogToken[];
  const assets = [
    { id: "a1", coin_id: "coin", network_id: "network", standard: "erc20", onchain_identity: { contract_address: "contract-a" }, decimals: 6 },
    { id: "a2", coin_id: "coin", network_id: "network", standard: "erc20", onchain_identity: { contract_address: "contract-b" }, decimals: 8 },
    { id: "other", coin_id: "other", network_id: "network" },
  ] as NetworkAsset[];
  const rows = deploymentsFor("coin", tokens, assets);
  assert.equal(rows.length, 3);
  assert.equal(rows[0].asset?.id, "a1");
  assert.equal(rows[1].networkId, "dormant");
  assert.equal(rows[1].asset, null);
  assert.equal(rows[2].contract, "contract-b");
  assert.equal(assets.length, 3);
});
