// Logos are proxied same-origin: the backend's FIATLESS_BASE_URL is an internal name no browser can resolve.

export const CHAIN_LOGO_ROUTE = "/admin/api/chain-logo/";

const STATIC_PREFIX = "/static/";

// Strict on purpose: logo_url is database data that ends up in a URL path.
const LOGO_FILE_NAME = /^[a-z0-9_-]+\.(svg|png)$/;

// Accepts "/static/trx.svg" (the SPA's spelling) and "trx.svg" (the route's).
export function chainLogoFileName(logoUrl: unknown): string | null {
  if (typeof logoUrl !== "string") return null;
  // No normalising before the check: that is how a check gets talked out of its answer.
  const name = logoUrl.startsWith(STATIC_PREFIX) ? logoUrl.slice(STATIC_PREFIX.length) : logoUrl;
  return LOGO_FILE_NAME.test(name) ? name : null;
}

// Never an off-site URL: an <img> at a host from a database row would leak the viewer to it.
export function chainLogoSrc(logoUrl: unknown): string {
  const name = chainLogoFileName(logoUrl);
  return name ? `${CHAIN_LOGO_ROUTE}${name}` : "";
}
