import assert from "node:assert/strict";
import test from "node:test";
import type { AfterDataSourceResponseFunction } from "adminforth";
import withdrawals from "./withdrawals.js";
import transactions from "./wallet_transactions.js";

test("withdrawal list annotates each payout with its own asset and network", async () => {
  const rows = [
    {
      id: "w1",
      chain_asset_id: "asset-usdt",
      blockchain_id: { pk: "tron-nile", label: "Tron (NILE)" },
      tx_hash: "ab12",
    },
    { id: "w2", chain_asset_id: "asset-trx", blockchain_id: "tron-nile", tx_hash: null },
  ] as Array<Record<string, unknown>>;
  const hook = withdrawals.hooks?.list?.afterDatasourceResponse as AfterDataSourceResponseFunction;
  let queryParameters: unknown;
  const adminforth = {
    resource: (name: string) => {
      if (name === "withdrawals")
        return {
          dataConnector: {
            client: {
              query: async (sql: string, parameters: unknown) => {
                if (sql.includes("chain_asset_symbols")) queryParameters = parameters;
                return {
                  rows: [
                    { id: "asset-usdt", symbol: "USDT" },
                    { id: "asset-trx", symbol: "TRX" },
                  ],
                };
              },
            },
          },
        };
      return {
        list: async () =>
          name === "blockchains"
            ? [
                {
                  id: "tron-nile",
                  chain_id: "tron",
                  name: "Tron",
                  network: "NILE",
                  explorer_url: "https://nile.tronscan.org/#/transaction/{{tx_id}}",
                },
              ]
            : [{ id: "tron", code: "tron", logo_url: "/static/trx.svg" }],
      };
    },
  };
  const result = await hook({ response: rows, adminforth } as unknown as Parameters<typeof hook>[0]);
  assert.equal(result.ok, true);
  assert.equal(rows[0]._asset_symbol, "USDT");
  assert.equal(rows[1]._asset_symbol, "TRX");
  assert.equal(rows[0]._chain_name, "Tron");
  assert.equal(rows[0]._chain_network, "NILE");
  assert.equal(rows[0]._chain_logo_url, "/static/trx.svg");
  assert.match(String(rows[0]._explorer_tx_url), /ab12$/);
  assert.equal(rows[1]._explorer_tx_url, null);
  assert.deepEqual(queryParameters, [["asset-usdt", "asset-trx"]]);
});

test("transaction counterparty keeps the source fields gated and network hooks intact", () => {
  const resource = transactions("testnet");
  for (const name of ["sender_address", "recipient_address"]) {
    const column = resource.columns.find((column) => column.name === name)!;
    assert.equal(typeof column.backendOnly, "function");
    assert.equal((column.showIn as { list?: unknown })?.list, false);
  }
  assert.equal(resource.columns.find((column) => column.name === "counterparty")?.virtual, true);
  assert.equal(typeof resource.hooks?.list?.beforeDatasourceRequest, "function");
  assert.equal(typeof resource.hooks?.show?.beforeDatasourceRequest, "function");
});
