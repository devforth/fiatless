// The top bar: each route's name and the page it sits under, and who puts the one h1 there.

export const TOP_TITLE_ID = "console-top-title";
export const TOP_ACTIONS_ID = "console-top-actions";

export type Parent = { label: string; to: string };
export type Heading = { title: string; parent: Parent | null };
type RouteLike = { path: string; name?: unknown; meta?: Record<string, unknown> };

const PAGES: Readonly<Record<string, Heading>> = {
  "/overview": { title: "Home", parent: null },
  "/receive": { title: "Receive", parent: { label: "Home", to: "/overview" } },
  "/cases": { title: "Cases", parent: null },
  "/rates": { title: "Prices", parent: null },
  "/webhooks": { title: "Webhooks", parent: null },
  "/webhooks/deliveries": { title: "Deliveries", parent: { label: "Webhooks", to: "/webhooks" } },
};

// Pages with no menu entry of their own: their parent's entry is current.
const UNDER: Readonly<Record<string, string>> = { "/webhooks/deliveries": "/webhooks" };

// A case's record leads back to its tab on Cases, which replaced the three case lists.
const CASE_LISTS: Readonly<Record<string, string>> = {
  outbound_reconciliation_cases: "/cases?tab=outgoing",
  outbound_canonical_reorg_cases: "/cases?tab=outgoing",
  deposit_gaps: "/cases?tab=gaps",
};

/** The route's name, and its parent: a record leads back to its list; listTitle names a resource's list page. */
export function routeHeading(route: RouteLike, listTitle: (resourceId: string) => string): Heading {
  const page = PAGES[route.path];
  if (page) return page;
  const [, section, resourceId, action] = route.path.split("/");
  const own = typeof route.meta?.title === "string" && route.meta.title !== "" ? route.meta.title : "";
  if (section !== "resource" || !resourceId) return { title: own || "Console", parent: null };
  if (!action) return { title: CASE_LISTS[resourceId] ? "Cases" : listTitle(resourceId), parent: null };
  const parent = CASE_LISTS[resourceId]
    ? { label: "Cases", to: CASE_LISTS[resourceId] }
    : { label: listTitle(resourceId), to: `/resource/${resourceId}` };
  // A custom record page names itself; AdminForth's own record pages get the record's label from RecordHeading.
  const custom = String(route.name ?? "").startsWith("/resource/");
  return {
    title: (custom && own) || (action === "create" ? "Create" : action === "edit" ? "Edit" : "Details"),
    parent,
  };
}

/** The menu entry a route belongs to: "page" on the entry's own page, "true" on a page under it. */
export function currentEntry(path: string): { path: string; current: "page" | "true" } | null {
  if (UNDER[path]) return { path: UNDER[path], current: "true" };
  if (PAGES[path]) return { path, current: "page" };
  const [, section, resourceId, action] = path.split("/");
  if (section !== "resource" || !resourceId) return null;
  if (CASE_LISTS[resourceId]) return { path: "/cases", current: action ? "true" : "page" };
  return { path: `/resource/${resourceId}`, current: action ? "true" : "page" };
}

// One h1: a page that names itself claims the title; the bar's own name shows only while nothing claims it.
// Pages teleport into the bar once it is mounted (ready); before that their heading renders in place.
type Listener = () => void;
const listeners = new Set<Listener>();
let ready = false;
let claims = 0;

const notify = () => listeners.forEach((listener) => listener());

export const topBarReady = (): boolean => ready;
export const titleClaimed = (): boolean => claims > 0;

export function setTopBarReady(value: boolean): void {
  ready = value;
  notify();
}

/** Claims the title until the returned release runs; a second release does nothing. */
export function claimTitle(): () => void {
  claims += 1;
  notify();
  let released = false;
  return () => {
    if (released) return;
    released = true;
    claims -= 1;
    notify();
  };
}

export function onTopBar(listener: Listener): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

/** AdminForth's App.vue names its account and phone menu buttons by these i18n keys; S names them so. */
export function vendorButtonNames(role: unknown): Record<string, string> {
  const words = typeof role === "string" ? role.replaceAll("_", " ").trim() : "";
  const account = words ? `Account, signed in as ${/^[aeiou]/i.test(words) ? "an" : "a"} ${words}` : "Account";
  return { "Open user menu": account, "Open sidebar": "Menu" };
}

/** How long to wait before refreshing the menu badges: at most one refresh per gap, never skipping the last change. */
export function badgeRefreshDelay(lastRefresh: number, now: number, gap = 30_000): number {
  return Math.max(0, lastRefresh + gap - now);
}
