import assert from "node:assert/strict";
import test from "node:test";

import { CONSOLE_BASE_URL, transactionsHref } from "./consoleUrl.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const CHAIN_ASSET = "8c3a1d05-4f7b-4e2a-9c31-0b7e5a6d2f44";
const LINK = transactionsHref({ blockchain_id: NETWORK, chain_asset_id: CHAIN_ASSET });

/** What ListView.vue does with the query string it is handed. */
function parseListViewFilters(href: string): Array<{ field: string; operator: string; value: unknown }> {
  const query = new URL(href, "https://console.invalid").searchParams;
  const filters: Array<{ field: string; operator: string; value: unknown }> = [];
  for (const [key, value] of query.entries()) {
    if (!key.startsWith("filter__")) continue;
    const [, field, operator] = key.split("__");
    filters.push({ field, operator, value: JSON.parse(value) });
  }
  return filters;
}

test("the link lands on the console's own base url", () => {
  assert.equal(CONSOLE_BASE_URL, "/admin");
  assert.ok(LINK.startsWith(`${CONSOLE_BASE_URL}/resource/`), "the transactions link is outside the console");
});

test("both filters survive AdminForth's own JSON.parse of the query value", () => {
  const filters = parseListViewFilters(LINK);

  assert.deepEqual(filters, [
    { field: "blockchain_id", operator: "eq", value: NETWORK },
    { field: "chain_asset_id", operator: "eq", value: CHAIN_ASSET },
  ]);
});

test("an unquoted uuid would throw in ListView, so the value is JSON-encoded", () => {
  const raw = new URL(LINK, "https://console.invalid").searchParams.get("filter__blockchain_id__eq");

  assert.equal(raw, `"${NETWORK}"`);
  assert.throws(() => JSON.parse(NETWORK), SyntaxError);
});

test("the filter key is the shape ListView splits on", () => {
  for (const field of ["blockchain_id", "chain_asset_id"]) {
    assert.ok(LINK.includes(`filter__${field}__eq=`), `${LINK} has no ${field} filter`);
    assert.equal(field.includes("__"), false, `${field} cannot be filtered by URL`);
  }
});

test("a network's page links to the same list, filtered to one column", () => {
  assert.equal(
    transactionsHref({ blockchain_id: "ad16e7b1-48e9-4439-97df-6a0d0d71cfeb" }),
    `${CONSOLE_BASE_URL}/resource/wallet_transactions` +
      `?filter__blockchain_id__eq=%22ad16e7b1-48e9-4439-97df-6a0d0d71cfeb%22`,
  );
  assert.equal(transactionsHref({}), `${CONSOLE_BASE_URL}/resource/wallet_transactions`);
});

test("a field name that would be split on __ is refused", () => {
  assert.throws(() => transactionsHref({ wallet__id: "w-1" }), /cannot contain/);
});
