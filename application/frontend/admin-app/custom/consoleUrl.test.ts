import assert from "node:assert/strict";
import test from "node:test";

import { CONSOLE_BASE_URL, transactionsHref, walletTransactionsHref } from "./consoleUrl.js";

// The owner's stack: a deposit wallet and the chain asset it holds.
const WALLET = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const CHAIN_ASSET = "8c3a1d05-4f7b-4e2a-9c31-0b7e5a6d2f44";

/** What ListView.vue does with the query string it is handed. */
function parseListViewFilters(href: string): Array<{ field: string; operator: string; value: unknown }> {
  const query = new URL(href, "https://console.invalid").searchParams;
  const filters: Array<{ field: string; operator: string; value: unknown }> = [];
  for (const [key, value] of query.entries()) {
    if (!key.startsWith("filter__")) continue;
    const [, field, operator] = key.split("__");
    // The literal call from node_modules/adminforth/dist/spa/src/views/
    // ListView.vue init(): `value: JSON.parse(route.query[k] as string)`.
    filters.push({ field, operator, value: JSON.parse(value) });
  }
  return filters;
}

test("the link lands on the console's own base url", () => {
  assert.equal(CONSOLE_BASE_URL, "/admin");
  assert.ok(
    walletTransactionsHref(WALLET, CHAIN_ASSET).startsWith(`${CONSOLE_BASE_URL}/resource/`),
    "the wallet transactions link is outside the console",
  );
});

test("both filters survive AdminForth's own JSON.parse of the query value", () => {
  const filters = parseListViewFilters(walletTransactionsHref(WALLET, CHAIN_ASSET));

  assert.deepEqual(filters, [
    { field: "wallet_id", operator: "eq", value: WALLET },
    { field: "chain_asset_id", operator: "eq", value: CHAIN_ASSET },
  ]);
});

test("an unquoted uuid would throw in ListView, so the value is JSON-encoded", () => {
  const raw = new URL(
    walletTransactionsHref(WALLET, CHAIN_ASSET),
    "https://console.invalid",
  ).searchParams.get("filter__wallet_id__eq");

  // The guard: the value on the wire is the *JSON* spelling, quotes included.
  assert.equal(raw, `"${WALLET}"`);
  // And the bare id — what a naive builder would emit — really is fatal there.
  assert.throws(() => JSON.parse(WALLET), SyntaxError);
});

test("the filter key is the shape ListView splits on", () => {
  const href = walletTransactionsHref(WALLET, CHAIN_ASSET);
  for (const field of ["wallet_id", "chain_asset_id"]) {
    assert.ok(href.includes(`filter__${field}__eq=`), `${href} has no ${field} filter`);
    // ListView does key.split("__") and takes [1] and [2]; a field name with a
    // double underscore in it would silently filter on the wrong column.
    assert.equal(field.includes("__"), false, `${field} cannot be filtered by URL`);
  }
});

test("the recent-transaction panels link to the same list, filtered to one column", () => {
  assert.equal(
    transactionsHref({ blockchain_id: "ad16e7b1-48e9-4439-97df-6a0d0d71cfeb" }),
    `${CONSOLE_BASE_URL}/resource/wallet_transactions` +
      `?filter__blockchain_id__eq=%22ad16e7b1-48e9-4439-97df-6a0d0d71cfeb%22`,
  );
  // The uuid is JSON, not raw: ListView.vue's init() calls JSON.parse on the
  // value and a bare uuid throws before the list renders.
  assert.ok(transactionsHref({ wallet_id: "abc" }).includes("%22abc%22"));
  // The two-column helper is this one, so the deep link from a wallet's asset
  // row cannot drift away from what the panels build.
  assert.equal(
    walletTransactionsHref("w-1", "a-1"),
    transactionsHref({ wallet_id: "w-1", chain_asset_id: "a-1" }),
  );
  assert.equal(transactionsHref({}), `${CONSOLE_BASE_URL}/resource/wallet_transactions`);
});

test("a field name that would be split on __ is refused", () => {
  // Silently filtering on the wrong column is how a screen shows another
  // wallet's money while looking filtered.
  assert.throws(() => transactionsHref({ wallet__id: "w-1" }), /cannot contain/);
});
