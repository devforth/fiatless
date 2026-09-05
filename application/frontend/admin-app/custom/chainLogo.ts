// Chain and coin logos are files the Go backend serves from /static/. The
// browser must never be pointed at that host directly: FIATLESS_BASE_URL is a
// deployment-internal name ("http://fiatless:8080") that no browser can
// resolve, which is why every logo used to render broken. The console proxies
// the file instead, so the only origin the browser ever fetches is its own.
//
// Shared by the SPA component and the express route so one pattern decides
// what a logo file name is on both sides of the wire.

/** Same-origin console route that proxies one /static/ file. */
export const CHAIN_LOGO_ROUTE = "/admin/api/chain-logo/";

const STATIC_PREFIX = "/static/";

// Deliberately strict: no slash, no dot-segment, no uppercase, no query. A
// `logo_url` is a database column, so it is caller-controlled data as far as
// this code is concerned, and it ends up in a URL path segment.
const LOGO_FILE_NAME = /^[a-z0-9_-]+\.(svg|png)$/;

/**
 * The file name a `logo_url` names inside /static/, or null when the value is
 * not one. Accepts both spellings so the SPA (which holds "/static/trx.svg")
 * and the route handler (which holds "trx.svg") ask the same question.
 */
export function chainLogoFileName(logoUrl: unknown): string | null {
  if (typeof logoUrl !== "string") return null;
  // No trimming, no case folding, no unescaping: normalising a value before
  // checking it is how a check gets talked out of its own answer. A row with
  // stray whitespace draws the lettered fallback instead.
  const name = logoUrl.startsWith(STATIC_PREFIX) ? logoUrl.slice(STATIC_PREFIX.length) : logoUrl;
  return LOGO_FILE_NAME.test(name) ? name : null;
}

/**
 * The `src` for a logo, or "" when the row carries nothing renderable — the
 * caller then draws its lettered fallback. An off-site URL is not rendered:
 * an `<img>` pointed at a host named by a database row would leak the viewer
 * to whoever wrote that row, and the console has no need of it.
 */
export function chainLogoSrc(logoUrl: unknown): string {
  const name = chainLogoFileName(logoUrl);
  return name ? `${CHAIN_LOGO_ROUTE}${name}` : "";
}
