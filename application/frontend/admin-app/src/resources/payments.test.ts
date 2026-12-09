import assert from "node:assert/strict";
import test from "node:test";

import { narrowToPayment } from "./payments.js";

const wallet = "6e8b5df9-4f01-4a12-b57b-51703fc0708c";
const asset = "f844551c-5586-5afa-8da1-44fbf7862f5d";
const transaction = "9d615dbc-a465-469d-914d-9a027a6cea14";

const narrowed = async (filters: unknown) => {
  const query = { filters };
  const result = await (narrowToPayment as (params: { query: unknown }) => Promise<{ ok: boolean }>)({ query });
  assert.deepEqual(result, { ok: true });
  return query.filters;
};

// The show page asks for one payment by its id; the view reads a pending one by its transaction only when told it.
test("a payment's show request also names its asset and transaction", async () => {
  const fence = { field: "blockchain_id", operator: "in", value: ["n"] };
  assert.deepEqual(
    await narrowed([{ field: "id", operator: "eq", value: `${wallet}:${asset}:${transaction}` }, fence]),
    [
      { field: "id", operator: "eq", value: `${wallet}:${asset}:${transaction}` },
      fence,
      { field: "chain_asset_id", operator: "eq", value: asset },
      { field: "chain_transaction_id", operator: "eq", value: transaction },
    ],
  );
});

test("an id that is not a payment's adds nothing", async () => {
  for (const value of [
    `${wallet}:${asset}`,
    `${wallet}:${asset}:${transaction}:x`,
    `${wallet}:${asset}:not-a-uuid`,
    7,
  ]) {
    const filters = [{ field: "id", operator: "eq", value }];
    assert.deepEqual(await narrowed(filters), [{ field: "id", operator: "eq", value }]);
  }
  assert.deepEqual(await narrowed(undefined), undefined);
  // A list filter on the id is the operator's search, not the show page's key.
  const search = [{ field: "id", operator: "ilike", value: `${wallet}:${asset}:${transaction}` }];
  assert.deepEqual(await narrowed(search), search);
});
