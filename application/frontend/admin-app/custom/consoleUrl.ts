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
  const eq = (field: string, value: string) =>
    `filter__${field}__eq=${encodeURIComponent(JSON.stringify(value))}`;
  return (
    `${CONSOLE_BASE_URL}/resource/wallet_transactions` +
    `?${eq("wallet_id", walletId)}&${eq("chain_asset_id", chainAssetId)}`
  );
}
