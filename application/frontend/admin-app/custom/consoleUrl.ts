// Where the console lives, and how to link into one of its list views with
// filters already applied. Browser-safe on purpose: index.ts, api/fiatless.ts
// and the bundled custom components all read the base url from here rather
// than each spelling "/admin" again.

/**
 * AdminForth's `baseUrl`. It is also the Path of the session cookie
 * (adminforth/dist/auth.js pins Set-Cookie Path to config.baseUrl), so this
 * one string decides which routes a browser can authenticate to at all.
 */
export const CONSOLE_BASE_URL = "/admin";

/**
 * Deep link to the transactions of one wallet in one asset.
 *
 * ListView.vue initialises its filters from the query string: it keeps every
 * key starting with `filter__`, splits the key on `__` into field and
 * operator, and calls `JSON.parse` on the value
 * (node_modules/adminforth/dist/spa/src/views/ListView.vue, `init()`).
 * `JSON.parse` is why the ids are stringified rather than pasted in raw — a
 * bare uuid is not valid JSON, and the parse throws before the list renders.
 *
 * Because the key is split on `__`, this only works for field names that
 * contain no double underscore; `wallet_id` and `chain_asset_id` do not.
 */
export function walletTransactionsHref(walletId: string, chainAssetId: string): string {
  return transactionsHref({ wallet_id: walletId, chain_asset_id: chainAssetId });
}

/**
 * The Transactions list, filtered to equal each field given.
 *
 * The same query format as above, for the callers that filter on one column:
 * the "More" link under a wallet's or a blockchain's recent transactions.
 * Fields are equality-filtered in the order given.
 */
export function transactionsHref(equals: Record<string, string>): string {
  const parts = Object.entries(equals).map(([field, value]) => {
    // The parser splits the key on `__`, so a field name containing one would
    // arrive as a different field and silently filter on nothing. Every caller
    // passes a literal column name, which makes this a programmer error and
    // worth failing loudly on rather than rendering a link that lies.
    if (field.includes("__")) {
      throw new Error(`filter field ${field} cannot contain "__"`);
    }
    return `filter__${field}__eq=${encodeURIComponent(JSON.stringify(value))}`;
  });
  const query = parts.length > 0 ? `?${parts.join("&")}` : "";
  return `${CONSOLE_BASE_URL}/resource/wallet_transactions${query}`;
}
