// Texts name a docs section by its address on the default docs site: each such address becomes a link on the docs base
// the console runs with (CONSOLE_DOCS_URL), and every other character stays text.
import { DEFAULT_DOCS_URL } from "./runbooks.js";

export type TextPart = { text: string; href?: string };

// An address runs to a space, a quote or a bracket; a sentence's closing punctuation is not part of it.
const ADDRESS = /https?:\/\/[^\s<>"'()[\]{}]+/g;
const PAGE = /^[\w.~%/#-]*$/;

/** A page of the default docs site, moved onto docs; anything else, null. */
export function docsHref(address: string, docs: string): string | null {
  const page = address.startsWith(DEFAULT_DOCS_URL) ? address.slice(DEFAULT_DOCS_URL.length) : null;
  if (page === null || !(page === "" || page.startsWith("/") || page.startsWith("#")) || !PAGE.test(page)) return null;
  const base = docs.replace(/\/+$/, "");
  return insideBase(`${base}${page}`, base) ? `${base}${page}` : null;
}

// A dot segment, spelt out or as %2e, climbs out of the base: the link must resolve, as a browser does, inside it.
function insideBase(href: string, base: string): boolean {
  try {
    const url = new URL(href);
    const root = new URL(`${base}/`);
    return url.origin !== "null" && url.origin === root.origin && `${url.pathname}/`.startsWith(root.pathname);
  } catch {
    return false;
  }
}

/** The text in order: each docs address as a link (its text the address it opens), the rest as it is. */
export function docsParts(text: string, docs: string): TextPart[] {
  const parts: TextPart[] = [];
  let shown = 0;
  for (const found of text.matchAll(ADDRESS)) {
    const address = found[0].replace(/[.,;:!?]+$/, "");
    const href = docsHref(address, docs);
    if (href === null) continue;
    if (found.index > shown) parts.push({ text: text.slice(shown, found.index) });
    parts.push({ text: href, href });
    shown = found.index + address.length;
  }
  if (shown < text.length || parts.length === 0) parts.push({ text: text.slice(shown) });
  return parts;
}
