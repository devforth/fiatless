// Also the session cookie's Path: routes outside it never see the cookie.
export const CONSOLE_BASE_URL = "/admin";

// AdminForth's ListView reads filter__<field>__<op> from the query and JSON.parses the value, hence the stringified ids.
export function walletTransactionsHref(walletId: string, chainAssetId: string): string {
  return transactionsHref({ wallet_id: walletId, chain_asset_id: chainAssetId });
}

export function transactionsHref(equals: Record<string, string>): string {
  const parts = Object.entries(equals).map(([field, value]) => {
    // A "__" in the field name would silently filter on nothing, so fail loudly.
    if (field.includes("__")) {
      throw new Error(`filter field ${field} cannot contain "__"`);
    }
    return `filter__${field}__eq=${encodeURIComponent(JSON.stringify(value))}`;
  });
  const query = parts.length > 0 ? `?${parts.join("&")}` : "";
  return `${CONSOLE_BASE_URL}/resource/wallet_transactions${query}`;
}
