import assert from "node:assert/strict";
import test from "node:test";

import { USD_RATES_SQL, annotateUsdRates } from "./usdRates.js";

const TX = "11111111-1111-4111-8111-111111111111";
const ASSET = "22222222-2222-4222-8222-222222222222";
const OTHER = "33333333-3333-4333-8333-333333333333";

function adminforth(query: (sql: string, params: unknown[]) => unknown[]) {
  const asked: unknown[][] = [];
  return {
    asked,
    admin: {
      resource: () => ({
        dataConnector: {
          client: {
            query: async (sql: string, params: unknown[]) => {
              asked.push(params);
              return { rows: query(sql, params) };
            },
          },
        },
      }),
    },
  };
}

test("each row takes its own transaction's rate for its asset, and one with none is unknown", async () => {
  const rows: Record<string, unknown>[] = [
    { chain_transaction_id: TX, chain_asset_id: ASSET },
    { chain_transaction_id: TX, chain_asset_id: OTHER },
    { chain_transaction_id: null, chain_asset_id: ASSET },
  ];
  const read = adminforth((sql) =>
    sql === USD_RATES_SQL ? [{ chain_transaction_id: TX, chain_asset_id: ASSET, usd_rate: "1.5" }] : [],
  );
  await annotateUsdRates(rows, read.admin as never, "payments");
  assert.deepEqual(
    rows.map((row) => row._usd_rate),
    ["1.5", null, null],
  );
  // One read for the rows that name a transaction, pairing each with its asset.
  assert.deepEqual(read.asked, [
    [
      [TX, TX],
      [ASSET, OTHER],
    ],
  ]);
});

test("a failed read leaves every row's dollars unknown, never a guess", async () => {
  const rows: Record<string, unknown>[] = [{ chain_transaction_id: TX, chain_asset_id: ASSET, _usd_rate: "9" }];
  const quiet = console.error;
  console.error = () => {};
  try {
    await annotateUsdRates(
      rows,
      adminforth(() => {
        throw new Error("permission denied for table transaction_usd_rates");
      }).admin as never,
      "withdrawals",
    );
  } finally {
    console.error = quiet;
  }
  assert.equal(rows[0]._usd_rate, null);
});
